package stmt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// DMLExecutor executes insert, update, and delete statements. The executor is
// durability-agnostic: it evaluates and converts rows, then hands them to the
// provider's views. A staged (workspace) provider stages the changes for
// commit-time apply; the caller owns applying them, framing the touched pages
// for WAL replay, and terminating the transaction in the log.
type DMLExecutor struct {
	Provider table.Provider

	// Catalog resolves declared enum values for composite leaf index keys;
	// may be nil (leaf enum keys then fail loudly rather than silently
	// mis-ordering).
	Catalog *catalog.Catalog
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider table.Provider) *DMLExecutor {
	return &DMLExecutor{Provider: provider}
}

// columnExists reports whether a column name matches a schema column exactly
// (case-insensitively).
func columnExists(schema []string, col string) bool {
	for _, c := range schema {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	return false
}

// Execute applies a DML statement (insert, update, delete) and returns the number of affected rows.
func (e *DMLExecutor) Execute(stmt prql.Statement, params ...any) (int64, error) {
	if stmt == nil {
		return 0, errors.New("cannot execute nil DML statement")
	}
	if e.Provider == nil {
		return 0, errors.New("cannot execute DML without table provider")
	}

	switch s := stmt.(type) {
	case *prql.InsertStmt:
		return e.executeInsert(s, params...)
	case *prql.UpdateStmt:
		return e.executeUpdate(s, params...)
	case *prql.DeleteStmt:
		return e.executeDelete(s, params...)
	default:
		return 0, fmt.Errorf("unsupported DML statement type %T", stmt)
	}
}

type insertTarget struct {
	colIdx    int
	parentIdx int
	fieldID   catalog.FieldID
	meta      table.ColumnMeta
}

func (e *DMLExecutor) executeInsert(stmt *prql.InsertStmt, params ...any) (int64, error) {
	view, err := e.Provider.GetTable(stmt.Table)
	if err != nil {
		return 0, err
	}

	targets := make([]insertTarget, len(stmt.Columns))
	for j, colName := range stmt.Columns {
		// Direct column match first (handles bare columns as well as flattened names).
		colIdx := -1
		for i, col := range view.Schema() {
			if strings.EqualFold(col, colName) {
				colIdx = i
				break
			}
		}
		if colIdx >= 0 {
			var meta table.ColumnMeta
			if colIdx < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[colIdx]
			}
			targets[j] = insertTarget{
				colIdx:    colIdx,
				parentIdx: -1,
				meta:      meta,
			}
			continue
		}

		if strings.Contains(colName, ".") {
			parts := strings.SplitN(colName, ".", 2)
			parentName := parts[0]
			leafName := parts[1]

			parentIdx := -1
			for i, col := range view.Schema() {
				if strings.EqualFold(col, parentName) {
					parentIdx = i
					break
				}
			}
			if parentIdx == -1 {
				return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, colName, stmt.Table)
			}

			var meta table.ColumnMeta
			if parentIdx < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[parentIdx]
			}
			var fid catalog.FieldID
			for _, f := range meta.CompositeFields {
				if strings.EqualFold(f.Name, leafName) {
					fid = f.ID
					break
				}
			}
			if fid == 0 {
				return 0, fmt.Errorf(
					"%w: field %q not found in composite %q",
					prql.ErrUnknownField,
					leafName,
					parentName,
				)
			}
			targets[j] = insertTarget{
				colIdx:    -1,
				parentIdx: parentIdx,
				fieldID:   fid,
				meta:      meta,
			}
			continue
		}

		return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, colName, stmt.Table)
	}

	evalCtx := &exec.EvalContext{Params: params}
	var newRows [][]any

	for _, row := range stmt.Rows {
		rowSlice := make([]any, len(view.Schema()))
		for j, expr := range row {
			if expr == nil {
				continue
			}
			val, err := exec.Eval(expr, evalCtx)
			if err != nil {
				return 0, err
			}
			target := targets[j]
			if target.parentIdx == -1 {
				rowSlice[target.colIdx] = val
			} else {
				cv, ok := rowSlice[target.parentIdx].(*composite.Record)
				if !ok || cv == nil {
					fnMap := make(map[string]catalog.FieldID, len(target.meta.CompositeFields))
					for _, f := range target.meta.CompositeFields {
						fnMap[strings.ToLower(f.Name)] = f.ID
					}
					cv = &composite.Record{
						TypeID:     target.meta.TypeID,
						Fields:     make(map[catalog.FieldID]any, len(target.meta.CompositeFields)),
						FieldNames: fnMap,
					}
					rowSlice[target.parentIdx] = cv
				}
				cv.Fields[target.fieldID] = val
			}
		}

		// Enforce schema constraints and type validation if column metadata is configured
		skip := false
		for i, colName := range view.Schema() {
			val := rowSlice[i]
			var meta table.ColumnMeta
			if i < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[i]
			} else {
				meta = table.ColumnMeta{Name: colName, IsNullable: true}
			}

			convertedVal, err := ValidateAndConvertValue(meta, val)
			if err != nil {
				return 0, err
			}
			rowSlice[i] = convertedVal
			val = convertedVal

			if !meta.IsPrimary {
				continue
			}

			// Check against existing rows
			dupExisting := false
			existing, serr := view.Scan()
			if serr != nil {
				return 0, serr
			}
			for {
				er, rerr := existing.Next()
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					_ = existing.Close()
					return 0, rerr
				}
				if i < len(er.Values) && exec.CompareValues(er.Values[i], val) == 0 {
					dupExisting = true
					break
				}
			}
			_ = existing.Close()

			// Check against prior rows in this batch
			dupBatch := false
			if !dupExisting {
				for _, priorRow := range newRows {
					if i < len(priorRow) && exec.CompareValues(priorRow[i], val) == 0 {
						dupBatch = true
						break
					}
				}
			}

			if !dupExisting && !dupBatch {
				continue
			}
			// `on conflict … do nothing` skips the colliding row instead of
			// failing the statement; RowsAffected counts only inserted rows.
			if stmt.OnConflictDoNothing {
				skip = true
				break
			}
			if dupExisting {
				return 0, fmt.Errorf(
					"%w: duplicate primary key value %v for column %q",
					exec.ErrConstraintViolation,
					val,
					colName,
				)
			}
			return 0, fmt.Errorf(
				"%w: duplicate primary key value %v in insert batch for column %q",
				exec.ErrConstraintViolation,
				val,
				colName,
			)
		}
		if skip {
			continue
		}

		newRows = append(newRows, rowSlice)
	}

	if _, _, _, err := view.InsertRows(newRows, e.Catalog); err != nil {
		return 0, err
	}
	return int64(len(newRows)), nil
}

func (e *DMLExecutor) executeUpdate(stmt *prql.UpdateStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	view, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	// Validate target column names
	for _, assign := range stmt.Assignments {
		if !columnExists(view.Schema(), assign.Name) {
			return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, assign.Name, p.Source)
		}
	}

	resolvedAssigns := stmt.Assignments

	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &exec.EvalContext{Params: params}

	var cellUpdates []table.CellUpdate
	var updated int64

	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}

		if tup.RowID.IsZero() {
			continue
		}

		evalCtx.Tuple = tup
		for _, assign := range resolvedAssigns {
			colIdx := -1
			for i, col := range view.Schema() {
				if strings.EqualFold(col, assign.Name) {
					colIdx = i
					break
				}
			}
			if colIdx >= 0 {
				newVal, err := exec.Eval(assign.Value, evalCtx)
				if err != nil {
					return 0, err
				}
				var meta table.ColumnMeta
				if colIdx < len(view.ColumnMeta()) {
					meta = view.ColumnMeta()[colIdx]
				} else {
					meta = table.ColumnMeta{Name: assign.Name, IsNullable: true}
				}
				convertedVal, err := ValidateAndConvertUpdateValue(meta, newVal)
				if err != nil {
					return 0, err
				}
				cellUpdates = append(
					cellUpdates,
					table.CellUpdate{RowID: tup.RowID, ColIdx: colIdx, NewVal: convertedVal},
				)
			}
		}
		updated++
	}

	if _, _, err := view.UpdateRows(cellUpdates, e.Catalog); err != nil {
		return 0, err
	}
	return updated, nil
}

func (e *DMLExecutor) executeDelete(stmt *prql.DeleteStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	view, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	// Unconditional delete
	if len(p.Transforms) == 0 {
		deleted := int64(view.RowCount())
		if _, _, err := view.DeleteAll(); err != nil {
			return 0, err
		}
		return deleted, nil
	}

	// Filtered delete
	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	var rowIDs []page.RowID
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}
		if !tup.RowID.IsZero() {
			rowIDs = append(rowIDs, tup.RowID)
		}
	}

	deleted := int64(len(rowIDs))
	if _, _, err := view.DeleteRows(rowIDs, e.Catalog); err != nil {
		return 0, err
	}
	return deleted, nil
}
