package table

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrConstraintViolation indicates a primary key or unique index constraint
// collision detected at the storage boundary.
var ErrConstraintViolation = errors.New("zenithdb: constraint violation")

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
		return nil, nil, errors.New("zenithdb: RewriteRows requires a physical table")
	}
	if t.pool == nil {
		return nil, nil, ErrNoPool
	}
	if dropIdx < 0 || dropIdx >= len(t.columnMeta) {
		return nil, nil, fmt.Errorf("zenithdb: column index %d out of range", dropIdx)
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
			keys, kerr := TextIndexKeysForRow(tbl, idx, row.Values, row.RowID)
			if kerr != nil {
				return kerr
			}
			for _, k := range keys {
				if err := tree.Insert(k, row.RowID); err != nil {
					return err
				}
			}
			continue
		}
		key, _, kerr := IndexKeyForRow(tbl, cat, idx, row.Values)
		if kerr != nil || key == nil {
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
	var batchUnique map[string]map[string]struct{}
	for _, r := range rows {
		for _, idx := range tbl.indexes {
			if !idx.IsUnique || idx.IsText {
				continue
			}
			tree := tbl.indexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, err := IndexKeyForRow(tbl, cat, idx, r)
			if err != nil {
				return nil, nil, nil, err
			}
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
			ids, err := tree.LookupAll(key)
			if err != nil {
				return nil, nil, nil, err
			}
			if len(ids) > 0 {
				return nil, nil, nil, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
		}
	}

	payloads := make([][]byte, 0, len(rows))
	for _, r := range rows {
		payload, err := serializeRowForStorage(tbl.columnMeta, r)
		if err != nil {
			return nil, nil, nil, err
		}
		payloads = append(payloads, payload)
	}
	rowIDs, touched, err := tbl.AppendPayloads(payloads)
	undo := make([]RowUndo, len(rowIDs))
	for i, id := range rowIDs {
		undo[i] = RowUndo{RowID: id, Inserted: true}
	}
	if err != nil {
		return rowIDs, touched, undo, err
	}

	for i, row := range rows {
		for _, idx := range tbl.indexes {
			tree := tbl.indexTrees[idx.Name]
			if tree == nil {
				continue
			}
			if idx.IsText {
				keys, kerr := TextIndexKeysForRow(tbl, idx, row, rowIDs[i])
				if kerr != nil {
					return rowIDs, touched, undo, kerr
				}
				for _, k := range keys {
					if err := tree.Insert(k, rowIDs[i]); err != nil {
						return rowIDs, touched, undo, err
					}
				}
				continue
			}
			key, _, err := IndexKeyForRow(tbl, cat, idx, row)
			if err != nil {
				return rowIDs, touched, undo, err
			}
			if key == nil {
				continue
			}
			if err := tree.Insert(key, rowIDs[i]); err != nil {
				return rowIDs, touched, undo, err
			}
		}
	}
	tbl.noteAutoIncrementLocked(rows)
	return rowIDs, touched, undo, nil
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

// UpdateRows applies cell updates to the rows identified by their physical
// RowIDs, rewriting the affected slots in place and surgically maintaining
// secondary index keys. Row identity is stable under update, so keys are
// updated in place rather than rebuilt. The write lock is taken internally;
// callers never lock. It returns the IDs of the heap pages touched for WAL
// framing and the prior row images for transaction undo.
func (t *Table) UpdateRows(cells []CellUpdate, cat *catalog.Catalog) ([]page.ID, []RowUndo, error) {
	t.WriteLock()
	defer t.WriteUnlock()
	return updateRowsLocked(t, cells, cat)
}

// updateRowsLocked is UpdateRows without acquiring the table lock; the caller
// must hold the table write lock.
func updateRowsLocked(
	tbl *Table,
	cells []CellUpdate,
	cat *catalog.Catalog,
) ([]page.ID, []RowUndo, error) {
	// Group cells by row so each row is decoded, mutated, and re-encoded once.
	order := make([]page.RowID, 0, len(cells))
	grouped := make(map[page.RowID][]CellUpdate, len(cells))
	for _, cu := range cells {
		if cu.ColIdx >= len(tbl.schema) {
			continue
		}
		if _, ok := grouped[cu.RowID]; !ok {
			order = append(order, cu.RowID)
		}
		grouped[cu.RowID] = append(grouped[cu.RowID], cu)
	}

	type indexKeyInfo struct {
		oldKey []byte
		oldOK  bool
		newKey []byte
		newOK  bool
	}
	type textKeyPair struct {
		oldKeys [][]byte
		newKeys [][]byte
	}
	type preparedUpdate struct {
		rowID      page.RowID
		oldPayload []byte
		newPayload []byte
		keys       map[string]indexKeyInfo
		textKeys   map[string]textKeyPair
	}

	prepared := make([]*preparedUpdate, 0, len(order))
	prepByRow := make(map[page.RowID]*preparedUpdate, len(order))

	// newRowBuf is reused across rows: each row's mutated copy is consumed
	// (serialized and indexed) before the next row is decoded.
	var newRowBuf []any
	for _, rowID := range order {
		oldPayload, err := tbl.ReadSlot(rowID)
		if err != nil {
			return nil, nil, err
		}
		oldRow, err := tbl.rowAtLocked(rowID)
		if err != nil {
			return nil, nil, err
		}
		newRow := applyCellUpdatesInto(newRowBuf, tbl.columnMeta, oldRow, grouped[rowID])
		newRowBuf = newRow
		newPayload, err := serializeRowForStorage(tbl.columnMeta, newRow)
		if err != nil {
			return nil, nil, err
		}
		// A no-op update — the new row encodes identically to the old — changes
		// nothing: skip it so the page is not dirtied and the commit can skip
		// its WAL frame and barrier. This matches SQLite's no-op detection and
		// keeps an idempotent upsert from paying a write. The comparison is
		// conservative for overflow rows, whose slot payload is a header rather
		// than the row bytes, so those are never mistaken for a no-op.
		if bytes.Equal(oldPayload, newPayload) {
			continue
		}

		// An update that raises an identity column's value advances the cache, so
		// the next generated identity does not collide with it.
		tbl.noteAutoIncrementRowLocked(newRow)

		keys := make(map[string]indexKeyInfo, len(tbl.indexes))
		// textKeys is allocated lazily: most tables have no text index, so the
		// per-row map would otherwise be an empty allocation on every update.
		var textKeys map[string]textKeyPair
		for _, idx := range tbl.indexes {
			if !updateTouchesIndex(tbl, idx, grouped[rowID]) {
				continue
			}
			tree := tbl.indexTrees[idx.Name]
			if tree == nil {
				continue
			}
			if idx.IsText {
				oldKeys, kerr := TextIndexKeysForRow(tbl, idx, oldRow, rowID)
				if kerr != nil {
					return nil, nil, kerr
				}
				newKeys, kerr := TextIndexKeysForRow(tbl, idx, newRow, rowID)
				if kerr != nil {
					return nil, nil, kerr
				}
				if textKeys == nil {
					textKeys = make(map[string]textKeyPair)
				}
				textKeys[idx.Name] = textKeyPair{oldKeys: oldKeys, newKeys: newKeys}
				continue
			}
			oldKey, oldOK, err := IndexKeyForRow(tbl, cat, idx, oldRow)
			if err != nil {
				return nil, nil, err
			}
			newKey, newOK, err := IndexKeyForRow(tbl, cat, idx, newRow)
			if err != nil {
				return nil, nil, err
			}
			keys[idx.Name] = indexKeyInfo{
				oldKey: oldKey,
				oldOK:  oldOK,
				newKey: newKey,
				newOK:  newOK,
			}
		}

		pu := &preparedUpdate{
			rowID:      rowID,
			oldPayload: oldPayload,
			newPayload: newPayload,
			keys:       keys,
			textKeys:   textKeys,
		}
		prepared = append(prepared, pu)
		prepByRow[rowID] = pu
	}

	// Validate unique and primary-key constraints against the final batch state.
	for _, idx := range tbl.indexes {
		if !idx.KeyUnique(tbl.columnMeta) {
			continue
		}
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}

		// 1. Intra-batch duplicate check.
		batchNewKeys := make(map[string]page.RowID, len(prepared))
		for _, pu := range prepared {
			info, touched := pu.keys[idx.Name]
			if !touched || !info.newOK {
				continue
			}
			kStr := string(info.newKey)
			if otherID, exists := batchNewKeys[kStr]; exists && otherID != pu.rowID {
				return nil, nil, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
			batchNewKeys[kStr] = pu.rowID
		}

		// 2. Inter-batch check against existing index entries.
		for _, pu := range prepared {
			info, touched := pu.keys[idx.Name]
			if !touched || !info.newOK {
				continue
			}
			existingIDs, lerr := tree.LookupAll(info.newKey)
			if lerr != nil {
				continue
			}
			for _, ex := range existingIDs {
				if ex == pu.rowID {
					continue
				}
				exPU, inBatch := prepByRow[ex]
				if inBatch {
					exInfo, exTouched := exPU.keys[idx.Name]
					if exTouched && exInfo.newOK && bytes.Equal(exInfo.newKey, info.newKey) {
						return nil, nil, fmt.Errorf(
							"%w: duplicate value for unique index %q",
							ErrConstraintViolation,
							idx.Name,
						)
					}
					// If ex is in batch and moving to a different key, it vacates info.newKey.
					continue
				}
				// An un-updated row already holds this unique key.
				return nil, nil, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
		}
	}

	touched := make([]page.ID, 0, len(order))
	undo := make([]RowUndo, 0, len(order))
	seen := make(map[page.ID]bool, len(order))

	// All checks passed. Apply index tree updates:
	// First, delete vacated old keys across all modified rows.
	for _, idx := range tbl.indexes {
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		for _, pu := range prepared {
			info, touches := pu.keys[idx.Name]
			if !touches || info.oldKey == nil {
				continue
			}
			if info.newKey == nil || !bytes.Equal(info.oldKey, info.newKey) {
				if err := tree.DeleteEntry(info.oldKey, pu.rowID); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
		}
	}

	// Second, insert newly established keys across all modified rows.
	for _, idx := range tbl.indexes {
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		for _, pu := range prepared {
			info, touches := pu.keys[idx.Name]
			if !touches || info.newKey == nil {
				continue
			}
			if info.oldKey == nil || !bytes.Equal(info.oldKey, info.newKey) {
				if err := tree.Insert(info.newKey, pu.rowID); err != nil {
					// Restore all index trees from committed heap state so a
					// partial failure before heap writes leaves no corrupt tree.
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
		}
	}

	// Text indexes hold one entry per (trigram, row) pair, so a row's keys are
	// deleted and re-inserted wholesale; embedding the RowID in each key makes
	// the delete surgical (it never touches another row's entries).
	for _, idx := range tbl.indexes {
		if !idx.IsText {
			continue
		}
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		for _, pu := range prepared {
			pair, touches := pu.textKeys[idx.Name]
			if !touches {
				continue
			}
			for _, k := range pair.oldKeys {
				if err := tree.Delete(k); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
			for _, k := range pair.newKeys {
				if err := tree.Insert(k, pu.rowID); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
		}
	}

	// Third, update the heap slots and accumulate undo.
	for _, pu := range prepared {
		undo = append(undo, RowUndo{RowID: pu.rowID, Payload: pu.oldPayload})
		slotPayload, overflowPages, serr := tbl.storePayload(pu.newPayload)
		if serr != nil {
			return touched, undo, serr
		}
		if err := tbl.UpdateSlot(pu.rowID, slotPayload); err != nil {
			if errors.Is(err, page.ErrPageFull) && len(pu.newPayload) > overflowHeaderSize && tbl.heapAlloc != nil {
				ovHeader, ovPages, oerr := tbl.writeOverflow(pu.newPayload)
				if oerr != nil {
					return touched, undo, oerr
				}
				if uerr := tbl.UpdateSlot(pu.rowID, ovHeader); uerr != nil {
					return touched, undo, uerr
				}
				overflowPages = append(overflowPages, ovPages...)
			} else {
				return touched, undo, err
			}
		}
		for _, oid := range overflowPages {
			if !seen[oid] {
				seen[oid] = true
				touched = append(touched, oid)
			}
		}
		if !seen[pu.rowID.PageID()] {
			seen[pu.rowID.PageID()] = true
			touched = append(touched, pu.rowID.PageID())
		}
	}

	return touched, undo, nil
}

// applyCellUpdates returns a copy of row with the cell updates applied in
// order. A partial composite update preserves the leaves not named in the
// assignment by merging them over the prior record.
func applyCellUpdates(meta []ColumnMeta, row []any, cells []CellUpdate) []any {
	return applyCellUpdatesInto(nil, meta, row, cells)
}

// applyCellUpdatesInto is applyCellUpdates writing into dst when it has
// capacity, so a caller that updates many rows in a batch can reuse one buffer.
func applyCellUpdatesInto(dst []any, meta []ColumnMeta, row []any, cells []CellUpdate) []any {
	newRow := append(dst[:0], row...)
	for _, cu := range cells {
		if cu.ColIdx < 0 || cu.ColIdx >= len(newRow) {
			continue
		}
		var targetMeta ColumnMeta
		if cu.ColIdx < len(meta) {
			targetMeta = meta[cu.ColIdx]
		}
		if len(targetMeta.CompositeFields) > 0 {
			oldComp, okOld := newRow[cu.ColIdx].(*composite.Record)
			newComp, okNew := cu.NewVal.(*composite.Record)
			if okOld && oldComp != nil && okNew && newComp != nil && !newComp.Null {
				merged := &composite.Record{
					TypeID:     targetMeta.TypeID,
					Fields:     make(map[catalog.FieldID]any, len(targetMeta.CompositeFields)),
					FieldNames: oldComp.FieldNames,
				}
				for _, f := range targetMeta.CompositeFields {
					merged.Fields[f.ID] = oldComp.Fields[f.ID]
				}
				maps.Copy(merged.Fields, newComp.Fields)
				newRow[cu.ColIdx] = merged
				continue
			}
		}
		newRow[cu.ColIdx] = cu.NewVal
	}
	return newRow
}

// updateTouchesIndex reports whether any of the cell updates assigns a column
// that the index is built on, including dotted composite leaf paths such as
// "location.zip" when updating column "location".
func updateTouchesIndex(tbl *Table, idx IndexMeta, cells []CellUpdate) bool {
	for _, cu := range cells {
		if cu.ColIdx >= len(tbl.schema) {
			continue
		}
		col := tbl.schema[cu.ColIdx]
		for _, indexed := range idx.Columns {
			if strings.EqualFold(indexed, col) ||
				(len(indexed) > len(col) && indexed[len(col)] == '.' &&
					strings.EqualFold(indexed[:len(col)], col)) {
				return true
			}
		}
	}
	return false
}

// rebuildAllIndexesLocked rebuilds every live index tree from the heap.
func rebuildAllIndexesLocked(tbl *Table, cat *catalog.Catalog) error {
	if tbl.indexTrees == nil {
		return nil
	}
	for _, idx := range tbl.indexes {
		if tree := tbl.indexTrees[idx.Name]; tree != nil {
			if err := rebuildIndexTree(tbl, cat, idx, tree); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteRows removes the rows at the given physical RowIDs, marks their slots
// dead, and incrementally removes their entries from secondary index trees.
// The write lock is taken internally; callers never lock. It returns the IDs
// of the heap pages touched for WAL framing and the prior row images for
// transaction undo.
func (t *Table) DeleteRows(
	rowIDs []page.RowID,
	cat *catalog.Catalog,
) ([]page.ID, []RowUndo, error) {
	t.WriteLock()
	defer t.WriteUnlock()
	return deleteRowsLocked(t, rowIDs, cat)
}

// deleteRowsLocked is DeleteRows without acquiring the table lock; the caller
// must hold the table write lock.
func deleteRowsLocked(
	tbl *Table,
	rowIDs []page.RowID,
	cat *catalog.Catalog,
) ([]page.ID, []RowUndo, error) {
	hasLiveIndexes := false
	if tbl.indexTrees != nil {
		for _, idx := range tbl.indexes {
			if tbl.indexTrees[idx.Name] != nil {
				hasLiveIndexes = true
				break
			}
		}
	}

	touched := make([]page.ID, 0, len(rowIDs))
	undo := make([]RowUndo, 0, len(rowIDs))
	seen := make(map[page.ID]bool, len(rowIDs))
	for _, rowID := range rowIDs {
		payload, err := tbl.ReadSlot(rowID)
		if err != nil {
			return touched, undo, err
		}
		var oldRow []any
		if hasLiveIndexes {
			oldRow, err = tbl.rowAtLocked(rowID)
			if err != nil {
				return touched, undo, err
			}
		}
		undo = append(undo, RowUndo{RowID: rowID, Payload: payload})
		if err := tbl.DeleteSlot(rowID); err != nil {
			return touched, undo, err
		}
		if !seen[rowID.PageID()] {
			seen[rowID.PageID()] = true
			touched = append(touched, rowID.PageID())
		}
		if hasLiveIndexes {
			if err := deleteRowFromIndexesLocked(tbl, cat, rowID, oldRow); err != nil {
				return touched, undo, err
			}
		}
	}
	return touched, undo, nil
}

// deleteRowFromIndexesLocked removes a single deleted row's entries from every
// live index tree in O(K log N) rather than rebuilding every tree over the heap.
func deleteRowFromIndexesLocked(
	tbl *Table,
	cat *catalog.Catalog,
	rowID page.RowID,
	oldRow []any,
) error {
	for _, idx := range tbl.indexes {
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		if idx.IsText {
			oldKeys, err := TextIndexKeysForRow(tbl, idx, oldRow, rowID)
			if err != nil {
				return err
			}
			for _, k := range oldKeys {
				if err := tree.Delete(k); err != nil {
					return err
				}
			}
			continue
		}
		oldKey, _, err := IndexKeyForRow(tbl, cat, idx, oldRow)
		if err != nil {
			return err
		}
		if oldKey != nil {
			if err := tree.DeleteEntry(oldKey, rowID); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteAll removes every row from the table and resets its index trees to
// empty chains that keep their head page and allocator. The write lock is
// taken internally; callers never lock. It returns the IDs of the heap pages
// touched (the whole chain, for WAL framing) and the prior row images for
// transaction undo.
func (t *Table) DeleteAll() ([]page.ID, []RowUndo, error) {
	t.WriteLock()
	defer t.WriteUnlock()
	undo, err := deleteAllLocked(t)
	touched := append([]page.ID(nil), t.heapPageIDs...)
	if err != nil {
		return touched, undo, err
	}
	return touched, undo, nil
}

// deleteAllLocked is DeleteAll without acquiring the table lock; the caller
// must hold the table write lock. It returns the prior row images for
// transaction undo.
func deleteAllLocked(tbl *Table) ([]RowUndo, error) {
	iter, err := tbl.scanLocked()
	if err != nil {
		return nil, err
	}
	var undo []RowUndo
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = iter.Close()
			return undo, rerr
		}
		payload, perr := tbl.ReadSlot(row.RowID)
		if perr != nil {
			_ = iter.Close()
			return undo, perr
		}
		undo = append(undo, RowUndo{RowID: row.RowID, Payload: payload})
		if derr := tbl.DeleteSlot(row.RowID); derr != nil {
			_ = iter.Close()
			return undo, derr
		}
	}
	_ = iter.Close()

	for name := range tbl.indexTrees {
		old := tbl.indexTrees[name]
		if old == nil {
			continue
		}
		if err := old.Clear(); err != nil {
			return undo, err
		}
	}
	return undo, nil
}

// inferTypeID guesses the physical type of a value that has no declared column
// metadata, so rows from inline relations can still be serialized.
func inferTypeID(v any) encoding.TypeID {
	switch v.(type) {
	case int, int64, int32, uint, uint64, uint32:
		return encoding.TypeInt
	case float64, float32:
		return encoding.TypeDouble
	case bool:
		return encoding.TypeBoolean
	case string:
		return encoding.TypeVarchar
	case []byte:
		return encoding.TypeJSONB
	case encoding.UUID:
		return encoding.TypeUUID
	case encoding.TimestampTZ:
		return encoding.TypeTimestampTZ
	case encoding.Date:
		return encoding.TypeDate
	case encoding.TimeOfDay:
		return encoding.TypeTime
	case encoding.EnumValue:
		return encoding.TypeEnum
	default:
		return encoding.TypeVarchar
	}
}
