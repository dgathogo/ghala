package table

import (
	"errors"
	"io"
	"strings"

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

// RowIterator yields decoded rows in physical order. Next returns io.EOF once
// the source is exhausted; Close releases any held resources.
type RowIterator interface {
	Next() (Row, error)
	Close() error
}

// Scan returns an iterator over the table's rows. Physical tables iterate their
// heap chain through the buffer pool; virtual tables iterate their in-memory
// rows. The caller must Close the iterator.
func (t *Table) Scan() (RowIterator, error) {
	t.ReadLock()
	defer t.ReadUnlock()
	if t.virtual {
		return &sliceIterator{rows: t.virtualRows}, nil
	}
	return t.newCursorLocked()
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
// snapshots each page's bytes under the table read lock, so a concurrent writer
// cannot mutate a page mid-scan. A cursor is not safe for concurrent use.
type Cursor struct {
	tbl      *Table
	ids      []page.ID
	idx      int
	pageID   page.ID
	slot     uint16
	count    uint16
	loaded   bool
	lockHeld bool // the caller already holds the table write lock
	buf      []byte
	schema   encoding.RowSchema
}

// NewCursor snapshots the heap chain and returns a cursor over it. The caller
// must Close the cursor to release the pinned frame.
func (t *Table) NewCursor() (*Cursor, error) {
	t.ReadLock()
	defer t.ReadUnlock()
	return t.newCursorLocked()
}

// newCursorLocked is NewCursor without acquiring the table lock; the caller
// must hold at least a read lock.
func (t *Table) newCursorLocked() (*Cursor, error) {
	if t.pool == nil {
		return nil, ErrNoPool
	}
	ids := append([]page.ID(nil), t.heapPageIDs...)
	schema := t.rowSchema()
	return &Cursor{tbl: t, ids: ids, schema: schema, buf: make([]byte, page.PageSize)}, nil
}

// newCursorWriteLocked is newCursorLocked for a caller that already holds the
// table write lock: the cursor must not re-acquire the lock while iterating.
func (t *Table) newCursorWriteLocked() (*Cursor, error) {
	cur, err := t.newCursorLocked()
	if err != nil {
		return nil, err
	}
	cur.lockHeld = true
	return cur, nil
}

// Next returns the next live row, or io.EOF when the chain is exhausted.
func (c *Cursor) Next() (Row, error) {
	for {
		if !c.loaded {
			if c.idx >= len(c.ids) {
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
		sp, err := page.WrapSlottedPage(c.buf)
		if err != nil {
			return Row{}, err
		}
		payload, err := sp.Get(slot)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return Row{}, err
		}
		vals, err := c.tbl.decodePayload(payload, c.schema)
		if err != nil {
			return Row{}, err
		}
		return Row{RowID: page.NewRowID(c.pageID, slot), Values: vals}, nil
	}
}

// loadPage snapshots a heap page's bytes into the cursor's private buffer. The
// copy runs under the table read lock so a concurrent writer cannot mutate the
// page mid-copy; the frame is unpinned immediately afterwards.
func (c *Cursor) loadPage(id page.ID) error {
	if !c.lockHeld {
		c.tbl.ReadLock()
		defer c.tbl.ReadUnlock()
	}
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
	copy(c.buf, f.Data())
	if err := c.tbl.pool.UnpinPage(id, false); err != nil {
		return err
	}
	c.pageID = id
	c.slot = 0
	c.loaded = true
	return nil
}

// Close releases the cursor; it holds no pins between pages.
func (c *Cursor) Close() error {
	c.loaded = false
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
		rows = append(rows, r)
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
	var leafTypes []encoding.TypeID
	parentCount := 0
	for _, cm := range t.columnMeta {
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
	leafValues, parentNulls, err := encoding.DecodeRow(payload, schema)
	if err != nil {
		return nil, err
	}
	row := make([]any, len(t.columnMeta))
	leafIdx := 0
	parentIdx := 0
	for i, cm := range t.columnMeta {
		if len(cm.CompositeFields) > 0 {
			parentNull := parentNulls != nil && parentIdx < len(parentNulls) && parentNulls[parentIdx]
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
	return row, nil
}
