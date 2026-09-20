package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/wal"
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
	var newRows [][]any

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

		// Enforce schema constraints if column metadata is configured
		for i, colName := range table.Schema {
			val := rowSlice[i]
			isNullable := true
			isPrimary := false
			if i < len(table.ColumnMeta) {
				isNullable = table.ColumnMeta[i].IsNullable
				isPrimary = table.ColumnMeta[i].IsPrimary
			}

			// 1. Not-null validation (primary keys are also inherently not null)
			if (!isNullable || isPrimary) && val == nil {
				return 0, fmt.Errorf("%w: column %q cannot be null", ErrConstraintViolation, colName)
			}

			// 2. Primary key uniqueness validation
			if isPrimary {
				// Check against existing rows
				table.ReadLock()
				for _, existingRow := range table.Rows {
					if i < len(existingRow) && compareValues(existingRow[i], val) == 0 {
						table.ReadUnlock()
						return 0, fmt.Errorf(
							"%w: duplicate primary key value %v for column %q",
							ErrConstraintViolation,
							val,
							colName,
						)
					}
				}
				table.ReadUnlock()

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

	table.WriteLock()
	sp := table.GetSlottedPage()
	for _, r := range newRows {
		payload := serializeRowPayload(r)
		_, _ = sp.Insert(payload)
	}
	table.Rows = append(table.Rows, newRows...)
	inserted := int64(len(newRows))
	table.WriteUnlock()

	if e.WALWriter != nil {
		rootPageID := table.RootPageID
		if rootPageID == 0 {
			rootPageID = 10
		}
		frame := wal.NewFrame(0, e.TxID, page.ID(rootPageID), wal.FrameTypePageWrite, page.PageSize)
		lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
		if err != nil {
			return 0, err
		}
		sp.SetPageLSN(lsn)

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
				cellUpdates = append(cellUpdates, cellUpdate{rowIdx: rowIdx, colIdx: colIdx, newVal: newVal})
			}
		}
		updated++
	}

	table.WriteLock()
	sp := table.GetSlottedPage()
	for _, cu := range cellUpdates {
		if cu.rowIdx < len(table.Rows) {
			table.Rows[cu.rowIdx][cu.colIdx] = cu.newVal
		}
	}
	table.WriteUnlock()

	if e.WALWriter != nil {
		rootPageID := table.RootPageID
		if rootPageID == 0 {
			rootPageID = 10
		}
		frame := wal.NewFrame(0, e.TxID, page.ID(rootPageID), wal.FrameTypePageWrite, page.PageSize)
		lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
		if err != nil {
			return 0, err
		}
		sp.SetPageLSN(lsn)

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
		table.WriteLock()
		deleted := int64(len(table.Rows))
		table.Rows = nil
		sp := table.GetSlottedPage()
		table.WriteUnlock()
		if e.WALWriter != nil {
			rootPageID := table.RootPageID
			if rootPageID == 0 {
				rootPageID = 10
			}
			frame := wal.NewFrame(0, e.TxID, page.ID(rootPageID), wal.FrameTypePageWrite, page.PageSize)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)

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

	table.WriteLock()
	var newRows [][]any
	for i, r := range table.Rows {
		if !toDelete[i] {
			newRows = append(newRows, r)
		}
	}
	deleted := int64(len(toDelete))
	table.Rows = newRows
	sp := table.GetSlottedPage()
	table.WriteUnlock()

	if e.WALWriter != nil {
		rootPageID := table.RootPageID
		if rootPageID == 0 {
			rootPageID = 10
		}
		frame := wal.NewFrame(0, e.TxID, page.ID(rootPageID), wal.FrameTypePageWrite, page.PageSize)
		lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
		if err != nil {
			return 0, err
		}
		sp.SetPageLSN(lsn)

		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return deleted, nil
}

func serializeRowPayload(values []any) []byte {
	var buf []byte
	colCount := uint16(len(values))
	var countBytes [2]byte
	binary.LittleEndian.PutUint16(countBytes[:], colCount)
	buf = append(buf, countBytes[:]...)

	for _, v := range values {
		switch val := v.(type) {
		case nil:
			buf = append(buf, 0)
		case int64:
			buf = append(buf, 1)
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], uint64(val))
			buf = append(buf, b[:]...)
		case int:
			buf = append(buf, 1)
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], uint64(val))
			buf = append(buf, b[:]...)
		case float64:
			buf = append(buf, 2)
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], math.Float64bits(val))
			buf = append(buf, b[:]...)
		case string:
			buf = append(buf, 3)
			strBytes := []byte(val)
			var l [2]byte
			binary.LittleEndian.PutUint16(l[:], uint16(len(strBytes)))
			buf = append(buf, l[:]...)
			buf = append(buf, strBytes...)
		case bool:
			buf = append(buf, 4)
			if val {
				buf = append(buf, 1)
			} else {
				buf = append(buf, 0)
			}
		case []byte:
			buf = append(buf, 5)
			var l [2]byte
			binary.LittleEndian.PutUint16(l[:], uint16(len(val)))
			buf = append(buf, l[:]...)
			buf = append(buf, val...)
		default:
			str := fmt.Sprintf("%v", val)
			buf = append(buf, 3)
			strBytes := []byte(str)
			var l [2]byte
			binary.LittleEndian.PutUint16(l[:], uint16(len(strBytes)))
			buf = append(buf, l[:]...)
			buf = append(buf, strBytes...)
		}
	}
	return buf
}
