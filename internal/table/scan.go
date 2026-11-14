package table

import (
	"errors"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Row is a decoded row together with its stable physical identity. The RowID
// encodes the page and slot the row occupies, so it survives page
// defragmentation and compaction.
type Row struct {
	RowID  page.RowID
	Values []any
}

// Clone returns a copy of the row that the caller owns. A RowIterator hands out
// borrowed rows — a row returned by Next is valid only until the next Next call
// — so a caller that retains a row must Clone it.
func (r Row) Clone() Row {
	return Row{RowID: r.RowID, Values: slices.Clone(r.Values)}
}

// RowIterator yields decoded rows in physical order. Next returns io.EOF once
// the source is exhausted; Close releases any held resources. The returned
// Row's Values slice is owned by the iterator and is only valid until the next
// Next call; a caller that retains it must copy it.
type RowIterator interface {
	Next() (Row, error)
	Close() error
}

// Scan returns an iterator over the table's rows. Physical tables iterate their
// heap chain through the buffer pool, holding the table read lock for the
// scan's lifetime and reading each page in place from its pinned frame; the
// lock is released when the scan is exhausted or the iterator is closed.
// Virtual tables iterate their in-memory rows, which are immutable once built.
// The caller must Close the iterator.
func (t *Table) Scan() (RowIterator, error) {
	if t.virtual {
		return &sliceIterator{rows: t.virtualRows}, nil
	}
	return t.newCursorProjected(nil)
}

// ScanProjected returns an iterator over the table's rows that decodes only the
// columns selected by project (len == len(ColumnMeta)); every unselected column
// is nil. It is Scan with projection pushdown: a query that reads a few columns
// of a wide row avoids decoding the rest. A nil project, a length mismatch, a
// virtual table, or a table with composite columns (whose logical columns do not
// map one-to-one to physical leaves) falls back to a full Scan.
func (t *Table) ScanProjected(project []bool) (RowIterator, error) {
	if !projectable(project, t.columnMeta) {
		return t.Scan()
	}
	if t.virtual {
		return &sliceIterator{rows: t.virtualRows}, nil
	}
	return t.newCursorProjected(project)
}

// projectable reports whether a projection can be applied to a table with the
// given column metadata: it must be non-nil, match the column count, and the
// table must have no composite columns, whose logical columns do not map
// one-to-one to physical leaves. It is the single decision the physical scan and
// the workspace view share, so a projected merged scan never projects its staged
// rows while its base rows decode every column.
func projectable(project []bool, meta []ColumnMeta) bool {
	if project == nil || len(project) != len(meta) {
		return false
	}
	for _, cm := range meta {
		if len(cm.CompositeFields) > 0 {
			return false
		}
	}
	return true
}

// scanLocked is Scan without acquiring the table lock; the caller must hold the
// table write lock.
func (t *Table) scanLocked() (RowIterator, error) {
	if t.virtual {
		return &sliceIterator{rows: t.virtualRows}, nil
	}
	return t.newCursorWriteLocked()
}

// sliceIterator iterates the in-memory rows of a virtual table.
type sliceIterator struct {
	rows [][]any
	idx  int
}

// Next returns the next virtual row, or io.EOF when exhausted. Virtual rows
// carry a synthetic RowID derived from their 1-based ordinal.
func (s *sliceIterator) Next() (Row, error) {
	if s.idx >= len(s.rows) {
		return Row{}, io.EOF
	}
	row := s.rows[s.idx]
	s.idx++
	return Row{RowID: page.NewRowID(0, uint16(s.idx)), Values: row}, nil
}

// Close releases the iterator; virtual iterators hold no resources.
func (s *sliceIterator) Close() error { return nil }

// Cursor iterates the live rows of a table's heap chain in physical order. It
// holds the table read lock for the scan's lifetime (acquired by Scan and
// NewCursor; released on exhaustion or Close) and keeps the current page's
// frame pinned, reading it in place: under the engine's write gate no writer
// can run during a scan, and the read lock is the backpressure that keeps a
// caller streaming rows past their transaction's end from reading a page
// mid-mutation. A cursor is not safe for concurrent use.
type Cursor struct {
	tbl      *Table
	ids      []page.ID
	schema   encoding.RowSchema
	idx      int
	pageID   page.ID
	slot     uint16
	count    uint16
	loaded   bool
	lockHeld bool              // the caller already holds the table write lock
	frame    *buffer.Frame     // pinned frame of the current page
	sp       *page.SlottedPage // wrapped over the pinned frame's bytes
	release  func()            // releases the scan's read lock; nil when lockHeld
	released sync.Once
	leafBuf  []any  // reused leaf-value slice for decodePayload (one per cursor)
	rowBuf   []any  // reused logical-row slice for a non-composite table (one per cursor)
	project  []bool // columns to decode; nil decodes every column
}

// NewCursor returns a cursor over the table's heap chain. The cursor holds
// the table read lock for its lifetime; the caller must Close it to release
// the lock and the current page's pin.
func (t *Table) NewCursor() (*Cursor, error) {
	if t.virtual {
		return nil, errors.New("zenithdb: NewCursor requires a physical table")
	}
	return t.newCursorWithReadLock()
}

// newCursorWithReadLock acquires the table read lock and returns a cursor that
// owns it: the lock is released when the cursor is exhausted or closed.
func (t *Table) newCursorWithReadLock() (*Cursor, error) {
	return t.newCursorProjected(nil)
}

// newCursorProjected is newCursorWithReadLock with a column projection: the
// cursor decodes only the selected columns. A nil project decodes every column.
func (t *Table) newCursorProjected(project []bool) (*Cursor, error) {
	if t.pool == nil {
		return nil, ErrNoPool
	}
	t.ReadLock()
	cur := t.newCursorLocked()
	cur.project = project
	cur.release = t.ReadUnlock
	return cur, nil
}

// newCursorLocked builds the cursor; the caller holds at least the table read
// lock and arranges for its release.
func (t *Table) newCursorLocked() *Cursor {
	ids := append([]page.ID(nil), t.heapPageIDs...)
	return &Cursor{tbl: t, ids: ids, schema: t.rowSchema()}
}

// newCursorWriteLocked is newCursorLocked for a caller that already holds the
// table write lock: the cursor neither acquires nor releases the read lock.
func (t *Table) newCursorWriteLocked() (*Cursor, error) {
	if t.pool == nil {
		return nil, ErrNoPool
	}
	cur := t.newCursorLocked()
	cur.lockHeld = true
	return cur, nil
}

// releaseReadLock releases the scan's read lock exactly once. It is a no-op
// for a write-locked cursor, whose caller owns the write lock.
func (c *Cursor) releaseReadLock() {
	if c.release != nil {
		c.released.Do(func() { c.release() })
	}
}

// releasePage unpins the current page's frame, if any.
func (c *Cursor) releasePage() {
	if c.frame != nil {
		_ = c.tbl.pool.UnpinPage(c.pageID, false)
		c.frame = nil
		c.sp = nil
	}
}

// Next returns the next live row, or io.EOF when the chain is exhausted. On
// EOF the scan's read lock is released, so a caller that drains the iterator
// and then mutates the table cannot self-deadlock.
func (c *Cursor) Next() (Row, error) {
	for {
		if !c.loaded {
			c.releasePage()
			if c.idx >= len(c.ids) {
				c.releaseReadLock()
				return Row{}, io.EOF
			}
			id := c.ids[c.idx]
			c.idx++
			if err := c.loadPage(id); err != nil {
				return Row{}, err
			}
		}

		if c.slot >= c.count {
			c.loaded = false
			continue
		}

		slot := c.slot
		c.slot++
		payload, err := c.sp.Get(slot)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return Row{}, err
		}
		rowID := page.NewRowID(c.pageID, slot)
		// With no composite columns the decoded leaves are the logical row, so
		// decode straight into the cursor's reusable row buffer instead of
		// allocating a fresh slice per row. The buffer is borrowed: it is valid
		// only until the next Next call.
		if c.schema.ParentCount == 0 {
			values, _, err := c.tbl.decodeLeavesProjected(c.rowBuf, payload, c.schema, c.project)
			if err != nil {
				return Row{}, err
			}
			c.rowBuf = values
			return Row{RowID: rowID, Values: values}, nil
		}
		leafValues, parentNulls, err := c.tbl.decodeLeavesProjected(c.leafBuf, payload, c.schema, c.project)
		if err != nil {
			return Row{}, err
		}
		c.leafBuf = leafValues
		return Row{
			RowID:  rowID,
			Values: c.tbl.assembleRow(leafValues, parentNulls),
		}, nil
	}
}

// loadPage pins the page's frame and wraps it in place; the frame stays pinned
// until the cursor advances past it or closes.
func (c *Cursor) loadPage(id page.ID) error {
	f, err := c.tbl.pool.FetchPage(id)
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = c.tbl.pool.UnpinPage(id, false)
		return err
	}
	c.count = sp.SlotCount()
	c.frame = f
	c.sp = sp
	c.pageID = id
	c.slot = 0
	c.loaded = true
	return nil
}

// Close unpins the current page and releases the scan's read lock. It is
// idempotent.
func (c *Cursor) Close() error {
	c.releasePage()
	c.loaded = false
	c.releaseReadLock()
	return nil
}

// ScanAll decodes every live row of a table in physical order, for both physical
// and virtual tables.
func ScanAll(t *Table) ([]Row, error) {
	iter, err := t.Scan()
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()

	var rows []Row
	for {
		r, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, r.Clone())
	}
}

// RowCount returns the number of live rows in the table. The read lock is
// taken internally; callers never lock.
func (t *Table) RowCount() int {
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowCountLocked()
}

// rowCountLocked is RowCount without acquiring the table lock; the caller must
// hold at least a read lock.
func (t *Table) rowCountLocked() int {
	if t.virtual {
		return len(t.virtualRows)
	}
	if t.pool == nil {
		return 0
	}
	ids := append([]page.ID(nil), t.heapPageIDs...)

	total := 0
	for _, id := range ids {
		f, err := t.pool.FetchPage(id)
		if err != nil {
			return total
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(id, false)
			return total
		}
		count := sp.SlotCount()
		for s := range count {
			if _, err := sp.Get(s); err == nil {
				total++
			}
		}
		_ = t.pool.UnpinPage(id, false)
	}
	return total
}

// RowAt decodes the row at the given physical RowID. The read lock is taken
// internally; callers never lock.
func (t *Table) RowAt(id page.RowID) ([]any, error) {
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtLocked(id)
}

// RowAtProjected decodes the row at the given physical RowID, decoding only the
// columns selected by project (len == len(ColumnMeta)); unselected columns are
// nil. A nil project, a length mismatch, or a table with composite columns falls
// back to RowAt. The read lock is taken internally; callers never lock.
func (t *Table) RowAtProjected(id page.RowID, project []bool) ([]any, error) {
	if !projectable(project, t.columnMeta) {
		return t.RowAt(id)
	}
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtProjectedLocked(id, project)
}

// rowAtProjectedLocked is RowAtProjected without acquiring the table lock; the
// caller must hold at least a read lock.
func (t *Table) rowAtProjectedLocked(id page.RowID, project []bool) ([]any, error) {
	if t.virtual {
		slot := int(id.SlotIndex())
		if slot < 1 || slot > len(t.virtualRows) {
			return nil, page.ErrInvalidSlotIndex
		}
		// Virtual rows are already in memory; the scan does not project them
		// either, so return the row as-is.
		return t.virtualRows[slot-1], nil
	}
	if t.pool == nil {
		return nil, ErrNoPool
	}
	pageID := id.PageID()
	slot := id.SlotIndex()
	f, err := t.pool.FetchPage(pageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.pool.UnpinPage(pageID, false) }()

	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		return nil, err
	}
	payload, err := sp.Get(slot)
	if err != nil {
		return nil, err
	}
	return t.decodePayloadProjected(payload, t.rowSchema(), project)
}

// decodePayloadProjected decodes a physical row payload into logical column
// values, materializing only the selected columns. projectable guarantees no
// composite columns, so the decoded leaves are the logical row.
func (t *Table) decodePayloadProjected(
	payload []byte,
	schema encoding.RowSchema,
	project []bool,
) ([]any, error) {
	values, _, err := t.decodeLeavesProjected(nil, payload, schema, project)
	if err != nil {
		return nil, err
	}
	return values, nil
}

// rowAtLocked is RowAt without acquiring the table lock; the caller must hold
// at least a read lock.
func (t *Table) rowAtLocked(id page.RowID) ([]any, error) {
	if t.virtual {
		slot := int(id.SlotIndex())
		if slot < 1 || slot > len(t.virtualRows) {
			return nil, page.ErrInvalidSlotIndex
		}
		return t.virtualRows[slot-1], nil
	}
	if t.pool == nil {
		return nil, ErrNoPool
	}
	pageID := id.PageID()
	slot := id.SlotIndex()
	f, err := t.pool.FetchPage(pageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.pool.UnpinPage(pageID, false) }()

	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		return nil, err
	}
	payload, err := sp.Get(slot)
	if err != nil {
		return nil, err
	}
	return t.decodePayload(payload, t.rowSchema())
}

// DecodePayload decodes a physical row payload into logical column values using
// the table's schema. Startup restore uses it to validate each slot so a corrupt
// row can be skipped rather than aborting the open.
func (t *Table) DecodePayload(payload []byte) ([]any, error) {
	return t.decodePayload(payload, t.rowSchema())
}

// rowSchema builds the flattened physical decode schema for the table: composite
// columns expand into one leaf per declared field, mirroring the encoder.
func (t *Table) rowSchema() encoding.RowSchema {
	return rowSchemaFor(t.columnMeta)
}

// rowSchemaFor builds the flattened physical decode schema for an explicit
// column-metadata slice, mirroring rowSchema. The row rewrite uses it to decode
// against the pre-drop schema and encode against the post-drop schema.
func rowSchemaFor(meta []ColumnMeta) encoding.RowSchema {
	var leafTypes []encoding.TypeID
	parentCount := 0
	for _, cm := range meta {
		if len(cm.CompositeFields) > 0 {
			for _, f := range cm.CompositeFields {
				leafTypes = append(leafTypes, f.TypeID)
			}
			parentCount++
			continue
		}
		leafTypes = append(leafTypes, cm.TypeID)
	}
	return encoding.RowSchema{Columns: leafTypes, ParentCount: parentCount}
}

// decodePayload decodes a physical row payload into logical column values,
// reassembling composite leaves into composite.Record values. A NULL parent
// contributes NULL leaves plus a parent-null flag, so parent-NULL vs leaf-NULL
// survives the round trip.
func (t *Table) decodePayload(payload []byte, schema encoding.RowSchema) ([]any, error) {
	leafValues, parentNulls, err := t.decodeLeaves(nil, payload, schema)
	if err != nil {
		return nil, err
	}
	// With no composite columns the logical row is exactly the decoded leaf
	// slice, so return it directly instead of copying it into a fresh row.
	if schema.ParentCount == 0 {
		return leafValues, nil
	}
	return t.assembleRow(leafValues, parentNulls), nil
}

// decodeLeaves decodes the physical leaves of a row payload, reusing leafBuf for
// the intermediate leaf-value slice when it has capacity. A hot caller (the scan
// cursor) threads the returned slice back in on the next row, so a scan does not
// allocate one values slice per row.
func (t *Table) decodeLeaves(leafBuf []any, payload []byte, schema encoding.RowSchema) ([]any, []bool, error) {
	return t.decodeLeavesProjected(leafBuf, payload, schema, nil)
}

// decodeLeavesProjected is decodeLeaves restricted to a projection: only the
// selected columns are materialized, the rest are nil. A nil project decodes
// every column.
func (t *Table) decodeLeavesProjected(
	leafBuf []any,
	payload []byte,
	schema encoding.RowSchema,
	project []bool,
) ([]any, []bool, error) {
	full, err := t.loadPayload(payload)
	if err != nil {
		return nil, nil, err
	}
	return encoding.DecodeRowIntoProjected(leafBuf, full, schema, project)
}

// assembleRow maps decoded physical leaves back to logical columns, reassembling
// composite leaves into composite.Record values.
func (t *Table) assembleRow(leafValues []any, parentNulls []bool) []any {
	row := make([]any, len(t.columnMeta))
	leafIdx := 0
	parentIdx := 0
	for i, cm := range t.columnMeta {
		if len(cm.CompositeFields) > 0 {
			parentNull := parentNulls != nil && parentIdx < len(parentNulls) &&
				parentNulls[parentIdx]
			if parentNull {
				row[i] = nil
			} else {
				fnMap := make(map[string]catalog.FieldID, len(cm.CompositeFields))
				for _, f := range cm.CompositeFields {
					fnMap[strings.ToLower(f.Name)] = f.ID
				}
				cv := &composite.Record{
					TypeID:     cm.TypeID,
					Fields:     make(map[catalog.FieldID]any, len(cm.CompositeFields)),
					FieldNames: fnMap,
				}
				for _, f := range cm.CompositeFields {
					cv.Fields[f.ID] = leafValues[leafIdx]
					leafIdx++
				}
				row[i] = cv
			}
			parentIdx++
			continue
		}
		row[i] = leafValues[leafIdx]
		leafIdx++
	}
	return row
}
