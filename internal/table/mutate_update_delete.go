package table

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
)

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

type rowCellGroup struct {
	rowID page.RowID
	cells []CellUpdate
}

// groupCellsByRow groups cells by RowID in first-seen order using one
// contiguous arena so batch updates avoid per-row slice allocations. When
// schemaLen >= 0, updates to columns with ColIdx >= schemaLen are ignored.
func groupCellsByRow(cells []CellUpdate, schemaLen int) []rowCellGroup {
	rowIdx := make(map[page.RowID]int, len(cells))
	groups := make([]rowCellGroup, 0, len(cells))
	counts := make([]int, 0, len(cells))
	valid := 0
	for _, cu := range cells {
		if schemaLen >= 0 && cu.ColIdx >= schemaLen {
			continue
		}
		valid++
		if idx, ok := rowIdx[cu.RowID]; ok {
			counts[idx]++
			continue
		}
		rowIdx[cu.RowID] = len(groups)
		groups = append(groups, rowCellGroup{rowID: cu.RowID})
		counts = append(counts, 1)
	}
	if valid == 0 {
		return nil
	}
	arena := make([]CellUpdate, valid)
	offsets := counts
	pos := 0
	for i, c := range counts {
		offsets[i] = pos
		pos += c
	}
	for _, cu := range cells {
		if schemaLen >= 0 && cu.ColIdx >= schemaLen {
			continue
		}
		idx := rowIdx[cu.RowID]
		arena[offsets[idx]] = cu
		offsets[idx]++
	}
	start := 0
	for i := range groups {
		end := offsets[i]
		// Three-index slice keeps future append(group.cells, ...) from overwriting
		// the next row's cells inside the shared arena.
		groups[i].cells = arena[start:end:end]
		start = end
	}
	return groups
}

// updateRowsLocked is UpdateRows without acquiring the table lock; the caller
// must hold the table write lock.
func updateRowsLocked(
	tbl *Table,
	cells []CellUpdate,
	cat *catalog.Catalog,
) ([]page.ID, []RowUndo, error) {
	// Group cells by row so each row is decoded, mutated, and re-encoded once.
	groups := groupCellsByRow(cells, len(tbl.schema))

	anyIndexTouched := false
	anyUniqueTouched := false
	anyTextTouched := false
	for _, idx := range tbl.indexes {
		if tbl.indexTrees[idx.Name] == nil {
			continue
		}
		if cellsTouchIndex(tbl.schema, idx, cells) {
			anyIndexTouched = true
			if idx.IsText {
				anyTextTouched = true
			} else if idx.KeyUnique(tbl.columnMeta) {
				anyUniqueTouched = true
			}
		}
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

	prepared := make([]preparedUpdate, 0, len(groups))
	var prepByRow map[page.RowID]int
	if anyUniqueTouched {
		prepByRow = make(map[page.RowID]int, len(groups))
	}

	// oldRowBuf, newRowBuf, and overflowBuf are reused across rows: each row's
	// decoded and mutated slices are serialized and indexed before moving on.
	var oldRowBuf []any
	var newRowBuf []any
	var overflowBuf []byte
	for _, group := range groups {
		rowID := group.rowID
		oldPayload, oldRow, nextOver, err := tbl.readSlotAndRowLockedInto(rowID, oldRowBuf, overflowBuf)
		overflowBuf = nextOver
		if err != nil {
			return nil, nil, err
		}
		oldRowBuf = oldRow
		newRow := applyCellUpdatesInto(newRowBuf, tbl.columnMeta, oldRow, group.cells)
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

		var keys map[string]indexKeyInfo
		var textKeys map[string]textKeyPair
		if anyIndexTouched {
			for _, idx := range tbl.indexes {
				if !updateTouchesIndex(tbl, idx, group.cells) {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				if idx.IsText {
					delKeys, insKeys, kerr := TextIndexDiffForRow(tbl, idx, oldRow, newRow, rowID)
					if kerr != nil {
						return nil, nil, kerr
					}
					if len(delKeys) == 0 && len(insKeys) == 0 {
						continue
					}
					if textKeys == nil {
						textKeys = make(map[string]textKeyPair)
					}
					textKeys[idx.Name] = textKeyPair{oldKeys: delKeys, newKeys: insKeys}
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
				if keys == nil {
					keys = make(map[string]indexKeyInfo)
				}
				keys[idx.Name] = indexKeyInfo{
					oldKey: oldKey,
					oldOK:  oldOK,
					newKey: newKey,
					newOK:  newOK,
				}
			}
		}

		if prepByRow != nil {
			prepByRow[rowID] = len(prepared)
		}
		prepared = append(prepared, preparedUpdate{
			rowID:      rowID,
			oldPayload: oldPayload,
			newPayload: newPayload,
			keys:       keys,
			textKeys:   textKeys,
		})
	}

	// Validate unique and primary-key constraints against the final batch state.
	if anyUniqueTouched {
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
			for i := range prepared {
				pu := &prepared[i]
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
			for i := range prepared {
				pu := &prepared[i]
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
					if exIdx, inBatch := prepByRow[ex]; inBatch {
						exInfo, exTouched := prepared[exIdx].keys[idx.Name]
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
	}

	touched := make([]page.ID, 0, len(groups))
	undo := make([]RowUndo, 0, len(groups))
	seen := make(map[page.ID]bool, len(groups))

	// All checks passed. Apply index tree updates:
	// First, delete vacated old keys across all modified rows.
	if anyIndexTouched {
		if len(prepared) >= batchSortThreshold {
			var delEntries, insEntries []index.BulkEntry
			for _, idx := range tbl.indexes {
				if idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				delEntries = delEntries[:0]
				for i := range prepared {
					pu := &prepared[i]
					info, touches := pu.keys[idx.Name]
					if !touches || info.oldKey == nil {
						continue
					}
					if info.newKey == nil || !bytes.Equal(info.oldKey, info.newKey) {
						delEntries = append(delEntries, index.BulkEntry{Key: info.oldKey, RowID: pu.rowID})
					}
				}
				sortBulkEntries(delEntries)
				if err := tree.DeleteEntrySorted(delEntries); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}

			for _, idx := range tbl.indexes {
				if idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				insEntries = insEntries[:0]
				for i := range prepared {
					pu := &prepared[i]
					info, touches := pu.keys[idx.Name]
					if !touches || info.newKey == nil {
						continue
					}
					if info.oldKey == nil || !bytes.Equal(info.oldKey, info.newKey) {
						insEntries = append(insEntries, index.BulkEntry{Key: info.newKey, RowID: pu.rowID})
					}
				}
				sortBulkEntries(insEntries)
				if err := tree.InsertSorted(insEntries); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
		} else {
			for _, idx := range tbl.indexes {
				if idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				for i := range prepared {
					pu := &prepared[i]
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
				if idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				for i := range prepared {
					pu := &prepared[i]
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
		}
	}

	// Text indexes hold one entry per (trigram, row) pair, so only the per-column
	// symmetric trigram diff is deleted and inserted; embedding the RowID in each
	// key makes deletes surgical (never touching another row's entries).
	if anyTextTouched {
		if len(prepared) >= batchSortThreshold {
			var delKeys [][]byte
			var insEntries []index.BulkEntry
			for _, idx := range tbl.indexes {
				if !idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				delKeys = delKeys[:0]
				insEntries = insEntries[:0]
				for i := range prepared {
					pu := &prepared[i]
					pair, touches := pu.textKeys[idx.Name]
					if !touches {
						continue
					}
					delKeys = append(delKeys, pair.oldKeys...)
					for _, k := range pair.newKeys {
						insEntries = append(insEntries, index.BulkEntry{Key: k, RowID: pu.rowID})
					}
				}
				if len(delKeys) > 1 {
					slices.SortFunc(delKeys, bytes.Compare)
				}
				if err := tree.DeleteSorted(delKeys); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
				sortBulkEntries(insEntries)
				if err := tree.InsertSorted(insEntries); err != nil {
					_ = rebuildAllIndexesLocked(tbl, cat)
					return touched, undo, err
				}
			}
		} else {
			for _, idx := range tbl.indexes {
				if !idx.IsText {
					continue
				}
				tree := tbl.indexTrees[idx.Name]
				if tree == nil {
					continue
				}
				for i := range prepared {
					pu := &prepared[i]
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
		}
	}

	// Third, update the heap slots and accumulate undo.
	for i := range prepared {
		pu := &prepared[i]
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
	return cellsTouchIndex(tbl.schema, idx, cells)
}

func cellsTouchIndex(schema []string, idx IndexMeta, cells []CellUpdate) bool {
	for _, cu := range cells {
		if cu.ColIdx < 0 || cu.ColIdx >= len(schema) {
			continue
		}
		col := schema[cu.ColIdx]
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

	batchIndexes := hasLiveIndexes && len(rowIDs) >= batchSortThreshold
	var textSlabs [][]byte
	var secDeletes [][]index.BulkEntry
	if batchIndexes {
		textSlabs = make([][]byte, len(tbl.indexes))
		secDeletes = make([][]index.BulkEntry, len(tbl.indexes))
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
			if batchIndexes {
				if err := collectRowDeletesLocked(tbl, cat, rowID, oldRow, textSlabs, secDeletes); err != nil {
					return touched, undo, err
				}
			} else if err := deleteRowFromIndexesLocked(tbl, cat, rowID, oldRow); err != nil {
				return touched, undo, err
			}
		}
	}
	if batchIndexes {
		if err := flushBatchIndexDeletesLocked(tbl, textSlabs, secDeletes); err != nil {
			return touched, undo, err
		}
	}
	return touched, undo, nil
}

func collectRowDeletesLocked(
	tbl *Table,
	cat *catalog.Catalog,
	rowID page.RowID,
	oldRow []any,
	textSlabs [][]byte,
	secDeletes [][]index.BulkEntry,
) error {
	for i, idx := range tbl.indexes {
		if tbl.indexTrees[idx.Name] == nil {
			continue
		}
		if idx.IsText {
			if err := VisitTextIndexKeysForRow(tbl, idx, oldRow, rowID, func(k []byte) error {
				textSlabs[i] = append(textSlabs[i], k...)
				return nil
			}); err != nil {
				return err
			}
			continue
		}
		oldKey, oldOK, err := IndexKeyForRow(tbl, cat, idx, oldRow)
		if err != nil {
			return err
		}
		if (oldOK || len(idx.Columns) > 1) && oldKey != nil {
			secDeletes[i] = append(secDeletes[i], index.BulkEntry{Key: oldKey, RowID: rowID})
		}
	}
	return nil
}

func flushBatchIndexDeletesLocked(
	tbl *Table,
	textSlabs [][]byte,
	secDeletes [][]index.BulkEntry,
) error {
	for i, idx := range tbl.indexes {
		tree := tbl.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		if idx.IsText {
			slab := textSlabs[i]
			if len(slab) == 0 {
				continue
			}
			n := len(slab) / textIndexKeySize
			delKeys := make([][]byte, n)
			for j := range n {
				off := j * textIndexKeySize
				delKeys[j] = slab[off : off+textIndexKeySize : off+textIndexKeySize]
			}
			if len(delKeys) > 1 {
				slices.SortFunc(delKeys, bytes.Compare)
			}
			if err := tree.DeleteSorted(delKeys); err != nil {
				return err
			}
			continue
		}
		if len(secDeletes[i]) == 0 {
			continue
		}
		sortBulkEntries(secDeletes[i])
		if err := tree.DeleteEntrySorted(secDeletes[i]); err != nil {
			return err
		}
	}
	return nil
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
			if err := VisitTextIndexKeysForRow(tbl, idx, oldRow, rowID, tree.Delete); err != nil {
				return err
			}
			continue
		}
		oldKey, oldOK, err := IndexKeyForRow(tbl, cat, idx, oldRow)
		if err != nil {
			return err
		}
		if (oldOK || len(idx.Columns) > 1) && oldKey != nil {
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

	for _, pid := range tbl.heapPageIDs {
		f, ferr := tbl.pool.FetchPage(pid)
		if ferr != nil {
			return undo, ferr
		}
		sp, werr := page.WrapSlottedPage(f.Data())
		if werr != nil {
			_ = tbl.pool.UnpinPage(pid, false)
			return undo, werr
		}
		if cerr := sp.Clear(); cerr != nil {
			_ = tbl.pool.UnpinPage(pid, false)
			return undo, cerr
		}
		tbl.recordPageFreeSpace(pid, sp.TotalFreeSpace(), true)
		if uerr := tbl.pool.UnpinPage(pid, true); uerr != nil {
			return undo, uerr
		}
	}
	tbl.insertPageIdx = 0
	tbl.rowCountValid.Store(false)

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
