package stmt

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// validateChildForeignKeys verifies that every non-NULL foreign-key column value
// in rows references an existing parent row in the target table (or in batchRows
// for self-referencing tables).
func (e *DMLExecutor) validateChildForeignKeys(
	tableName string,
	rows [][]any,
	batchRows [][]any,
) error {
	if e.Catalog == nil || len(rows) == 0 || !e.Catalog.TableHasForeignKeys(tableName) {
		return nil
	}
	tbl, ok := e.Catalog.GetTableByName(tableName)
	if !ok {
		return nil
	}
	cols, _ := e.Catalog.GetColumnsByTableID(tbl.TableID)
	type fkCol struct {
		colIdx    int
		colName   string
		refTable  string
		refColumn string
	}
	var fks []fkCol
	for i := range cols {
		if cols[i].ForeignKey == nil {
			continue
		}
		fks = append(fks, fkCol{
			colIdx:    i,
			colName:   e.Catalog.ColumnName(&cols[i]),
			refTable:  cols[i].ForeignKey.RefTable,
			refColumn: cols[i].ForeignKey.RefColumn,
		})
	}
	if len(fks) == 0 {
		return nil
	}

	for _, fk := range fks {
		// Collect distinct non-NULL values to check for this FK column.
		var needed []any
		for _, r := range rows {
			if fk.colIdx >= len(r) || r[fk.colIdx] == nil {
				continue
			}
			if !containsValue(needed, r[fk.colIdx]) {
				needed = append(needed, r[fk.colIdx])
			}
		}
		if len(needed) == 0 {
			continue
		}

		refView, err := e.Provider.GetTable(fk.refTable)
		if err != nil {
			return fmt.Errorf(
				"%w: foreign key %s.%s references missing table %q",
				exec.ErrConstraintViolation, tableName, fk.colName, fk.refTable,
			)
		}
		refIdx, err := columnIndex(refView, fk.refColumn)
		if err != nil {
			return fmt.Errorf(
				"%w: foreign key %s.%s references missing column %s.%s",
				exec.ErrConstraintViolation, tableName, fk.colName, fk.refTable, fk.refColumn,
			)
		}

		// Scan parent table once to collect present keys.
		found := make([]bool, len(needed))
		remaining := len(needed)
		if strings.EqualFold(fk.refTable, tableName) {
			for _, br := range batchRows {
				if refIdx >= len(br) || br[refIdx] == nil {
					continue
				}
				for k, v := range needed {
					if !found[k] && exec.CompareValues(v, br[refIdx]) == 0 {
						found[k] = true
						remaining--
					}
				}
			}
		}
		if remaining > 0 {
			handled, err := parentKeysExistIndexed(
				refView, fk.refColumn, refIdx, needed, found, &remaining,
			)
			if err != nil {
				return err
			}
			if !handled && remaining > 0 {
				iter, serr := refView.Scan()
				if serr != nil {
					return serr
				}
				for remaining > 0 {
					row, rerr := iter.Next()
					if errors.Is(rerr, io.EOF) {
						break
					}
					if rerr != nil {
						_ = iter.Close()
						return rerr
					}
					if refIdx >= len(row.Values) || row.Values[refIdx] == nil {
						continue
					}
					for k, v := range needed {
						if !found[k] && exec.CompareValues(v, row.Values[refIdx]) == 0 {
							found[k] = true
							remaining--
						}
					}
				}
				_ = iter.Close()
			}
		}
		if remaining > 0 {
			return fmt.Errorf(
				"%w: foreign key violation on %s.%s referencing %s.%s",
				exec.ErrConstraintViolation, tableName, fk.colName, fk.refTable, fk.refColumn,
			)
		}
	}
	return nil
}

// validateParentForeignKeysOnUpdate rejects updates to referenced parent columns
// when child rows still reference the old value.
func (e *DMLExecutor) validateParentForeignKeysOnUpdate(
	view table.View,
	tableName string,
	oldRows [][]any,
	newRows [][]any,
) error {
	refs := e.foreignKeysReferencing(tableName)
	if len(refs) == 0 || len(oldRows) == 0 {
		return nil
	}
	for _, fk := range refs {
		refIdx, err := columnIndex(view, fk.RefColumn)
		if err != nil {
			return err
		}
		var changedOld []any
		for i := range oldRows {
			oldV := oldRows[i][refIdx]
			newV := newRows[i][refIdx]
			if oldV == nil {
				continue
			}
			if newV == nil || exec.CompareValues(oldV, newV) != 0 {
				changedOld = append(changedOld, oldV)
			}
		}
		if len(changedOld) == 0 {
			continue
		}
		n, err := e.countChildren(fk.ChildTable, fk.ChildColumn, changedOld)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf(
				"%w: %d row(s) in %q reference updated key in %q",
				exec.ErrConstraintViolation, n, fk.ChildTable, tableName,
			)
		}
	}
	return nil
}

// findLeadingIndex returns the best live non-text index on view whose leading
// column matches colName (case-folded), preferring single-column indexes over
// composite indexes when both exist.
func findLeadingIndex(view table.View, colName string) (table.IndexMeta, *index.Tree, bool) {
	var (
		bestMeta table.IndexMeta
		bestTree *index.Tree
	)
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) == 0 || !strings.EqualFold(idx.Columns[0], colName) {
			continue
		}
		tree := view.IndexTree(idx.Name)
		if tree == nil {
			continue
		}
		if len(idx.Columns) == 1 {
			return idx, tree, true
		}
		if bestTree == nil {
			bestMeta = idx
			bestTree = tree
		}
	}
	return bestMeta, bestTree, bestTree != nil
}

type indexProbeScratch struct {
	treeBuf []page.RowID
	loBuf   []byte
	hiBuf   []byte
}

// encodeFKLookupKey encodes a foreign-key probe value using meta, reporting
// false when the value is NULL or has an unencodable type so callers fall back
// to a sequential scan.
func encodeFKLookupKey(meta index.KeyMeta, v any) ([]byte, bool) {
	k, ok, err := index.EncodeIndexKey(meta, v)
	if err != nil || !ok {
		return nil, false
	}
	return k, true
}

// probeLeadingIndexCandidates returns physical and staged candidate RowIDs
// matching the leading column's pre-encoded index key.
func probeLeadingIndexCandidates(
	view table.View,
	idx table.IndexMeta,
	tree *index.Tree,
	key []byte,
	scratch *indexProbeScratch,
) ([]page.RowID, error) {
	var (
		low, high         []byte
		lowIncl, highIncl bool
		ids               []page.RowID
		err               error
	)
	if len(idx.Columns) == 1 {
		low, high = key, key
		lowIncl, highIncl = true, true
	} else {
		low, high = index.CompositePrefixBoundsInto(scratch.loBuf[:0], scratch.hiBuf[:0], key)
		scratch.loBuf = low
		scratch.hiBuf = high
		lowIncl, highIncl = true, false
	}
	ids, err = tree.LookupRangeInto(scratch.treeBuf[:0], low, high, lowIncl, highIncl)
	if err != nil {
		return nil, err
	}
	scratch.treeBuf = ids
	if ov, ok := view.(table.IndexOverlay); ok {
		staged, serr := ov.StagedIndexCandidates(idx.Name, low, high, lowIncl, highIncl)
		if serr != nil {
			return nil, serr
		}
		if len(staged) > 0 {
			ids = append(ids, staged...)
			scratch.treeBuf = ids
		}
	}
	return ids, nil
}

// lookupMatchingRowsIndexed resolves matching child/referencing rows via a
// leading index on columnName, returning handled=false when no usable index
// covers the lookup so the caller can fall back to a full scan.
func lookupMatchingRowsIndexed(
	view table.View,
	columnName string,
	colIdx int,
	values []any,
) ([]page.RowID, [][]any, bool, error) {
	idx, tree, ok := findLeadingIndex(view, columnName)
	if !ok {
		return nil, nil, false, nil
	}
	metas := view.ColumnMeta()
	if colIdx < 0 || colIdx >= len(metas) {
		return nil, nil, false, nil
	}
	keyMeta := metas[colIdx].KeyMeta()
	var keys [][]byte
	for _, v := range values {
		if v == nil {
			continue
		}
		k, encOK := encodeFKLookupKey(keyMeta, v)
		if !encOK {
			return nil, nil, false, nil
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, nil, true, nil
	}

	var (
		scratch indexProbeScratch
		seen    = make(map[page.RowID]struct{})
		rowIDs  []page.RowID
		rows    [][]any
	)
	for _, k := range keys {
		cands, err := probeLeadingIndexCandidates(view, idx, tree, k, &scratch)
		if err != nil {
			return nil, nil, true, err
		}
		for _, rid := range cands {
			if _, dup := seen[rid]; dup {
				continue
			}
			seen[rid] = struct{}{}
			row, rerr := view.RowAt(rid)
			if rerr != nil {
				if errors.Is(rerr, page.ErrSlotDeleted) {
					continue
				}
				return nil, nil, true, rerr
			}
			if colIdx < len(row) && containsValue(values, row[colIdx]) {
				rowIDs = append(rowIDs, rid)
				rows = append(rows, row)
			}
		}
	}
	return rowIDs, rows, true, nil
}

// parentKeysExistIndexed checks whether all remaining parent keys in needed
// exist via a leading index on refView, avoiding full scans of the parent table.
func parentKeysExistIndexed(
	refView table.View,
	refColumn string,
	refIdx int,
	needed []any,
	found []bool,
	remaining *int,
) (bool, error) {
	idx, tree, ok := findLeadingIndex(refView, refColumn)
	if !ok {
		return false, nil
	}
	metas := refView.ColumnMeta()
	if refIdx < 0 || refIdx >= len(metas) {
		return false, nil
	}
	keyMeta := metas[refIdx].KeyMeta()
	keys := make([][]byte, len(needed))
	for k, v := range needed {
		if found[k] {
			continue
		}
		encoded, encOK := encodeFKLookupKey(keyMeta, v)
		if !encOK {
			return false, nil
		}
		keys[k] = encoded
	}

	project := make([]bool, len(refView.Schema()))
	project[refIdx] = true
	decodeBuf := make([]any, len(project))
	var scratch indexProbeScratch

	for k, v := range needed {
		if found[k] {
			continue
		}
		cands, err := probeLeadingIndexCandidates(refView, idx, tree, keys[k], &scratch)
		if err != nil {
			return true, err
		}
		for _, rid := range cands {
			row, rerr := refView.RowAtProjectedInto(decodeBuf, rid, project)
			if rerr != nil {
				if errors.Is(rerr, page.ErrSlotDeleted) {
					continue
				}
				return true, rerr
			}
			decodeBuf = row
			if refIdx < len(row) && row[refIdx] != nil && exec.CompareValues(v, row[refIdx]) == 0 {
				found[k] = true
				*remaining--
				break
			}
		}
	}
	return true, nil
}
