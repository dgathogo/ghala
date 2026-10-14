package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// DMLExecutor executes insert, pipelined update, and pipelined delete against table storage.
// DMLExecutor executes insert, update, and delete statements.
type DMLExecutor struct {
	Provider  table.Provider
	WALWriter *wal.Writer
	TxID      uint32

	// Catalog resolves declared enum values for composite leaf index keys;
	// may be nil (leaf enum keys then fail loudly rather than silently
	// mis-ordering).
	Catalog *catalog.Catalog

	// DeferCommit, when set, keeps the executor from writing the WAL terminal
	// commit mark: the enclosing transaction's own Commit/Rollback terminates
	// the transaction's frames, so a rollback discards them at recovery.
	DeferCommit bool
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider table.Provider, w *wal.Writer, txID uint32) *DMLExecutor {
	return &DMLExecutor{
		Provider:  provider,
		WALWriter: w,
		TxID:      txID,
	}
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
	tbl, err := e.Provider.GetTable(stmt.Table)
	if err != nil {
		return 0, err
	}

	targets := make([]insertTarget, len(stmt.Columns))
	for j, colName := range stmt.Columns {
		// Direct column match first (handles bare columns as well as flattened names).
		colIdx := -1
		for i, col := range tbl.Schema {
			if strings.EqualFold(col, colName) {
				colIdx = i
				break
			}
		}
		if colIdx >= 0 {
			var meta table.ColumnMeta
			if colIdx < len(tbl.ColumnMeta) {
				meta = tbl.ColumnMeta[colIdx]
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
			for i, col := range tbl.Schema {
				if strings.EqualFold(col, parentName) {
					parentIdx = i
					break
				}
			}
			if parentIdx == -1 {
				return 0, fmt.Errorf("column %q not found in table %q", colName, stmt.Table)
			}

			var meta table.ColumnMeta
			if parentIdx < len(tbl.ColumnMeta) {
				meta = tbl.ColumnMeta[parentIdx]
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

		return 0, fmt.Errorf("column %q not found in table %q", colName, stmt.Table)
	}

	evalCtx := &EvalContext{Params: params}
	var newRows [][]any

	for _, row := range stmt.Rows {
		rowSlice := make([]any, len(tbl.Schema))
		for j, expr := range row {
			if expr == nil {
				continue
			}
			val, err := Eval(expr, evalCtx)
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
		for i, colName := range tbl.Schema {
			val := rowSlice[i]
			var meta table.ColumnMeta
			if i < len(tbl.ColumnMeta) {
				meta = tbl.ColumnMeta[i]
			} else {
				meta = table.ColumnMeta{Name: colName, IsNullable: true}
			}

			convertedVal, err := ValidateAndConvertValue(meta, val)
			if err != nil {
				return 0, err
			}
			rowSlice[i] = convertedVal
			val = convertedVal

			isPrimary := meta.IsPrimary
			if isPrimary {
				// Check against existing rows
				tbl.ReadLock()
				for _, existingRow := range tbl.Rows {
					if i < len(existingRow) && compareValues(existingRow[i], val) == 0 {
						tbl.ReadUnlock()
						return 0, fmt.Errorf(
							"%w: duplicate primary key value %v for column %q",
							ErrConstraintViolation,
							val,
							colName,
						)
					}
				}
				tbl.ReadUnlock()

				// Check against prior rows in this batch
				for _, priorRow := range newRows {
					if i < len(priorRow) && compareValues(priorRow[i], val) == 0 {
						return 0, fmt.Errorf(
							"%w: duplicate primary key value %v in insert batch for column %q",
							ErrConstraintViolation,
							val,
							colName,
						)
					}
				}
			}
		}

		newRows = append(newRows, rowSlice)
	}

	tbl.WriteLock()
	touched, err := table.InsertRows(tbl, newRows, e.Catalog)
	if err != nil {
		tbl.WriteUnlock()
		return 0, err
	}
	inserted := int64(len(newRows))
	tbl.WriteUnlock()

	if e.WALWriter != nil {
		for _, pos := range touched {
			sp := tbl.Heaps[pos]
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(tbl.HeapIDs[pos]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return inserted, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return inserted, nil
}

func (e *DMLExecutor) executeUpdate(stmt *prql.UpdateStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	tbl, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	// Validate target column names
	for _, assign := range stmt.Assignments {
		if !columnExists(tbl.Schema, assign.Name) {
			return 0, fmt.Errorf("column %q not found in table %q", assign.Name, p.Source)
		}
	}

	resolvedAssigns := stmt.Assignments

	plan, err := BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &EvalContext{Params: params}

	type cellUpdate struct {
		rowIdx int
		colIdx int
		newVal any
	}
	var cellUpdates []cellUpdate
	var updated int64

	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}

		rowIDVal := uint64(tup.RowID)
		if rowIDVal == 0 || rowIDVal > uint64(len(tbl.Rows)) || rowIDVal > math.MaxInt {
			continue
		}
		rowIdx := int(rowIDVal) - 1

		evalCtx.Tuple = tup
		for _, assign := range resolvedAssigns {
			colIdx := -1
			for i, col := range tbl.Schema {
				if strings.EqualFold(col, assign.Name) {
					colIdx = i
					break
				}
			}
			if colIdx >= 0 {
				newVal, err := Eval(assign.Value, evalCtx)
				if err != nil {
					return 0, err
				}
				var meta table.ColumnMeta
				if colIdx < len(tbl.ColumnMeta) {
					meta = tbl.ColumnMeta[colIdx]
				} else {
					meta = table.ColumnMeta{Name: assign.Name, IsNullable: true}
				}
				convertedVal, err := ValidateAndConvertUpdateValue(meta, newVal)
				if err != nil {
					return 0, err
				}
				cellUpdates = append(
					cellUpdates,
					cellUpdate{rowIdx: rowIdx, colIdx: colIdx, newVal: convertedVal},
				)
			}
		}
		updated++
	}

	tbl.WriteLock()
	cells := make([]table.CellUpdate, len(cellUpdates))
	for i, cu := range cellUpdates {
		cells[i] = table.CellUpdate{RowIdx: cu.rowIdx, ColIdx: cu.colIdx, NewVal: cu.newVal}
	}
	if err := table.UpdateRows(tbl, cells, e.Catalog); err != nil {
		tbl.WriteUnlock()
		return 0, err
	}
	tbl.WriteUnlock()

	if e.WALWriter != nil {
		for i, sp := range tbl.Heaps {
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(tbl.HeapIDs[i]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return updated, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return updated, nil
}

func (e *DMLExecutor) executeDelete(stmt *prql.DeleteStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	tbl, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	// Unconditional delete
	if len(p.Transforms) == 0 {
		tbl.WriteLock()
		deleted := int64(len(tbl.Rows))
		if err := table.DeleteAll(tbl); err != nil {
			tbl.WriteUnlock()
			return 0, err
		}
		tbl.WriteUnlock()
		if e.WALWriter != nil {
			for i, sp := range tbl.Heaps {
				frame := wal.NewFrame(
					0,
					e.TxID,
					page.ID(tbl.HeapIDs[i]),
					wal.FrameTypePageWrite,
					page.PageSize,
				)
				lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
				if err != nil {
					return 0, err
				}
				sp.SetPageLSN(lsn)
			}

			if e.DeferCommit {
				return deleted, nil
			}
			if err := e.WALWriter.Commit(e.TxID); err != nil {
				return 0, err
			}
		}
		return deleted, nil
	}

	// Filtered delete
	plan, err := BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	toDelete := make(map[int]bool)
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}
		rowIDVal := uint64(tup.RowID)
		if rowIDVal > 0 && rowIDVal <= uint64(len(tbl.Rows)) && rowIDVal <= math.MaxInt {
			rowIdx := int(rowIDVal) - 1
			toDelete[rowIdx] = true
		}
	}

	tbl.WriteLock()
	deleted := int64(len(toDelete))
	if err := table.DeleteRows(tbl, toDelete, e.Catalog); err != nil {
		tbl.WriteUnlock()
		return 0, err
	}
	tbl.WriteUnlock()

	if e.WALWriter != nil {
		for i, sp := range tbl.Heaps {
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(tbl.HeapIDs[i]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return deleted, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return deleted, nil
}

// RebuildPage re-serializes the table's rows into the heap chain. Used by
// transaction rollback: the aborted WAL frames are discarded at recovery, so
// the page images that reach disk must not retain uncommitted slots. A row
// that fails re-serialization was serialized successfully at write time, so
// failure here is a corruption signal, not a normal path.
func RebuildPage(t *table.Table) {
	payloads := make([][]byte, 0, len(t.Rows))
	for _, r := range t.Rows {
		payload, err := table.SerializeRow(t, r)
		if err != nil {
			telemetry.Default.RecordError()
			continue
		}
		payloads = append(payloads, payload)
	}
	if err := t.ReplaceAll(payloads); err != nil {
		telemetry.Default.RecordError()
	}
}
