package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

const secondsPerDay = 86_400

// Rows streams or iterates query result rows.
type Rows struct {
	ctx      context.Context
	op       exec.Operator
	onClose  func() error
	colNames []string
	colTypes []exec.ColumnType
	prqlCols []prql.Column

	curChunk *exec.Chunk
	rowIdx   int
	rowBuf   []record.Value

	matRows [][]record.Value
	matIdx  int
	isMat   bool

	hasRow bool
	err    error
	closed bool
	eof    bool
}

func newStreamingRows(
	ctx context.Context,
	op exec.Operator,
	colNames []string,
	colTypes []exec.ColumnType,
	prqlCols []prql.Column,
	onClose func() error,
) (*Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if op == nil {
		return nil, fmt.Errorf("%w: nil operator", ErrInvalidArgument)
	}
	if err := op.Open(ctx); err != nil {
		closeErr := op.Close()
		var txErr error
		if onClose != nil {
			txErr = onClose()
		}
		return nil, NormalizeError(errors.Join(err, closeErr, txErr))
	}
	return &Rows{
		ctx:      ctx,
		op:       op,
		onClose:  onClose,
		colNames: slices.Clone(colNames),
		colTypes: slices.Clone(colTypes),
		prqlCols: clonePRQLCols(prqlCols),
		rowIdx:   -1,
		rowBuf:   make([]record.Value, len(colNames)),
	}, nil
}

func newMaterializedRows(
	colNames []string,
	colTypes []exec.ColumnType,
	prqlCols []prql.Column,
	rows [][]record.Value,
) *Rows {
	return &Rows{
		colNames: slices.Clone(colNames),
		colTypes: slices.Clone(colTypes),
		prqlCols: clonePRQLCols(prqlCols),
		matRows:  rows,
		matIdx:   -1,
		isMat:    true,
		rowBuf:   make([]record.Value, len(colNames)),
	}
}

func newExplainRows(planText string) *Rows {
	col := prql.Column{Name: "plan", Type: prql.TypeText}
	return newMaterializedRows(
		[]string{"plan"},
		[]exec.ColumnType{{Type: record.TypeText, Nullable: false}},
		[]prql.Column{col},
		[][]record.Value{{record.TextValue(planText)}},
	)
}

func newEmptyRows() *Rows {
	return newMaterializedRows(nil, nil, nil, nil)
}

func materializeAndCloseOperator(ctx context.Context, op exec.Operator) ([][]record.Value, error) {
	if op == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() { _ = op.Close() }()
	if err := op.Open(ctx); err != nil {
		return nil, err
	}
	numCols := len(op.Schema())
	tmp := make([]record.Value, numCols)
	var rows [][]record.Value
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			return nil, err
		}
		if ch == nil {
			break
		}
		n := ch.LogicalLen()
		for i := range n {
			if err := ch.GetRow(i, tmp); err != nil {
				return nil, err
			}
			rowCopy := make([]record.Value, numCols)
			for c := range numCols {
				rowCopy[c] = tmp[c].Clone()
			}
			rows = append(rows, rowCopy)
		}
	}
	if err := op.Close(); err != nil {
		return nil, err
	}
	return rows, nil
}

// Columns returns a copy of the result column names.
func (r *Rows) Columns() []string {
	if r == nil || len(r.colNames) == 0 {
		return nil
	}
	return slices.Clone(r.colNames)
}

// ColumnTypes returns a copy of the physical execution column types.
func (r *Rows) ColumnTypes() []exec.ColumnType {
	if r == nil || len(r.colTypes) == 0 {
		return nil
	}
	return slices.Clone(r.colTypes)
}

// PRQLColumns returns a copy of the resolved PRQL column metadata.
func (r *Rows) PRQLColumns() []prql.Column {
	if r == nil || len(r.prqlCols) == 0 {
		return nil
	}
	return clonePRQLCols(r.prqlCols)
}

// Next advances to the next row, returning false on EOF or error.
func (r *Rows) Next() bool {
	if r == nil || r.closed || r.eof || r.err != nil {
		return false
	}
	if r.isMat {
		r.matIdx++
		if r.matIdx >= len(r.matRows) {
			r.eof = true
			r.hasRow = false
			_ = r.Close()
			return false
		}
		copy(r.rowBuf, r.matRows[r.matIdx])
		r.hasRow = true
		return true
	}

	if r.curChunk != nil && r.rowIdx+1 < r.curChunk.LogicalLen() {
		r.rowIdx++
		if err := r.curChunk.GetRow(r.rowIdx, r.rowBuf); err != nil {
			r.err = NormalizeError(err)
			r.hasRow = false
			_ = r.Close()
			return false
		}
		r.hasRow = true
		return true
	}

	for {
		ch, err := r.op.Next(r.ctx)
		if err != nil {
			r.err = NormalizeError(err)
			r.hasRow = false
			_ = r.Close()
			return false
		}
		if ch == nil {
			r.eof = true
			r.hasRow = false
			if cerr := r.Close(); cerr != nil && r.err == nil {
				r.err = cerr
			}
			return false
		}
		if ch.LogicalLen() == 0 {
			continue
		}
		r.curChunk = ch
		r.rowIdx = 0
		if err := r.curChunk.GetRow(0, r.rowBuf); err != nil {
			r.err = NormalizeError(err)
			r.hasRow = false
			_ = r.Close()
			return false
		}
		r.hasRow = true
		return true
	}
}

// Row returns a cloned slice of the current row's record values.
func (r *Rows) Row() ([]record.Value, error) {
	if r == nil || !r.hasRow {
		return nil, fmt.Errorf("%w: no current row", ErrInvalidArgument)
	}
	out := make([]record.Value, len(r.rowBuf))
	for i := range r.rowBuf {
		out[i] = r.rowBuf[i].Clone()
	}
	return out, nil
}

// RawRow returns the borrowed current row slice without cloning.
// Callers must not retain the slice or its byte payloads past the next Next() or Close().
func (r *Rows) RawRow() ([]record.Value, error) {
	if r == nil || !r.hasRow {
		return nil, fmt.Errorf("%w: no current row", ErrInvalidArgument)
	}
	return r.rowBuf, nil
}

// Scan copies the current row's columns into dest pointers.
func (r *Rows) Scan(dest ...any) error {
	if r == nil || !r.hasRow {
		return fmt.Errorf("%w: Scan called without an active row", ErrInvalidArgument)
	}
	if len(dest) != len(r.rowBuf) {
		return fmt.Errorf(
			"%w: Scan expected %d destination arguments, got %d",
			ErrInvalidArgument,
			len(r.rowBuf),
			len(dest),
		)
	}
	for i, d := range dest {
		if err := scanRecordValue(r.rowBuf[i], d); err != nil {
			return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, i, err)
		}
	}
	return nil
}

func scanRecordValue(val record.Value, dest any) error {
	if dest == nil {
		return fmt.Errorf("%w: nil Scan destination", ErrInvalidArgument)
	}
	switch d := dest.(type) {
	case *record.Value:
		if d == nil {
			return fmt.Errorf("%w: nil *record.Value", ErrInvalidArgument)
		}
		*d = val.Clone()
		return nil
	case *any:
		if d == nil {
			return fmt.Errorf("%w: nil *any", ErrInvalidArgument)
		}
		*d = recordValueToGoAny(val)
		return nil
	case *[]byte:
		if d == nil {
			return fmt.Errorf("%w: nil *[]byte", ErrInvalidArgument)
		}
		if val.IsNull() {
			*d = nil
			return nil
		}
		switch val.Type() {
		case record.TypeBlob, record.TypeJSON:
			*d = slices.Clone(val.Bytes())
			return nil
		case record.TypeText:
			*d = []byte(val.Text())
			return nil
		default:
			return fmt.Errorf("cannot scan %s into *[]byte", val.Type())
		}
	}

	if val.IsNull() {
		return fmt.Errorf("cannot scan NULL into %T", dest)
	}

	switch d := dest.(type) {
	case *bool:
		if d == nil {
			return fmt.Errorf("%w: nil *bool", ErrInvalidArgument)
		}
		if val.Type() != record.TypeBool {
			return fmt.Errorf("cannot scan %s into *bool", val.Type())
		}
		*d = val.Bool()
		return nil
	case *int64:
		if d == nil {
			return fmt.Errorf("%w: nil *int64", ErrInvalidArgument)
		}
		switch val.Type() {
		case record.TypeInt:
			*d = val.Int64()
			return nil
		case record.TypeEnum:
			*d = int64(val.Enum())
			return nil
		default:
			return fmt.Errorf("cannot scan %s into *int64", val.Type())
		}
	case *int:
		if d == nil {
			return fmt.Errorf("%w: nil *int", ErrInvalidArgument)
		}
		var n int64
		switch val.Type() {
		case record.TypeInt:
			n = val.Int64()
		case record.TypeEnum:
			n = int64(val.Enum())
		default:
			return fmt.Errorf("cannot scan %s into *int", val.Type())
		}
		if n < math.MinInt || n > math.MaxInt {
			return fmt.Errorf("int64 %d overflows int", n)
		}
		*d = int(n)
		return nil
	case *float64:
		if d == nil {
			return fmt.Errorf("%w: nil *float64", ErrInvalidArgument)
		}
		switch val.Type() {
		case record.TypeFloat:
			*d = val.Float64()
			return nil
		case record.TypeInt:
			*d = float64(val.Int64())
			return nil
		default:
			return fmt.Errorf("cannot scan %s into *float64", val.Type())
		}
	case *string:
		if d == nil {
			return fmt.Errorf("%w: nil *string", ErrInvalidArgument)
		}
		if val.Type() != record.TypeText {
			return fmt.Errorf("cannot scan %s into *string", val.Type())
		}
		*d = val.Text()
		return nil
	case *time.Time:
		if d == nil {
			return fmt.Errorf("%w: nil *time.Time", ErrInvalidArgument)
		}
		switch val.Type() {
		case record.TypeTimestamp:
			sec, nsec := val.Timestamp()
			*d = time.Unix(sec, int64(nsec)).UTC()
			return nil
		case record.TypeDate:
			*d = time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC()
			return nil
		default:
			return fmt.Errorf("cannot scan %s into *time.Time", val.Type())
		}
	default:
		return fmt.Errorf("unsupported Scan destination %T", dest)
	}
}

func recordValueToGoAny(val record.Value) any {
	if val.IsNull() {
		return nil
	}
	switch val.Type() {
	case record.TypeBool:
		return val.Bool()
	case record.TypeInt:
		return val.Int64()
	case record.TypeFloat:
		return val.Float64()
	case record.TypeText:
		return val.Text()
	case record.TypeBlob, record.TypeJSON:
		return slices.Clone(val.Bytes())
	case record.TypeDate:
		return time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC()
	case record.TypeTime:
		return time.Duration(val.TimeNanos())
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC()
	case record.TypeUUID:
		return val.UUID()
	case record.TypeEnum:
		return val.Enum()
	case record.TypeStruct:
		fields := val.StructFields()
		out := make([]any, len(fields))
		for i, f := range fields {
			out[i] = recordValueToGoAny(f)
		}
		return out
	default:
		return nil
	}
}

// Err returns any error encountered during iteration.
func (r *Rows) Err() error {
	if r == nil {
		return nil
	}
	return r.err
}

// Close releases operator resources and any ephemeral transaction.
func (r *Rows) Close() error {
	if r == nil || r.closed {
		return nil
	}
	r.closed = true
	r.hasRow = false
	r.curChunk = nil
	r.matRows = nil

	var opErr, closeErr error
	if r.op != nil {
		opErr = r.op.Close()
		r.op = nil
	}
	if r.onClose != nil {
		closeErr = r.onClose()
		r.onClose = nil
	}
	return NormalizeError(errors.Join(opErr, closeErr))
}
