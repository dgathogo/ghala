package table

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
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
	// Preallocate exact physical capacity: composites expand to one leaf per
	// declared field, scalars contribute one leaf each. SerializeRow runs per
	// row on insert/update/delete, so per-row growth reallocations add up.
	leafCap := len(vals)
	parentCap := 0
	if len(tbl.ColumnMeta) == len(vals) {
		leafCap = 0
		for _, cm := range tbl.ColumnMeta {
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

	if len(tbl.ColumnMeta) == len(vals) {
		for i, val := range vals {
			if i >= len(tbl.ColumnMeta) {
				break
			}
			cm := tbl.ColumnMeta[i]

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

			// Convert string to EnumValue if column is an enum
			encoded := val
			if (typeID >= encoding.FirstUserTypeID || typeID == encoding.TypeEnum) && len(cm.EnumValues) > 0 {
				if str, ok := val.(string); ok {
					foundIdx := -1
					for idx, v := range cm.EnumValues {
						if strings.EqualFold(v, str) {
							foundIdx = idx
							break
						}
					}
					if foundIdx >= 0 {
						encoded = encoding.EnumValue{
							TypeID: typeID,
							Index:  uint16(foundIdx),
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
	var buf [page.PageSize]byte
	n, err := encoding.EncodeRow(buf[:], schema, encodedValues, parentNulls)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, nil
}

// CellUpdate is a single column assignment applied to a row by position.
type CellUpdate struct {
	RowIdx int
	ColIdx int
	NewVal any
}

// indexKeyForValues encodes the index key an index sees for the given row.
// ok is false for NULL values, which indexes exclude by contract.
func indexKeyForValues(tbl *Table, cat *catalog.Catalog, idx IndexMeta, row []any) ([]byte, bool, error) {
	val, meta, err := ResolveIndexedValue(tbl, row, idx.Column, cat)
	if err != nil {
		return nil, false, err
	}
	return index.EncodeIndexKey(meta.KeyMeta(), val)
}

// rebuildIndexTree refills an existing index tree from the table's current
// rows. Delete compaction shifts row positions, so surgical maintenance by
// row index is incorrect after a delete; clearing and re-inserting is. The
// tree keeps its page chain and allocator, so a rebuild that outgrows the
// chain still splits cleanly.
func rebuildIndexTree(tbl *Table, cat *catalog.Catalog, idx IndexMeta, tree *index.Tree) error {
	if err := tree.Clear(); err != nil {
		return err
	}
	for i, row := range tbl.Rows {
		key, ok, err := indexKeyForValues(tbl, cat, idx, row)
		if err != nil || !ok {
			continue
		}
		if err := tree.Insert(key, page.RowID(uint64(i+1))); err != nil {
			return err
		}
	}
	return nil
}

// InsertRows appends already-evaluated rows to the table's heap chain and
// inserts their secondary index keys. It first rejects any row that would
// collide with an existing entry in a unique index. The caller must hold the
// table write lock. It returns the touched heap page positions so the caller
// can frame each with its own page ID for WAL replay.
func InsertRows(tbl *Table, rows [][]any, cat *catalog.Catalog) ([]uint16, error) {
	for _, r := range rows {
		for _, idx := range tbl.Indexes {
			if !idx.IsUnique {
				continue
			}
			tree := tbl.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, err := indexKeyForValues(tbl, cat, idx, r)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			ids, err := tree.LookupAll(key)
			if err != nil {
				return nil, err
			}
			if len(ids) > 0 {
				return nil, fmt.Errorf("%w: duplicate value for unique index %q", ErrConstraintViolation, idx.Name)
			}
		}
	}

	payloads := make([][]byte, 0, len(rows))
	for _, r := range rows {
		payload, err := SerializeRow(tbl, r)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, payload)
	}
	touched, err := tbl.AppendPayloads(payloads)
	if err != nil {
		return nil, err
	}

	// The appended rows land at indices len(Rows)..len(Rows)+n-1; capture the
	// base BEFORE the append (evaluate-before-append) so key maintenance
	// assigns each row its 1-based position.
	firstNew := len(tbl.Rows)
	tbl.Rows = append(tbl.Rows, rows...)
	for i, row := range rows {
		rowID := page.RowID(uint64(firstNew + i + 1))
		for _, idx := range tbl.Indexes {
			tree := tbl.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, err := indexKeyForValues(tbl, cat, idx, row)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if err := tree.Insert(key, rowID); err != nil {
				return nil, err
			}
		}
	}
	return touched, nil
}

// UpdateRows applies cell updates to the table's rows, rewrites the heap chain,
// and surgically maintains secondary index keys. Row positions are stable under
// update, so keys are updated in place rather than rebuilt. The caller must
// hold the table write lock.
func UpdateRows(tbl *Table, cells []CellUpdate, cat *catalog.Catalog) error {
	type keyChange struct {
		idxName string
		rowID   page.RowID
		oldKey  []byte
		oldOK   bool
		newKey  []byte
		newOK   bool
	}
	var keyChanges []keyChange
	for _, cu := range cells {
		if cu.RowIdx >= len(tbl.Rows) || cu.ColIdx >= len(tbl.Schema) {
			continue
		}
		for _, idx := range tbl.Indexes {
			if !strings.EqualFold(idx.Column, tbl.Schema[cu.ColIdx]) {
				continue
			}
			tree := tbl.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			oldKey, oldOK, err := indexKeyForValues(tbl, cat, idx, tbl.Rows[cu.RowIdx])
			if err != nil {
				return err
			}
			newRow := append([]any(nil), tbl.Rows[cu.RowIdx]...)
			newRow[cu.ColIdx] = cu.NewVal
			newKey, newOK, err := indexKeyForValues(tbl, cat, idx, newRow)
			if err != nil {
				return err
			}
			rowID := page.RowID(uint64(cu.RowIdx + 1))
			if newOK && idx.IsUnique {
				if existingIDs, lerr := tree.LookupAll(newKey); lerr == nil {
					for _, ex := range existingIDs {
						if ex != rowID {
							return fmt.Errorf(
								"%w: duplicate value for unique index %q",
								ErrConstraintViolation,
								idx.Name,
							)
						}
					}
				}
			}
			keyChanges = append(keyChanges, keyChange{
				idxName: idx.Name,
				rowID:   rowID,
				oldKey:  oldKey,
				oldOK:   oldOK,
				newKey:  newKey,
				newOK:   newOK,
			})
		}
	}

	for _, cu := range cells {
		if cu.RowIdx >= len(tbl.Rows) {
			continue
		}
		// A partial composite update preserves the leaves not named in the
		// assignment by merging them over the prior record.
		targetMeta := ColumnMeta{}
		if cu.ColIdx < len(tbl.ColumnMeta) {
			targetMeta = tbl.ColumnMeta[cu.ColIdx]
		}
		if len(targetMeta.CompositeFields) > 0 {
			oldComp, okOld := tbl.Rows[cu.RowIdx][cu.ColIdx].(*composite.Record)
			newComp, okNew := cu.NewVal.(*composite.Record)
			if okOld && oldComp != nil && okNew && newComp != nil && !newComp.Null {
				merged := &composite.Record{
					TypeID: targetMeta.TypeID,
					Fields: make(map[catalog.FieldID]any, len(targetMeta.CompositeFields)),
				}
				for _, f := range targetMeta.CompositeFields {
					merged.Fields[f.ID] = oldComp.Fields[f.ID]
				}
				for fid, v := range newComp.Fields {
					merged.Fields[fid] = v
				}
				tbl.Rows[cu.RowIdx][cu.ColIdx] = merged
				continue
			}
		}
		tbl.Rows[cu.RowIdx][cu.ColIdx] = cu.NewVal
	}

	payloads := make([][]byte, 0, len(tbl.Rows))
	for _, r := range tbl.Rows {
		payload, err := SerializeRow(tbl, r)
		if err != nil {
			return err
		}
		payloads = append(payloads, payload)
	}
	if err := tbl.ReplaceAll(payloads); err != nil {
		return err
	}

	for _, kc := range keyChanges {
		tree := tbl.IndexTrees[kc.idxName]
		if tree == nil {
			continue
		}
		if kc.oldOK {
			if err := tree.Delete(kc.oldKey); err != nil {
				return err
			}
		}
		if kc.newOK {
			if err := tree.Insert(kc.newKey, kc.rowID); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteRows removes the rows at the given indices, rewrites the heap chain,
// and rebuilds secondary index trees. Delete compaction shifts row positions,
// so index trees are rebuilt rather than surgically maintained. The caller
// must hold the table write lock.
func DeleteRows(tbl *Table, rowIdxs map[int]bool, cat *catalog.Catalog) error {
	var newRows [][]any
	for i, r := range tbl.Rows {
		if !rowIdxs[i] {
			newRows = append(newRows, r)
		}
	}
	tbl.Rows = newRows
	payloads := make([][]byte, 0, len(newRows))
	for _, r := range newRows {
		payload, err := SerializeRow(tbl, r)
		if err != nil {
			return err
		}
		payloads = append(payloads, payload)
	}
	if err := tbl.ReplaceAll(payloads); err != nil {
		return err
	}
	for _, idx := range tbl.Indexes {
		if tbl.IndexTrees == nil {
			break
		}
		if _, live := tbl.IndexTrees[idx.Name]; live {
			if err := rebuildIndexTree(tbl, cat, idx, tbl.IndexTrees[idx.Name]); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteAll removes every row from the table and resets its index trees to
// empty chains that keep their head page and allocator. The caller must hold
// the table write lock.
func DeleteAll(tbl *Table) error {
	tbl.Rows = nil
	if err := tbl.ReplaceAll(nil); err != nil {
		return err
	}
	for name := range tbl.IndexTrees {
		old := tbl.IndexTrees[name]
		tbl.IndexTrees[name] = index.NewTree(old.HeadID(), old.Allocator())
	}
	return nil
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
		return encoding.TypeBlob
	case encoding.UUID:
		return encoding.TypeUUID
	case encoding.TimestampTZ:
		return encoding.TypeTimestampTZ
	case encoding.Decimal:
		return encoding.TypeDecimal
	case encoding.EnumValue:
		return encoding.TypeEnum
	default:
		return encoding.TypeVarchar
	}
}
