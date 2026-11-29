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

// BatchRowIterator is a RowIterator that can also yield a whole page's rows at
// once. The heap page is the natural batch unit: the decode loop already walks
// one page at a time, so a batch consumer pays one call per page instead of one
// per row. The returned batch is owned by the iterator and is valid only until
// the next call; a consumer that retains a row must copy it.
type BatchRowIterator interface {
	RowIterator
	NextBatch() (*Batch, error)
	// BatchesPage reports whether NextBatch yields a whole page at once. A
	// composite-column table or a merged workspace view yields one row per call
	// and reports false, so a batch consumer can skip the batch path when it
	// would only add overhead.
	BatchesPage() bool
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
	return t.ScanProjectedFiltered(project, nil)
}

// ScanProjectedFiltered is ScanProjected that also evaluates filter on raw V3
// row bytes prior to column decoding, skipping non-matching slots. Virtual or
// composite tables fall back cleanly while still honoring project.
func (t *Table) ScanProjectedFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error) {
	if !projectable(project, t.columnMeta) {
		project = nil
	}
	if t.virtual {
		return &sliceIterator{rows: t.virtualRows}, nil
	}
	cur, err := t.newCursorProjected(project)
	if err != nil {
		return nil, err
	}
	cur.rawFilter = filter
	return cur, nil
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
	rows  [][]any
	idx   int
	batch Batch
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

// NextBatch returns the remaining virtual rows as one batch, or io.EOF when the
// iterator is exhausted. Virtual rows are immutable once built, so the batch
// references them directly rather than copying.
func (s *sliceIterator) NextBatch() (*Batch, error) {
	if s.idx >= len(s.rows) {
		return nil, io.EOF
	}
	s.batch.RowIDs = s.batch.RowIDs[:0]
	s.batch.Rows = s.batch.Rows[:0]
	for s.idx < len(s.rows) {
		row := s.rows[s.idx]
		s.idx++
		s.batch.RowIDs = append(s.batch.RowIDs, page.NewRowID(0, uint16(s.idx)))
		s.batch.Rows = append(s.batch.Rows, row)
	}
	return &s.batch, nil
}

// BatchesPage reports that a virtual scan batches all its remaining rows in one
// call.
func (s *sliceIterator) BatchesPage() bool { return true }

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
	tbl         *Table
	ids         []page.ID
	schema      encoding.RowSchema
	idx         int
	pageID      page.ID
	slot        uint16
	count       uint16
	loaded      bool
	lockHeld    bool              // the caller already holds the table write lock
	frame       *buffer.Frame     // pinned frame of the current page
	sp          *page.SlottedPage // wrapped over the pinned frame's bytes
	release     func()            // releases the scan's read lock; nil when lockHeld
	released    sync.Once
	leafBuf     []any  // reused leaf-value slice for decodePayload (one per cursor)
	rowBuf      []any  // reused logical-row slice for a non-composite table (one per cursor)
	overflowBuf []byte // reused reassembly buffer for overflow rows (one per cursor)
	project     []bool // columns to decode; nil decodes every column
	rawFilter   *encoding.RawFilterSpec

	// Batch transport: ncols is the flattened physical column count, flat is the
	// reusable backing array for a page's decoded rows, and batch wraps them.
	// NextBatch lays row i at flat[i*ncols:(i+1)*ncols], so a whole page costs one
	// allocation instead of one per row.
	ncols int
	flat  []any
	batch Batch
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
	schema := t.rowSchema()
	return &Cursor{tbl: t, ids: ids, schema: schema, ncols: len(schema.Columns)}
}

// newCursorReadLocked builds a cursor that neither acquires nor releases the
// table read lock: the caller holds it for the scan's lifetime (a query's read
// session), so no per-scan lock is taken and no nested read lock can re-enter.
func (t *Table) newCursorReadLocked(project []bool) (*Cursor, error) {
	if t.pool == nil {
		return nil, ErrNoPool
	}
	cur := t.newCursorLocked()
	cur.project = project
	cur.lockHeld = true
	return cur, nil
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
			values, matched, err := c.decodeSlotIfMatching(c.rowBuf, payload)
			if err != nil {
				return Row{}, err
			}
			if !matched {
				continue
			}
			c.rowBuf = values
			return Row{RowID: rowID, Values: values}, nil
		}
		leafValues, parentNulls, overBuf, err := c.tbl.decodeLeavesProjectedWithBuf(
			c.leafBuf, c.overflowBuf, payload, c.schema, c.project, false,
		)
		c.overflowBuf = overBuf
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

// BatchesPage reports whether NextBatch yields a whole page at once. A table
// with composite columns reassembles each row into a fresh record, so it yields
// one row per call and reports false.
func (c *Cursor) BatchesPage() bool { return c.schema.ParentCount == 0 }

// NextBatch decodes the current heap page's remaining live rows into one
// reusable batch and returns it, or io.EOF when the chain is exhausted. It is
// the batch-transport counterpart to Next: a consumer that drains a scan in
// batches pays one call per page instead of one per row. The returned batch is
// borrowed — it is valid only until the next NextBatch call.
//
// A table with composite columns reassembles each row into freshly allocated
// records, which do not fit the flat batch buffer, so those scans yield one row
// per batch (still a BatchRowIterator, just not batched).
func (c *Cursor) NextBatch() (*Batch, error) {
	if c.schema.ParentCount != 0 {
		row, err := c.Next()
		if err != nil {
			return nil, err
		}
		c.batch.RowIDs = append(c.batch.RowIDs[:0], row.RowID)
		c.batch.Rows = append(c.batch.Rows[:0], row.Values)
		return &c.batch, nil
	}
	for {
		if !c.loaded {
			c.releasePage()
			if c.idx >= len(c.ids) {
				c.releaseReadLock()
				return nil, io.EOF
			}
			id := c.ids[c.idx]
			c.idx++
			if err := c.loadPage(id); err != nil {
				return nil, err
			}
		}
		if c.slot >= c.count {
			c.loaded = false
			continue
		}
		if err := c.decodeBatch(); err != nil {
			return nil, err
		}
		if len(c.batch.RowIDs) == 0 {
			// Every remaining slot on the page was dead; advance to the next page.
			c.loaded = false
			continue
		}
		return &c.batch, nil
	}
}

// decodeBatch decodes the current page's remaining live slots into the cursor's
// reusable batch. The rows are laid out in one flat backing array — row i at
// flat[i*ncols:(i+1)*ncols] — sized once for the whole page, so a page costs one
// allocation, not one per row. The batch's RowIDs and Rows slices are reused
// across pages.
func (c *Cursor) decodeBatch() error {
	c.batch.RowIDs = c.batch.RowIDs[:0]
	c.batch.Rows = c.batch.Rows[:0]
	// The page's slot count is an upper bound on its live rows, so size the flat
	// buffer once for the whole page instead of growing it per row.
	c.ensureFlat(int(c.count))
	for c.slot < c.count {
		slot := c.slot
		c.slot++
		payload, err := c.sp.Get(slot)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return err
		}
		i := len(c.batch.RowIDs)
		// Cap each row at ncols so the rows do not share spare capacity: a
		// consumer that appends to a borrowed row reallocates instead of silently
		// writing into the next row's slot in the flat buffer.
		row := c.flat[i*c.ncols : (i+1)*c.ncols : (i+1)*c.ncols]
		values, matched, derr := c.decodeSlotIfMatching(row, payload)
		if derr != nil {
			return derr
		}
		if !matched {
			continue
		}
		c.batch.RowIDs = append(c.batch.RowIDs, page.NewRowID(c.pageID, slot))
		c.batch.Rows = append(c.batch.Rows, values)
	}
	return nil
}

// decodeSlotIfMatching evaluates any cursor raw-byte pre-filter on payload
// before materializing selected columns into dst.
func (c *Cursor) decodeSlotIfMatching(dst []any, payload []byte) (values []any, matched bool, err error) {
	if c.rawFilter != nil && c.schema.ParentCount == 0 {
		full, overBuf, lerr := c.tbl.loadPayloadInto(c.overflowBuf, payload)
		c.overflowBuf = overBuf
		if lerr != nil {
			return nil, false, lerr
		}
		match, decided, ferr := encoding.EvalRawFilter(full, c.schema, c.rawFilter)
		if ferr != nil {
			return nil, false, ferr
		}
		if decided && !match {
			return nil, false, nil
		}
		vals, _, derr := encoding.DecodeRowIntoProjected(dst, full, c.schema, c.project)
		if derr != nil {
			return nil, false, derr
		}
		return vals, true, nil
	}
	vals, _, overBuf, err := c.tbl.decodeLeavesProjectedWithBuf(
		dst, c.overflowBuf, payload, c.schema, c.project, false,
	)
	c.overflowBuf = overBuf
	if err != nil {
		return nil, false, err
	}
	return vals, true, nil
}

// ensureFlat grows the cursor's flat batch buffer to hold at least rows rows of
// ncols values, reusing its backing array when it is large enough. It is called
// once per page, so a scan of same-sized pages allocates the buffer once.
func (c *Cursor) ensureFlat(rows int) {
	need := rows * c.ncols
	if cap(c.flat) >= need {
		c.flat = c.flat[:need]
		return
	}
	c.flat = make([]any, need)
}

// loadPage pins the page's frame and wraps it in place; the frame stays pinned
// until the cursor advances past it or closes.
func (c *Cursor) loadPage(id page.ID) error {
	f, err := c.tbl.pool.FetchPageWithReadAhead(id, 16)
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
	if t.rowCountValid.Load() {
		return int(t.rowCountCached.Load())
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
	t.rowCountCached.Store(int64(total))
	t.rowCountValid.Store(true)
	return total
}

// RowAt decodes the row at the given physical RowID. The read lock is taken
// internally; callers never lock.
func (t *Table) RowAt(id page.RowID) ([]any, error) {
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtLocked(id)
}

// RowExists checks whether id refers to a live slot without decoding any columns.
func (t *Table) RowExists(id page.RowID) error {
	t.ReadLock()
	defer t.ReadUnlock()
	if t.virtual {
		slot := int(id.SlotIndex())
		if slot < 1 || slot > len(t.virtualRows) {
			return page.ErrInvalidSlotIndex
		}
		return nil
	}
	if t.pool == nil {
		return ErrNoPool
	}
	pageID := id.PageID()
	slot := id.SlotIndex()
	f, err := t.pool.FetchPage(pageID)
	if err != nil {
		return err
	}
	defer func() { _ = t.pool.UnpinPage(pageID, false) }()

	sp, err := page.WrapSlottedPageValue(f.Data())
	if err != nil {
		return err
	}
	_, err = sp.Get(slot)
	return err
}

// RowAtProjected decodes the row at the given physical RowID, decoding only the
// columns selected by project (len == len(ColumnMeta)); unselected columns are
// nil. A nil project, a length mismatch, or a table with composite columns falls
// back to RowAt. The read lock is taken internally; callers never lock.
func (t *Table) RowAtProjected(id page.RowID, project []bool) ([]any, error) {
	return t.RowAtProjectedInto(nil, id, project)
}

// RowAtProjectedInto is RowAtProjected decoding into dst when it has capacity, so
// a caller that decodes many rows (an index probe) reuses one buffer instead of
// allocating a slice per row. The returned slice may alias dst; the caller must
// not retain it past the next call. A nil dst allocates.
func (t *Table) RowAtProjectedInto(dst []any, id page.RowID, project []bool) ([]any, error) {
	row, _, err := t.RowAtProjectedIntoBuf(dst, nil, id, project)
	return row, err
}

// RowAtProjectedIntoBuf is RowAtProjectedInto that also reuses overflowBuf
// across overflow-row reassemblies.
func (t *Table) RowAtProjectedIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if !projectable(project, t.columnMeta) {
		project = nil
	}
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtProjectedLockedIntoBuf(dst, overflowBuf, id, project, false)
}

// RowAtProjectedIntoBufBorrowedJSONB implements OverflowJSONBBorrower, returning
// zero-copy TypeJSONB slices into overflowBuf for overflow payloads while still
// copying inline rows stored directly in buffer-pool frames.
func (t *Table) RowAtProjectedIntoBufBorrowedJSONB(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if !projectable(project, t.columnMeta) {
		project = nil
	}
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtProjectedLockedIntoBuf(dst, overflowBuf, id, project, true)
}

// RowAtProjectedFilteredIntoBuf implements FilteredRowReader by testing filter
// against raw encoded bytes before decoding row columns when safe.
func (t *Table) RowAtProjectedFilteredIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	if !projectable(project, t.columnMeta) {
		project = nil
	}
	t.ReadLock()
	defer t.ReadUnlock()
	return t.rowAtProjectedFilteredLockedIntoBuf(dst, overflowBuf, id, project, false, filter)
}

// rowAtProjectedLockedIntoBuf is RowAtProjectedIntoBuf without acquiring the
// table lock, reusing overflowBuf across overflow-row reassemblies; the caller
// must hold at least a read lock.
func (t *Table) rowAtProjectedLockedIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	borrowOverflowJSONB bool,
) ([]any, []byte, error) {
	row, _, nextBuf, err := t.rowAtProjectedFilteredLockedIntoBuf(
		dst, overflowBuf, id, project, borrowOverflowJSONB, nil,
	)
	return row, nextBuf, err
}

func (t *Table) rowAtProjectedFilteredLockedIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	borrowOverflowJSONB bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	if t.virtual {
		slot := int(id.SlotIndex())
		if slot < 1 || slot > len(t.virtualRows) {
			return nil, false, overflowBuf, page.ErrInvalidSlotIndex
		}
		// Virtual rows are already in memory; the scan does not project them
		// either, so return the row as-is.
		return t.virtualRows[slot-1], true, overflowBuf, nil
	}
	if t.pool == nil {
		return nil, false, overflowBuf, ErrNoPool
	}
	pageID := id.PageID()
	slot := id.SlotIndex()
	f, err := t.pool.FetchPage(pageID)
	if err != nil {
		return nil, false, overflowBuf, err
	}
	defer func() { _ = t.pool.UnpinPage(pageID, false) }()

	sp, err := page.WrapSlottedPageValue(f.Data())
	if err != nil {
		return nil, false, overflowBuf, err
	}
	payload, err := sp.Get(slot)
	if err != nil {
		return nil, false, overflowBuf, err
	}
	schema := t.rowSchema()
	if filter != nil && schema.ParentCount == 0 {
		full, nextBuf, lerr := t.loadPayloadInto(overflowBuf, payload)
		if lerr != nil {
			return nil, false, nextBuf, lerr
		}
		if match, decided, ferr := encoding.EvalRawFilter(full, schema, filter); ferr == nil && decided && !match {
			return dst, false, nextBuf, nil
		}
		values, _, derr := decodeLoadedLeavesProjected(dst, full, payload, schema, project, borrowOverflowJSONB)
		if derr != nil {
			return nil, false, nextBuf, derr
		}
		return values, true, nextBuf, nil
	}
	if schema.ParentCount == 0 {
		values, _, nextBuf, derr := t.decodeLeavesProjectedWithBuf(
			dst, overflowBuf, payload, schema, project, borrowOverflowJSONB,
		)
		if derr != nil {
			return nil, false, nextBuf, derr
		}
		return values, true, nextBuf, nil
	}
	leafValues, parentNulls, nextBuf, derr := t.decodeLeavesProjectedWithBuf(
		nil, overflowBuf, payload, schema, nil, borrowOverflowJSONB,
	)
	if derr != nil {
		return nil, false, nextBuf, derr
	}
	return append(dst[:0], t.assembleRow(leafValues, parentNulls)...), true, nextBuf, nil
}

// readSlotAndRowLockedInto fetches the raw slot image and decodes its logical
// row in a single page pin, reusing leafBuf and overflowBuf across calls. The
// caller must hold at least the table read lock.
func (t *Table) readSlotAndRowLockedInto(
	id page.RowID,
	leafBuf []any,
	overflowBuf []byte,
) (slotPayload []byte, row []any, nextOverflow []byte, err error) {
	if t.virtual {
		slot := int(id.SlotIndex())
		if slot < 1 || slot > len(t.virtualRows) {
			return nil, nil, overflowBuf, page.ErrInvalidSlotIndex
		}
		return nil, t.virtualRows[slot-1], overflowBuf, nil
	}
	if t.pool == nil {
		return nil, nil, overflowBuf, ErrNoPool
	}
	pageID := id.PageID()
	f, err := t.pool.FetchPage(pageID)
	if err != nil {
		return nil, nil, overflowBuf, err
	}
	defer func() { _ = t.pool.UnpinPage(pageID, false) }()

	sp, err := page.WrapSlottedPageValue(f.Data())
	if err != nil {
		return nil, nil, overflowBuf, err
	}
	rawSlot, err := sp.Get(id.SlotIndex())
	if err != nil {
		return nil, nil, overflowBuf, err
	}
	slotPayload = make([]byte, len(rawSlot))
	copy(slotPayload, rawSlot)

	schema := t.rowSchema()
	if schema.ParentCount == 0 {
		values, _, nextBuf, derr := t.decodeLeavesProjectedWithBuf(leafBuf, overflowBuf, rawSlot, schema, nil, false)
		if derr != nil {
			return nil, nil, nextBuf, derr
		}
		return slotPayload, values, nextBuf, nil
	}
	leafValues, parentNulls, nextBuf, derr := t.decodeLeavesProjectedWithBuf(
		nil, overflowBuf, rawSlot, schema, nil, false,
	)
	if derr != nil {
		return nil, nil, nextBuf, derr
	}
	return slotPayload, append(leafBuf[:0], t.assembleRow(leafValues, parentNulls)...), nextBuf, nil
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

	sp, err := page.WrapSlottedPageValue(f.Data())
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

// rowSchema returns the table's flattened physical decode schema. It reads the
// value cached at construction and on every columnMeta mutation, so a row decode
// does not rebuild the schema.
func (t *Table) rowSchema() encoding.RowSchema {
	return t.rowSchemaCache
}

// rebuildRowSchema recomputes the cached decode schema from columnMeta. Every
// mutation of columnMeta must call it so rowSchema() stays in sync.
func (t *Table) rebuildRowSchema() {
	t.rowSchemaCache = rowSchemaFor(t.columnMeta)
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
	values, parentNulls, _, err := t.decodeLeavesProjectedWithBuf(leafBuf, nil, payload, schema, project, false)
	return values, parentNulls, err
}

func (t *Table) decodeLeavesProjectedWithBuf(
	leafBuf []any,
	overflowBuf []byte,
	payload []byte,
	schema encoding.RowSchema,
	project []bool,
	borrowOverflowJSONB bool,
) ([]any, []bool, []byte, error) {
	full, nextBuf, err := t.loadPayloadInto(overflowBuf, payload)
	if err != nil {
		return nil, nil, nextBuf, err
	}
	values, parentNulls, err := decodeLoadedLeavesProjected(
		leafBuf, full, payload, schema, project, borrowOverflowJSONB,
	)
	return values, parentNulls, nextBuf, err
}

func decodeLoadedLeavesProjected(
	leafBuf []any,
	full []byte,
	payload []byte,
	schema encoding.RowSchema,
	project []bool,
	borrowOverflowJSONB bool,
) ([]any, []bool, error) {
	// Never borrow directly out of a buffer-pool frame: only overflow rows
	// assembled into caller-owned nextBuf are safe to borrow from.
	if borrowOverflowJSONB && len(payload) > 0 && payload[0] == rowFormatV4Tag {
		return encoding.DecodeRowIntoProjectedBorrowedJSONB(leafBuf, full, schema, project)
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
