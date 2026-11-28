package stmt

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/exec"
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
	if e.Catalog == nil || len(rows) == 0 {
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
