package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"zenithdb/prql"
	"zenithdb/wal"
)

// DMLExecutor executes insert, pipelined update, and pipelined delete against table storage.
type DMLExecutor struct {
	Provider  TableProvider
	WALWriter *wal.Writer
	TxID      uint32
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider TableProvider, w *wal.Writer, txID uint32) *DMLExecutor {
	return &DMLExecutor{
		Provider:  provider,
		WALWriter: w,
		TxID:      txID,
	}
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

func (e *DMLExecutor) executeInsert(stmt *prql.InsertStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Table)
	if err != nil {
		return 0, err
	}

	evalCtx := &EvalContext{Params: params}
	var inserted int64

	for _, row := range stmt.Rows {
		rowSlice := make([]any, len(table.Schema))
		for colName, expr := range row.Fields {
			colIdx := -1
			for i, col := range table.Schema {
				if strings.EqualFold(col, colName) {
					colIdx = i
					break
				}
			}
			if colIdx == -1 {
				return 0, fmt.Errorf("column %q not found in table %q", colName, stmt.Table)
			}

			val, err := Eval(expr, evalCtx)
			if err != nil {
				return 0, err
			}
			rowSlice[colIdx] = val
		}

		table.Rows = append(table.Rows, rowSlice)
		inserted++
	}

	if e.WALWriter != nil {
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return inserted, nil
}

func (e *DMLExecutor) executeUpdate(stmt *prql.UpdateStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Source.Source)
	if err != nil {
		return 0, err
	}

	// Validate target column names
	for _, assign := range stmt.Assignments {
		if !columnExists(table.Schema, assign.Name) {
			return 0, fmt.Errorf("column %q not found in table %q", assign.Name, stmt.Source.Source)
		}
	}

	plan, err := BuildPlan(&stmt.Source, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &EvalContext{
		Schema: table.Schema,
		Params: params,
	}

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
		if rowIDVal == 0 || rowIDVal > uint64(len(table.Rows)) || rowIDVal > math.MaxInt {
			continue
		}
		rowIdx := int(rowIDVal) - 1

		evalCtx.Tuple = tup
		for _, assign := range stmt.Assignments {
			colIdx := -1
			for i, col := range table.Schema {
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
				table.Rows[rowIdx][colIdx] = newVal
			}
		}
		updated++
	}

	if e.WALWriter != nil {
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return updated, nil
}

func (e *DMLExecutor) executeDelete(stmt *prql.DeleteStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Source.Source)
	if err != nil {
		return 0, err
	}

	// Unconditional delete
	if len(stmt.Source.Transforms) == 0 {
		deleted := int64(len(table.Rows))
		table.Rows = nil
		if e.WALWriter != nil {
			if err := e.WALWriter.Commit(e.TxID); err != nil {
				return 0, err
			}
		}
		return deleted, nil
	}

	// Filtered delete
	plan, err := BuildPlan(&stmt.Source, e.Provider, params)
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
		if rowIDVal > 0 && rowIDVal <= uint64(len(table.Rows)) && rowIDVal <= math.MaxInt {
			rowIdx := int(rowIDVal) - 1
			toDelete[rowIdx] = true
		}
	}

	var newRows [][]any
	for i, r := range table.Rows {
		if !toDelete[i] {
			newRows = append(newRows, r)
		}
	}
	deleted := int64(len(toDelete))
	table.Rows = newRows

	if e.WALWriter != nil {
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return deleted, nil
}
