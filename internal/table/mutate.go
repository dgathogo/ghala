package table

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
)

// ErrConstraintViolation indicates a primary key or unique index constraint
// collision detected at the storage boundary.
var ErrConstraintViolation = errors.New("ghala: constraint violation")

// SerializeRow encodes a row's logical values into the physical payload stored
// in the heap. Composite columns flatten into one leaf per declared field, in
// declaration order; a NULL parent contributes NULL leaves plus a parent-null
// flag so parent-NULL vs leaf-NULL survives the round trip. Enum columns given
// as strings are converted to declaration-order enum values.
func SerializeRow(tbl *Table, vals []any) ([]byte, error) {
	return serializeRowWithMeta(tbl.columnMeta, vals)
}

// serializeRowWithMeta encodes vals against an explicit column-metadata slice.
// It is the shared implementation behind SerializeRow and the row rewrite that
// ALTER TABLE DROP COLUMN performs: the rewrite encodes against the shorter
// post-drop schema while the live table still carries the old one.
func serializeRowWithMeta(meta []ColumnMeta, vals []any) ([]byte, error) {
	return serializeRowWithMetaLimit(meta, vals, true)
}

// serializeRowWithMetaUnbounded encodes a row without the MaxRowSize limit, for
// a row that will be split across overflow pages.
func serializeRowWithMetaUnbounded(meta []ColumnMeta, vals []any) ([]byte, error) {
	return serializeRowWithMetaLimit(meta, vals, false)
}

// serializeRowForStorage encodes a row for the heap, falling back to the
// unbounded encoder when the row does not fit a page. The caller splits an
// oversized payload into overflow pages. A row larger than PageSize fails the
// bounded encoder with ErrBufferTooSmall before it can report ErrRowTooLarge,
// so both are treated as "too large".
func serializeRowForStorage(meta []ColumnMeta, vals []any) ([]byte, error) {
	payload, err := serializeRowWithMeta(meta, vals)
	if errors.Is(err, encoding.ErrRowTooLarge) || errors.Is(err, encoding.ErrBufferTooSmall) {
		return serializeRowWithMetaUnbounded(meta, vals)
	}
	return payload, err
}

func serializeRowWithMetaLimit(meta []ColumnMeta, vals []any, bounded bool) ([]byte, error) {
	// Preallocate exact physical capacity: composites expand to one leaf per
	// declared field, scalars contribute one leaf each. SerializeRow runs per
	// row on insert/update/delete, so per-row growth reallocations add up.
	leafCap := len(vals)
	parentCap := 0
	if len(meta) == len(vals) {
		leafCap = 0
		for _, cm := range meta {
			if len(cm.CompositeFields) > 0 {
				leafCap += len(cm.CompositeFields)
				parentCap++
			} else {
				leafCap++
			}
		}
	}
	colTypes := make([]encoding.TypeID, 0, leafCap)
	encodedValues := make([]any, 0, leafCap)
	var parentNulls []bool
	if parentCap > 0 {
		parentNulls = make([]bool, 0, parentCap)
	}

	if len(meta) == len(vals) {
		for i, val := range vals {
			if i >= len(meta) {
				break
			}
			cm := meta[i]

			// Composite columns flatten into one physical leaf per declared field,
			// in declaration order. A NULL parent contributes NULL leaves plus a
			// parent-null flag so parent-NULL vs leaf-NULL survives the round trip.
			if len(cm.CompositeFields) > 0 {
				cv, _ := val.(*composite.Record)
				parentNull := cv == nil || cv.Null
				parentNulls = append(parentNulls, parentNull)
				for _, f := range cm.CompositeFields {
					colTypes = append(colTypes, f.TypeID)
					if parentNull {
						encodedValues = append(encodedValues, nil)
					} else {
						encodedValues = append(encodedValues, cv.Fields[f.ID])
					}
				}
				continue
			}

			typeID := cm.TypeID
			if typeID == 0 {
				typeID = inferTypeID(val)
			}

			// Convert string to EnumValue if column is an enum: the value stored
			// is the member's declared 16-bit value, not the label's position.
			encoded := val
			converted := false
			if (typeID >= encoding.FirstUserTypeID || typeID == encoding.TypeEnum) &&
				len(cm.EnumValues) > 0 {
				if str, ok := val.(string); ok {
					if memberValue, found := cm.EnumValueOf(str); found {
						encoded = encoding.EnumValue{
							TypeID: typeID,
							Value:  memberValue,
						}
						converted = true
					}
				}
			}
			// Temporal columns accept human-readable strings at the storage
			// boundary, mirroring the statement layer's conversion.
			if str, ok := val.(string); ok && !converted {
				switch typeID {
				case encoding.TypeTimestampTZ:
					if ts, err := encoding.ParseTimestampTZ(str); err == nil {
						encoded = ts
						converted = true
					}
				case encoding.TypeDate:
					if d, err := encoding.ParseDate(str); err == nil {
						encoded = d
						converted = true
					}
				case encoding.TypeTime:
					if tod, err := encoding.ParseTimeOfDay(str); err == nil {
						encoded = tod
						converted = true
					}
				}
			}
			// A json column accepts JSON text, maps, and arrays at the storage
			// boundary, mirroring the statement layer's conversion.
			if !converted && typeID == encoding.TypeJSONB {
				switch v := val.(type) {
				case string:
					if bin, err := jsonb.Encode([]byte(v)); err == nil {
						encoded = bin
					}
				case map[string]any, []any:
					if raw, err := json.Marshal(v); err == nil {
						if bin, err := jsonb.Encode(raw); err == nil {
							encoded = bin
						}
					}
				}
			}
			colTypes = append(colTypes, typeID)
			encodedValues = append(encodedValues, encoded)
		}
	} else {
		for _, v := range vals {
			colTypes = append(colTypes, inferTypeID(v))
			encodedValues = append(encodedValues, v)
		}
	}

	schema := encoding.RowSchema{Columns: colTypes, ParentCount: len(parentNulls)}
	if !bounded {
		return encoding.EncodeRowUnbounded(schema, encodedValues, parentNulls)
	}
	var buf [page.PageSize]byte
	n, err := encoding.EncodeRow(buf[:], schema, encodedValues, parentNulls)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, nil
}

// CellUpdate is a single column assignment applied to the row identified by its
// physical RowID.
type CellUpdate struct {
	RowID  page.RowID
	ColIdx int
	NewVal any
}

// RowUndo captures the prior state of a row changed by a mutation so an aborted
// transaction can reverse it without disturbing rows written by other
// transactions.
type RowUndo struct {
	RowID    page.RowID
	Payload  []byte // prior payload; nil when the row was newly inserted
	Inserted bool
}

// UndoRows reverses a batch of row-level changes in reverse order: an inserted
// row's slot is marked dead, and an updated or deleted row's prior payload is
// restored in place. The write lock is taken internally; callers never lock.
func (t *Table) UndoRows(entries []RowUndo) error {
	t.WriteLock()
	defer t.WriteUnlock()
	return t.undoRowsLocked(entries)
}

// undoRowsLocked is UndoRows without acquiring the table lock; the caller must
// hold the table write lock.
func (t *Table) undoRowsLocked(entries []RowUndo) error {
	for _, e := range slices.Backward(entries) {
		if e.Inserted {
			if err := t.DeleteSlot(e.RowID); err != nil {
				return err
			}
			continue
		}
		if err := t.RestoreSlot(e.RowID, e.Payload); err != nil {
			return err
		}
	}
	return nil
}

// RewriteRows re-encodes every live row against the table's schema with the
// column at dropIdx removed. It is the storage half of ALTER TABLE DROP COLUMN:
// the live schema is left untouched so the caller can frame the rewritten pages
// and only then drop the column from the table and catalog. Rows only shrink, so
// each slot is updated in place and its RowID stays valid.
//
// It returns the heap pages it touched (for WAL framing) and undo entries that
// restore the prior payloads, so a failed DDL can revert the rewrite. The write
// lock is taken internally; callers never lock.
func (t *Table) RewriteRows(dropIdx int) ([]page.ID, []RowUndo, error) {
	t.WriteLock()
	defer t.WriteUnlock()

	if t.virtual {
		return nil, nil, errors.New("ghala: RewriteRows requires a physical table")
	}
	if t.pool == nil {
		return nil, nil, ErrNoPool
	}
	if dropIdx < 0 || dropIdx >= len(t.columnMeta) {
		return nil, nil, fmt.Errorf("ghala: column index %d out of range", dropIdx)
	}

	newMeta := make([]ColumnMeta, 0, len(t.columnMeta)-1)
	newMeta = append(newMeta, t.columnMeta[:dropIdx]...)
	newMeta = append(newMeta, t.columnMeta[dropIdx+1:]...)
	oldSchema := t.rowSchema()

	ids := append([]page.ID(nil), t.heapPageIDs...)
	var touched []page.ID
	seen := make(map[page.ID]bool)
	mark := func(id page.ID) {
		if !seen[id] {
			seen[id] = true
			touched = append(touched, id)
		}
	}
	var undo []RowUndo
	for _, id := range ids {
		f, err := t.pool.FetchPage(id)
		if err != nil {
			return nil, nil, err
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(id, false)
			return nil, nil, err
		}
		count := sp.SlotCount()
		changed := false
		for slot := range count {
			payload, err := sp.Get(slot)
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			if err != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, nil, err
			}
			oldVals, err := t.decodePayload(payload, oldSchema)
			if err != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, nil, err
			}
			newVals := make([]any, 0, len(oldVals)-1)
			newVals = append(newVals, oldVals[:dropIdx]...)
			newVals = append(newVals, oldVals[dropIdx+1:]...)
			newPayload, err := serializeRowForStorage(newMeta, newVals)
			if err != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, nil, err
			}
			slotPayload, overflowPages, serr := t.storePayload(newPayload)
			if serr != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, nil, serr
			}
			prior := append([]byte(nil), payload...)
			if err := sp.Update(slot, slotPayload); err != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, nil, err
			}
			for _, oid := range overflowPages {
				mark(oid)
			}
			undo = append(undo, RowUndo{RowID: page.NewRowID(id, slot), Payload: prior})
			changed = true
		}
		if changed {
			mark(id)
		}
		if err := t.pool.UnpinPage(id, changed); err != nil {
			return nil, nil, err
		}
	}
	return touched, undo, nil
}

// RebuildIndexes refills every live index tree from the table's current rows.
// Reverting applied changes restores payloads in place but cannot undo the
// key movements the apply made in the trees, so the reverter rebuilds; the
// trees keep their page chains and allocators.
func (t *Table) RebuildIndexes(cat *catalog.Catalog) error {
	t.WriteLock()
	defer t.WriteUnlock()
	for _, idx := range t.indexes {
		tree, live := t.indexTrees[idx.Name]
		if !live || tree == nil {
			continue
		}
		if err := rebuildIndexTree(t, cat, idx, tree); err != nil {
			return err
		}
	}
	return nil
}

// rebuildIndexTree refills an existing index tree from the table's current
// rows. The tree keeps its page chain and allocator, so a rebuild that outgrows
// the chain still splits cleanly.
func rebuildIndexTree(tbl *Table, cat *catalog.Catalog, idx IndexMeta, tree *index.Tree) error {
	if err := tree.Clear(); err != nil {
		return err
	}
	iter, err := tbl.scanLocked()
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
		if idx.IsText {
			if kerr := VisitTextIndexKeysForRow(tbl, idx, row.Values, row.RowID, func(k []byte) error {
				return tree.Insert(k, row.RowID)
			}); kerr != nil {
				return kerr
			}
			continue
		}
		key, ok, kerr := IndexKeyForRow(tbl, cat, idx, row.Values)
		if kerr != nil || (!ok && len(idx.Columns) == 1) || key == nil {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			return err
		}
	}
	return nil
}

// InsertRows appends already-evaluated rows to the table's heap chain and
// inserts their secondary index keys. It first rejects any row that would
// collide with an existing entry in a unique index. The write lock is taken
// internally; callers never lock. It returns the physical RowID of each
// inserted row, the IDs of the heap pages touched (so the caller can frame
// each page for WAL replay), and the undo entries that reverse the insert.
func (t *Table) InsertRows(
	rows [][]any,
	cat *catalog.Catalog,
) ([]page.RowID, []page.ID, []RowUndo, error) {
	t.WriteLock()
	defer t.WriteUnlock()
	return insertRowsLocked(t, rows, cat)
}

// insertRowsLocked is InsertRows without acquiring the table lock; the caller
// must hold the table write lock.
func insertRowsLocked(
	tbl *Table,
	rows [][]any,
	cat *catalog.Catalog,
) ([]page.RowID, []page.ID, []RowUndo, error) {
	var (
		batchUnique map[string]map[string]struct{}
		keyBuf      []byte
		idBuf       []page.RowID
	)
	for _, r := range rows {
		for _, idx := range tbl.indexes {
			if !idx.IsUnique || idx.IsText {
				continue
			}
			tree := tbl.indexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, err := IndexKeyForRowInto(keyBuf[:0], tbl, cat, idx, r)
			if err != nil {
				return nil, nil, nil, err
			}
			keyBuf = key
			if !ok {
				continue
			}
			if batchUnique == nil {
				batchUnique = make(map[string]map[string]struct{})
			}
			seenKeys := batchUnique[idx.Name]
			if seenKeys == nil {
				seenKeys = make(map[string]struct{}, len(rows))
				batchUnique[idx.Name] = seenKeys
			}
			kStr := string(key)
			if _, dup := seenKeys[kStr]; dup {
				return nil, nil, nil, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
			seenKeys[kStr] = struct{}{}
			ids, err := tree.LookupRangeInto(idBuf[:0], key, key, true, true)
			if err != nil {
				return nil, nil, nil, err
			}
			idBuf = ids
			if len(ids) > 0 {
				return nil, nil, nil, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
		}
	}

	payloads, err := encodeInsertPayloads(tbl.columnMeta, rows)
	if err != nil {
		return nil, nil, nil, err
	}
	rowIDs, touched, err := tbl.AppendPayloads(payloads)
	undo := make([]RowUndo, len(rowIDs))
	for i, id := range rowIDs {
		undo[i] = RowUndo{RowID: id, Inserted: true}
	}
	if err != nil {
		return rowIDs, touched, undo, err
	}

	if len(rows) >= batchSortThreshold {
		if ierr := insertBatchIndexesLocked(tbl, cat, rows, rowIDs); ierr != nil {
			return rowIDs, touched, undo, ierr
		}
	} else {
		for i, row := range rows {
			for _, idx := range tbl.indexes {
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				if idx.IsText {
					rowID := rowIDs[i]
					if kerr := VisitTextIndexKeysForRow(tbl, idx, row, rowID, func(k []byte) error {
						return tree.Insert(k, rowID)
					}); kerr != nil {
						return rowIDs, touched, undo, kerr
					}
					continue
				}
				key, ok, err := IndexKeyForRowInto(keyBuf[:0], tbl, cat, idx, row)
				if err != nil {
					return rowIDs, touched, undo, err
				}
				keyBuf = key
				if (!ok && len(idx.Columns) == 1) || key == nil {
					continue
				}
				if err := tree.Insert(key, rowIDs[i]); err != nil {
					return rowIDs, touched, undo, err
				}
			}
		}
	}
	tbl.noteAutoIncrementLocked(rows)
	return rowIDs, touched, undo, nil
}

const batchSortThreshold = 16

func cmpBulkEntry(a, b index.BulkEntry) int {
	if c := bytes.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	return cmp.Compare(a.RowID, b.RowID)
}

func sortBulkEntries(entries []index.BulkEntry) {
	if len(entries) > 1 {
		slices.SortFunc(entries, cmpBulkEntry)
	}
}

func insertBatchIndexesLocked(
	tbl *Table,
	cat *catalog.Catalog,
	rows [][]any,
	rowIDs []page.RowID,
) error {
	var keyBuf []byte
	type keySpan struct {
		off int
		ln  int
		rid page.RowID
	}
	for _, idx := range tbl.indexes {
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		if idx.IsText {
			var slab []byte
			var rids []page.RowID
			for i, row := range rows {
				rowID := rowIDs[i]
				if err := VisitTextIndexKeysForRow(tbl, idx, row, rowID, func(k []byte) error {
					slab = append(slab, k...)
					rids = append(rids, rowID)
					return nil
				}); err != nil {
					return err
				}
			}
			if len(rids) == 0 {
				continue
			}
			entries := make([]index.BulkEntry, len(rids))
			for j, rid := range rids {
				off := j * textIndexKeySize
				entries[j] = index.BulkEntry{
					Key:   slab[off : off+textIndexKeySize : off+textIndexKeySize],
					RowID: rid,
				}
			}
			sortBulkEntries(entries)
			if err := tree.InsertSorted(entries); err != nil {
				return err
			}
			continue
		}

		var slab []byte
		spans := make([]keySpan, 0, len(rows))
		for i, row := range rows {
			key, ok, err := IndexKeyForRowInto(keyBuf[:0], tbl, cat, idx, row)
			if err != nil {
				return err
			}
			keyBuf = key
			if (!ok && len(idx.Columns) == 1) || key == nil {
				continue
			}
			off := len(slab)
			slab = append(slab, key...)
			spans = append(spans, keySpan{off: off, ln: len(key), rid: rowIDs[i]})
		}
		if len(spans) == 0 {
			continue
		}
		entries := make([]index.BulkEntry, len(spans))
		for j, sp := range spans {
			entries[j] = index.BulkEntry{
				Key:   slab[sp.off : sp.off+sp.ln : sp.off+sp.ln],
				RowID: sp.rid,
			}
		}
		sortBulkEntries(entries)
		if err := tree.InsertSorted(entries); err != nil {
			return err
		}
	}
	return nil
}

func encodeInsertPayloads(meta []ColumnMeta, rows [][]any) ([][]byte, error) {
	if len(rows) <= 1 {
		payloads := make([][]byte, 0, len(rows))
		for _, r := range rows {
			payload, err := serializeRowForStorage(meta, r)
			if err != nil {
				return nil, err
			}
			payloads = append(payloads, payload)
		}
		return payloads, nil
	}

	canFast := len(meta) > 0
	var stackTypes [16]encoding.TypeID
	var colTypes []encoding.TypeID
	if canFast {
		if len(meta) <= len(stackTypes) {
			colTypes = stackTypes[:len(meta)]
		} else {
			colTypes = make([]encoding.TypeID, len(meta))
		}
		for i, cm := range meta {
			if cm.TypeID == 0 || len(cm.CompositeFields) > 0 {
				canFast = false
				break
			}
			colTypes[i] = cm.TypeID
		}
	}
	rowSchema := encoding.RowSchema{Columns: colTypes}

	type payloadSpan struct {
		off, length int
		fallback    []byte
	}
	spans := make([]payloadSpan, len(rows))
	var slab []byte
	var buf [page.PageSize]byte
	for i, r := range rows {
		if canFast && len(r) == len(colTypes) && !rowNeedsConvert(meta, r) {
			n, err := encoding.EncodeRow(buf[:], rowSchema, r, nil)
			if err == nil {
				if slab == nil {
					estPerRow := max(64, n+16)
					slab = make([]byte, 0, len(rows)*estPerRow)
				}
				off := len(slab)
				slab = append(slab, buf[:n]...)
				spans[i] = payloadSpan{off: off, length: n}
				continue
			}
			if !errors.Is(err, encoding.ErrRowTooLarge) && !errors.Is(err, encoding.ErrBufferTooSmall) {
				return nil, err
			}
		}
		fb, err := serializeRowForStorage(meta, r)
		if err != nil {
			return nil, err
		}
		spans[i].fallback = fb
	}

	payloads := make([][]byte, len(rows))
	for i, sp := range spans {
		if sp.fallback != nil {
			payloads[i] = sp.fallback
		} else {
			payloads[i] = slab[sp.off : sp.off+sp.length]
		}
	}
	return payloads, nil
}

func rowNeedsConvert(meta []ColumnMeta, vals []any) bool {
	for i, cm := range meta {
		val := vals[i]
		if val == nil {
			continue
		}
		switch cm.TypeID {
		case encoding.TypeTimestampTZ, encoding.TypeDate, encoding.TypeTime:
			if _, isStr := val.(string); isStr {
				return true
			}
		case encoding.TypeJSONB:
			switch val.(type) {
			case string, map[string]any, []any:
				return true
			}
		default:
			if (cm.TypeID >= encoding.FirstUserTypeID || cm.TypeID == encoding.TypeEnum) &&
				len(cm.EnumValues) > 0 {
				if _, isStr := val.(string); isStr {
					return true
				}
			}
		}
	}
	return false
}

// maxAutoIncrement returns the highest value of the identity column at colIdx
// across the committed rows, seeding the cache with one scan on first use. The
// fast path reads the cache under the read lock; seeding takes the write lock,
// which scanLocked requires and which makes the cache write exclusive.
//
//nolint:unparam // colIdx is the identity column index; the linter cannot see the cross-package caller.
func (t *Table) maxAutoIncrement(colIdx int) (int64, error) {
	t.ReadLock()
	if v, ok := t.autoIncMax[colIdx]; ok {
		t.ReadUnlock()
		return v, nil
	}
	t.ReadUnlock()

	t.WriteLock()
	defer t.WriteUnlock()
	if v, ok := t.autoIncMax[colIdx]; ok {
		return v, nil
	}
	var max int64
	iter, err := t.scanLocked()
	if err != nil {
		return 0, err
	}
	defer func() { _ = iter.Close() }()
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
		if colIdx < len(row.Values) {
			if n, ok := row.Values[colIdx].(int64); ok && n > max {
				max = n
			}
		}
	}
	if t.autoIncMax == nil {
		t.autoIncMax = make(map[int]int64)
	}
	t.autoIncMax[colIdx] = max
	return max, nil
}

// noteAutoIncrementLocked advances the identity cache from inserted rows. The
// caller holds the table write lock.
func (t *Table) noteAutoIncrementLocked(rows [][]any) {
	for _, row := range rows {
		t.noteAutoIncrementRowLocked(row)
	}
}

// noteAutoIncrementRowLocked advances the identity cache from one row's values.
// The cache only ever grows: identity values are never reused, so a delete or a
// lower explicit value does not lower it. The caller holds the table write lock.
func (t *Table) noteAutoIncrementRowLocked(row []any) {
	for i, meta := range t.columnMeta {
		if !meta.IsAutoIncrement || i >= len(row) {
			continue
		}
		n, ok := row[i].(int64)
		if !ok {
			continue
		}
		if cur, ok := t.autoIncMax[i]; !ok || n > cur {
			if t.autoIncMax == nil {
				t.autoIncMax = make(map[int]int64)
			}
			t.autoIncMax[i] = n
		}
	}
}
