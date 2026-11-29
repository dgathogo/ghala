package stmt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func (e *DMLExecutor) executeDelete(ctx context.Context, stmt *prql.DeleteStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	view, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	refs := e.foreignKeysReferencing(p.Source)
	ret := newReturning(stmt.Returning, params)
	defer ret.publish(e)

	// Unconditional delete with nothing referencing the table: fast path. A
	// returning clause needs the row values, so it takes the collecting path.
	if len(p.Transforms) == 0 && len(refs) == 0 && ret == nil {
		deleted := int64(view.RowCount())
		if _, _, err := view.DeleteAll(); err != nil {
			return 0, err
		}
		return deleted, nil
	}

	// Collect the rows to delete; skip cloning row values unless FK cascades or
	// a returning clause need them.
	collectRows := len(refs) > 0 || ret != nil
	var rowIDs []page.RowID
	var rows [][]any
	if len(p.Transforms) == 0 {
		rowIDs, rows, err = e.allRows(view, collectRows)
	} else {
		rowIDs, rows, err = e.planRows(ctx, view, p, params, collectRows)
	}
	if err != nil {
		return 0, err
	}
	if len(rowIDs) == 0 {
		return 0, nil
	}

	if err := e.cascadeAndDelete(view, p.Source, rowIDs, rows); err != nil {
		return 0, err
	}
	for _, row := range rows {
		if err := ret.add(row); err != nil {
			return 0, err
		}
	}
	return int64(len(rowIDs)), nil
}

// allRows returns every row of a view with its RowID (and optionally its copied values).
func (e *DMLExecutor) allRows(view table.View, collectRows bool) ([]page.RowID, [][]any, error) {
	iter, err := view.Scan()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = iter.Close() }()
	var rowIDs []page.RowID
	var rows [][]any
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, nil, rerr
		}
		rowIDs = append(rowIDs, row.RowID)
		if collectRows {
			rows = append(rows, row.Clone().Values)
		}
	}
	return rowIDs, rows, nil
}

// planRows drains a delete pipeline, returning the matched rows with their
// RowIDs (and optionally their copied values).
func (e *DMLExecutor) planRows(
	ctx context.Context,
	view table.View,
	p *prql.Pipeline,
	params []any,
	collectRows bool,
) ([]page.RowID, [][]any, error) {
	var plan tupleSource
	fastSrc, fastOK, err := tryIndexedDMLSource(ctx, view, p, params, func(keyColIdx, width int) []bool {
		if collectRows {
			return nil
		}
		proj := make([]bool, width)
		proj[keyColIdx] = true
		return proj
	})
	if err != nil {
		return nil, nil, err
	}
	if fastOK {
		plan = fastSrc
	} else {
		var built exec.Operator
		var berr error
		if collectRows {
			built, berr = exec.BuildPlan(p, e.Provider, params)
		} else {
			built, berr = exec.BuildRowIDPlan(p, e.Provider, params)
		}
		if berr != nil {
			return nil, nil, berr
		}
		if ierr := built.Init(ctx); ierr != nil {
			return nil, nil, ierr
		}
		plan = built
	}
	defer func() { _ = plan.Close() }()

	var rowIDs []page.RowID
	var rows [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if tup.RowID.IsZero() {
			continue
		}
		rowIDs = append(rowIDs, tup.RowID)
		if collectRows {
			rows = append(rows, tup.Clone().Values)
		}
	}
	return rowIDs, rows, nil
}

// foreignKeysReferencing returns the foreign keys that reference tableName, or
// nil when no catalog is attached (the executor tolerates a nil catalog).
func (e *DMLExecutor) foreignKeysReferencing(tableName string) []catalog.ForeignKeyRef {
	if e.Catalog == nil {
		return nil
	}
	return e.Catalog.ForeignKeysReferencing(tableName)
}

// cascadeAndDelete enforces each referencing foreign key's ON DELETE action for
// the given rows, then deletes them. Restrict/no-action checks run before any
// mutation; cascade and set-null run after the rows are deleted. Deleting first
// means a self-referencing or cyclic graph terminates: a row already deleted is
// no longer visible to a later scan.
func (e *DMLExecutor) cascadeAndDelete(
	view table.View,
	tableName string,
	rowIDs []page.RowID,
	rows [][]any,
) error {
	refs := e.foreignKeysReferencing(tableName)
	refVals := make([][]any, len(refs))
	for i, fk := range refs {
		refIdx, err := columnIndex(view, fk.RefColumn)
		if err != nil {
			return err
		}
		vals := make([]any, len(rows))
		for j, r := range rows {
			vals[j] = r[refIdx]
		}
		refVals[i] = vals
	}

	// Restrict / no-action: reject before mutating anything.
	for i, fk := range refs {
		if fk.OnDelete == catalog.DeleteCascade || fk.OnDelete == catalog.DeleteSetNull {
			continue
		}
		n, err := e.countChildren(fk.ChildTable, fk.ChildColumn, refVals[i])
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf(
				"%w: %d row(s) in %q reference the deleted rows",
				exec.ErrConstraintViolation,
				n,
				fk.ChildTable,
			)
		}
	}

	if _, _, err := view.DeleteRows(rowIDs, e.Catalog); err != nil {
		return err
	}

	// Cascade / set-null: apply after the parent rows are gone.
	for i, fk := range refs {
		switch fk.OnDelete {
		case catalog.DeleteCascade:
			if err := e.cascadeDelete(fk.ChildTable, fk.ChildColumn, refVals[i]); err != nil {
				return err
			}
		case catalog.DeleteSetNull:
			if err := e.setNullChildren(fk.ChildTable, fk.ChildColumn, refVals[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// cascadeDelete deletes the rows of tableName whose columnName is in values,
// cascading further.
func (e *DMLExecutor) cascadeDelete(tableName, columnName string, values []any) error {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return err
	}
	rowIDs, rows, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return err
	}
	if len(rowIDs) == 0 {
		return nil
	}
	return e.cascadeAndDelete(view, tableName, rowIDs, rows)
}

// matchingRows returns the rows of a view whose columnName value is in values.
func (e *DMLExecutor) matchingRows(
	view table.View,
	columnName string,
	values []any,
) ([]page.RowID, [][]any, error) {
	colIdx, err := columnIndex(view, columnName)
	if err != nil {
		return nil, nil, err
	}
	if rowIDs, rows, handled, ierr := lookupMatchingRowsIndexed(view, columnName, colIdx, values); handled {
		return rowIDs, rows, ierr
	}
	iter, err := view.Scan()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = iter.Close() }()
	var rowIDs []page.RowID
	var rows [][]any
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, nil, rerr
		}
		if containsValue(values, row.Values[colIdx]) {
			rowIDs = append(rowIDs, row.RowID)
			rows = append(rows, row.Clone().Values)
		}
	}
	return rowIDs, rows, nil
}

// countChildren counts the rows of tableName whose columnName value is in
// values.
func (e *DMLExecutor) countChildren(tableName, columnName string, values []any) (int, error) {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return 0, err
	}
	rowIDs, _, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return 0, err
	}
	return len(rowIDs), nil
}

// setNullChildren nulls the columnName of the rows of tableName whose value is
// in values, validating NOT NULL and CHECK constraints before updating.
func (e *DMLExecutor) setNullChildren(tableName, columnName string, values []any) error {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return err
	}
	colIdx, err := columnIndex(view, columnName)
	if err != nil {
		return err
	}
	rowIDs, rows, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return err
	}
	if len(rowIDs) == 0 {
		return nil
	}
	metas := view.ColumnMeta()
	if colIdx < len(metas) && !metas[colIdx].IsNullable {
		return fmt.Errorf(
			"%w: column %q in %q is NOT NULL; ON DELETE SET NULL failed",
			exec.ErrConstraintViolation, columnName, tableName,
		)
	}
	checks, err := compileChecks(view, e.Catalog)
	if err != nil {
		return err
	}
	if len(checks) > 0 {
		for _, r := range rows {
			resulting := append([]any(nil), r...)
			resulting[colIdx] = nil
			if err := evalChecks(checks, resulting, nil); err != nil {
				return err
			}
		}
	}
	updates := make([]table.CellUpdate, len(rowIDs))
	for i, id := range rowIDs {
		updates[i] = table.CellUpdate{RowID: id, ColIdx: colIdx, NewVal: nil}
	}
	_, _, err = view.UpdateRows(updates, e.Catalog)
	return err
}

// columnIndex returns the index of a column by name.
func columnIndex(view table.View, name string) (int, error) {
	for i, col := range view.Schema() {
		if strings.EqualFold(col, name) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: column %q", exec.ErrColumnNotFound, name)
}

// containsValue reports whether non-NULL v equals any non-NULL entry in values.
// SQL NULL never equals NULL in foreign-key matching.
func containsValue(values []any, v any) bool {
	if v == nil {
		return false
	}
	for _, val := range values {
		if val == nil {
			continue
		}
		if exec.CompareValues(val, v) == 0 {
			return true
		}
	}
	return false
}
