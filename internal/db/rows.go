package db

import (
	"context"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

const (
	secondsPerDay  = 86_400
	nanosPerSecond = 1_000_000_000
	nanosPerMinute = 60 * nanosPerSecond
	nanosPerHour   = 60 * nanosPerMinute
)

// Rows streams or iterates query result rows.
type Rows struct {
	ctx      context.Context
	op       exec.Operator
	onClose  func() error
	colNames []string
	colTypes []exec.ColumnType
	prqlCols []prql.Column

	curChunk    *exec.Chunk
	rowIdx      int
	rowBuf      []record.Value
	rowBufValid bool

	matChunks []*exec.Chunk
	matIdx    int
	isMat     bool

	hasRow bool
	err    error
	closed atomic.Bool
	eof    bool
	trace  *rowsTraceState
}

type rowsTraceState struct {
	hooks        *TraceHooks
	slowLog      *slowQueryLog
	execSink     *queryTrace
	nowFn        func() time.Time
	ctx          context.Context
	query        string
	rawQuery     string
	stmtKind     string
	openStart    time.Time
	openDur      time.Duration
	activeDur    time.Duration
	hasActiveDur bool
	rowsCount    int64
	pagesRead    int64
	peakMem      int64
	mem          *exec.MemoryAccount
	cacheHit     bool
	doneOnce     atomic.Bool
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
	chunks []*exec.Chunk,
) *Rows {
	return &Rows{
		colNames:  slices.Clone(colNames),
		colTypes:  slices.Clone(colTypes),
		prqlCols:  clonePRQLCols(prqlCols),
		matChunks: chunks,
		matIdx:    -1,
		isMat:     true,
		rowBuf:    make([]record.Value, len(colNames)),
	}
}

func newExplainRows(planText string) (*Rows, error) {
	col := prql.Column{Name: "plan", Type: prql.TypeText}
	colTypes := []exec.ColumnType{{Type: record.TypeText, Nullable: false}}
	ch, err := exec.NewChunk(colTypes, 1, nil)
	if err != nil {
		return nil, err
	}
	if err := ch.AppendRow([]record.Value{record.TextValue(planText)}); err != nil {
		ch.Close()
		return nil, err
	}
	return newMaterializedRows(
		[]string{"plan"},
		colTypes,
		[]prql.Column{col},
		[]*exec.Chunk{ch},
	), nil
}

func newEmptyRows() *Rows {
	return newMaterializedRows(nil, nil, nil, nil)
}

func closeChunks(chunks []*exec.Chunk) {
	for _, ch := range chunks {
		if ch != nil {
			ch.Close()
		}
	}
}

func materializeAndCloseOperatorWithStats(
	ctx context.Context,
	op exec.Operator,
	collectStats, keepChunks bool,
) ([]*exec.Chunk, int64, error) {
	if op == nil {
		return nil, 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() { _ = op.Close() }()
	if err := op.Open(ctx); err != nil {
		return nil, 0, err
	}
	var chunks []*exec.Chunk
	var chunkSchema []exec.ColumnType
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			closeChunks(chunks)
			return nil, 0, err
		}
		if ch == nil {
			break
		}
		if !keepChunks {
			continue
		}
		n := ch.LogicalLen()
		if n == 0 {
			continue
		}
		if chunkSchema == nil {
			chunkSchema = make([]exec.ColumnType, len(ch.Cols))
			for i, col := range ch.Cols {
				chunkSchema[i] = col.ColumnType()
			}
		}
		dst, err := exec.NewChunk(chunkSchema, n, nil)
		if err != nil {
			closeChunks(chunks)
			return nil, 0, err
		}
		if err := ch.CompactInto(dst); err != nil {
			dst.Close()
			closeChunks(chunks)
			return nil, 0, err
		}
		chunks = append(chunks, dst)
	}
	var pagesRead int64
	if collectStats {
		pagesRead = sumOperatorPagesRead(op)
	}
	if err := op.Close(); err != nil {
		closeChunks(chunks)
		return nil, pagesRead, err
	}
	return chunks, pagesRead, nil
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

// ColumnTypeInfo returns the type name and nullability of column index.
func (r *Rows) ColumnTypeInfo(index int) (typeName string, nullable, ok bool) {
	if r == nil || index < 0 || index >= len(r.colTypes) {
		return "", false, false
	}
	return r.colTypes[index].Type.String(), r.colTypes[index].Nullable, true
}

// PRQLColumnsRef returns the read-only PRQL column metadata slice without cloning.
func (r *Rows) PRQLColumnsRef() []prql.Column {
	if r == nil {
		return nil
	}
	return r.prqlCols
}

// ColumnNamesRef returns the read-only column name slice without cloning.
func (r *Rows) ColumnNamesRef() []string {
	if r == nil {
		return nil
	}
	return r.colNames
}

// CurrentChunkRow returns the backing chunk and physical row index for the active row,
// or false if no chunk row is active.
func (r *Rows) CurrentChunkRow() (*exec.Chunk, int, bool) {
	if r == nil || !r.hasRow || r.curChunk == nil {
		return nil, 0, false
	}
	phys := r.curChunk.RowIndex(r.rowIdx)
	if phys < 0 || phys >= r.curChunk.Len {
		return nil, 0, false
	}
	return r.curChunk, phys, true
}

func (r *Rows) ensureRowBuf() error {
	if r.rowBufValid || r.curChunk == nil {
		return nil
	}
	if err := r.curChunk.GetRow(r.rowIdx, r.rowBuf); err != nil {
		return NormalizeError(err)
	}
	r.rowBufValid = true
	return nil
}

// ScanDriverRow copies the current row into dst as database/sql/driver.Value elements.
func (r *Rows) ScanDriverRow(dst []driver.Value) error {
	ch, phys, ok := r.CurrentChunkRow()
	if !ok {
		return fmt.Errorf("%w: no current row", ErrInvalidArgument)
	}
	if len(dst) != len(ch.Cols) {
		return fmt.Errorf(
			"%w: ScanDriverRow expected %d destination arguments, got %d",
			ErrInvalidArgument,
			len(ch.Cols),
			len(dst),
		)
	}
	for i, col := range ch.Cols {
		v, err := vectorRowToDriverValue(col, phys)
		if err != nil {
			return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, i, err)
		}
		dst[i] = v
	}
	return nil
}

func vectorRowToDriverValue(vec *exec.Vector, phys int) (driver.Value, error) {
	if vec.IsNull(phys) {
		return nil, nil
	}
	switch vec.Type() {
	case record.TypeBool:
		return vec.Bools()[phys], nil
	case record.TypeInt:
		return vec.Ints()[phys], nil
	case record.TypeFloat:
		return vec.Floats()[phys], nil
	case record.TypeText:
		return string(vec.BytesAt(phys)), nil
	case record.TypeBlob:
		return slices.Clone(vec.BytesAt(phys)), nil
	case record.TypeDate:
		return time.Unix(int64(int32(vec.Ints()[phys]))*secondsPerDay, 0).UTC(), nil
	case record.TypeTime:
		return formatTimeNanos(vec.Ints()[phys]), nil
	case record.TypeTimestamp:
		return time.Unix(vec.Ints()[phys], int64(vec.Nanos()[phys])).UTC(), nil
	case record.TypeUUID:
		return slices.Clone(vec.BytesAt(phys)), nil
	case record.TypeEnum:
		return int64(int16(vec.Ints()[phys])), nil
	case record.TypeJSON, record.TypeStruct:
		return recordValueToDriverValue(vec.GetValue(phys))
	default:
		return nil, nil
	}
}

func recordValueToDriverValue(val record.Value) (driver.Value, error) {
	if val.IsNull() {
		return nil, nil
	}
	switch val.Type() {
	case record.TypeBool:
		return val.Bool(), nil
	case record.TypeInt:
		return val.Int64(), nil
	case record.TypeFloat:
		return val.Float64(), nil
	case record.TypeText:
		return val.Text(), nil
	case record.TypeBlob:
		return slices.Clone(val.Bytes()), nil
	case record.TypeJSON:
		b, err := jsonb.ToJSON(val.Bytes())
		if err != nil {
			return nil, err
		}
		return b, nil
	case record.TypeDate:
		return time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC(), nil
	case record.TypeTime:
		return formatTimeNanos(val.TimeNanos()), nil
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC(), nil
	case record.TypeUUID:
		u := val.UUID()
		return slices.Clone(u[:]), nil
	case record.TypeEnum:
		return int64(val.Enum()), nil
	case record.TypeStruct:
		anyVal, err := recordValueToStructJSONAny(val)
		if err != nil {
			return nil, err
		}
		return json.Marshal(anyVal)
	default:
		return nil, nil
	}
}

func recordValueToStructJSONAny(val record.Value) (any, error) {
	if val.IsNull() {
		return nil, nil
	}
	switch val.Type() {
	case record.TypeBool:
		return val.Bool(), nil
	case record.TypeInt:
		return val.Int64(), nil
	case record.TypeFloat:
		return val.Float64(), nil
	case record.TypeText:
		return val.Text(), nil
	case record.TypeBlob:
		return slices.Clone(val.Bytes()), nil
	case record.TypeJSON:
		return jsonb.ToJSONString(val.Bytes())
	case record.TypeDate:
		return time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC().Format(time.DateOnly), nil
	case record.TypeTime:
		return formatTimeNanos(val.TimeNanos()), nil
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC().Format(time.RFC3339Nano), nil
	case record.TypeUUID:
		return formatUUID(val.UUID()), nil
	case record.TypeEnum:
		return int64(val.Enum()), nil
	case record.TypeStruct:
		fields := val.StructFields()
		out := make([]any, len(fields))
		for i, f := range fields {
			v, err := recordValueToStructJSONAny(f)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	default:
		return nil, nil
	}
}

func formatTimeNanos(nanos int64) string {
	h := nanos / nanosPerHour
	rem := nanos % nanosPerHour
	m := rem / nanosPerMinute
	rem %= nanosPerMinute
	s := rem / nanosPerSecond
	ns := rem % nanosPerSecond
	if ns == 0 {
		return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
	}
	frac := strings.TrimRight(fmt.Sprintf("%09d", ns), "0")
	return fmt.Sprintf("%02d:%02d:%02d.%s", h, m, s, frac)
}

// Next advances to the next row, returning false on EOF or error.
func (r *Rows) Next() bool {
	if r == nil || r.closed.Load() || r.eof || r.err != nil {
		return false
	}
	if r.curChunk != nil && r.rowIdx+1 < r.curChunk.LogicalLen() {
		r.rowIdx++
		phys := r.curChunk.RowIndex(r.rowIdx)
		if phys < 0 || phys >= r.curChunk.Len {
			r.err = NormalizeError(exec.ErrRowOutOfBounds)
			r.hasRow = false
			_ = r.Close()
			return false
		}
		r.rowBufValid = false
		r.hasRow = true
		if r.trace != nil {
			r.trace.rowsCount++
		}
		return true
	}
	if r.isMat {
		for {
			r.matIdx++
			if r.matIdx >= len(r.matChunks) {
				r.eof = true
				r.hasRow = false
				_ = r.Close()
				return false
			}
			ch := r.matChunks[r.matIdx]
			if ch == nil || ch.LogicalLen() == 0 {
				continue
			}
			return r.activateChunk(ch)
		}
	}

	for {
		var (
			ch  *exec.Chunk
			err error
		)
		if tr := r.trace; tr != nil {
			t0 := tr.nowFn()
			ch, err = r.op.Next(r.ctx)
			tr.activeDur += tr.nowFn().Sub(t0)
			tr.hasActiveDur = true
		} else {
			ch, err = r.op.Next(r.ctx)
		}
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
		return r.activateChunk(ch)
	}
}

func (r *Rows) activateChunk(ch *exec.Chunk) bool {
	if len(ch.Cols) != len(r.rowBuf) {
		r.err = NormalizeError(fmt.Errorf(
			"%w: got %d destination slots, want %d columns",
			record.ErrSchemaMismatch,
			len(r.rowBuf),
			len(ch.Cols),
		))
		r.hasRow = false
		_ = r.Close()
		return false
	}
	phys := ch.RowIndex(0)
	if phys < 0 || phys >= ch.Len {
		r.err = NormalizeError(exec.ErrRowOutOfBounds)
		r.hasRow = false
		_ = r.Close()
		return false
	}
	r.curChunk = ch
	r.rowIdx = 0
	r.rowBufValid = false
	r.hasRow = true
	if r.trace != nil {
		r.trace.rowsCount++
	}
	return true
}

// Row returns a cloned slice of the current row's record values.
func (r *Rows) Row() ([]record.Value, error) {
	if r == nil || !r.hasRow {
		return nil, fmt.Errorf("%w: no current row", ErrInvalidArgument)
	}
	if err := r.ensureRowBuf(); err != nil {
		return nil, err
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
	if err := r.ensureRowBuf(); err != nil {
		return nil, err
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
	if err := r.ensureRowBuf(); err != nil {
		return err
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
		v, err := recordValueToGoAny(val)
		if err != nil {
			return err
		}
		*d = v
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
		case record.TypeBlob:
			*d = slices.Clone(val.Bytes())
			return nil
		case record.TypeJSON:
			b, err := jsonb.ToJSON(val.Bytes())
			if err != nil {
				return err
			}
			*d = b
			return nil
		case record.TypeText:
			*d = []byte(val.Text())
			return nil
		case record.TypeUUID:
			u := val.UUID()
			*d = slices.Clone(u[:])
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
		switch val.Type() {
		case record.TypeText:
			*d = val.Text()
			return nil
		case record.TypeJSON:
			s, err := jsonb.ToJSONString(val.Bytes())
			if err != nil {
				return err
			}
			*d = s
			return nil
		case record.TypeUUID:
			*d = formatUUID(val.UUID())
			return nil
		default:
			return fmt.Errorf("cannot scan %s into *string", val.Type())
		}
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
	case *time.Duration:
		if d == nil {
			return fmt.Errorf("%w: nil *time.Duration", ErrInvalidArgument)
		}
		if val.Type() != record.TypeTime {
			return fmt.Errorf("cannot scan %s into *time.Duration", val.Type())
		}
		*d = time.Duration(val.TimeNanos())
		return nil
	case *[16]byte:
		if d == nil {
			return fmt.Errorf("%w: nil *[16]byte", ErrInvalidArgument)
		}
		if val.Type() != record.TypeUUID {
			return fmt.Errorf("cannot scan %s into *[16]byte", val.Type())
		}
		*d = val.UUID()
		return nil
	default:
		return fmt.Errorf("unsupported Scan destination %T", dest)
	}
}

func formatUUID(u [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func recordValueToGoAny(val record.Value) (any, error) {
	if val.IsNull() {
		return nil, nil
	}
	switch val.Type() {
	case record.TypeBool:
		return val.Bool(), nil
	case record.TypeInt:
		return val.Int64(), nil
	case record.TypeFloat:
		return val.Float64(), nil
	case record.TypeText:
		return val.Text(), nil
	case record.TypeBlob:
		return slices.Clone(val.Bytes()), nil
	case record.TypeJSON:
		return jsonb.ToJSON(val.Bytes())
	case record.TypeDate:
		return time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC(), nil
	case record.TypeTime:
		return time.Duration(val.TimeNanos()), nil
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC(), nil
	case record.TypeUUID:
		u := val.UUID()
		return slices.Clone(u[:]), nil
	case record.TypeEnum:
		return int64(val.Enum()), nil
	case record.TypeStruct:
		fields := val.StructFields()
		out := make([]any, len(fields))
		for i, f := range fields {
			v, err := recordValueToGoAny(f)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	default:
		return nil, nil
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
	if r == nil || !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	r.hasRow = false
	r.rowBufValid = false
	r.curChunk = nil
	closeChunks(r.matChunks)
	r.matChunks = nil

	var opErr, closeErr error
	tr := r.trace
	if r.op != nil {
		if tr != nil {
			tr.pagesRead += sumOperatorPagesRead(r.op)
			t0 := tr.nowFn()
			opErr = r.op.Close()
			tr.activeDur += tr.nowFn().Sub(t0)
			tr.hasActiveDur = true
		} else {
			opErr = r.op.Close()
		}
		r.op = nil
	}
	if tr != nil && tr.mem != nil {
		tr.peakMem = max(tr.peakMem, tr.mem.Peak())
	}
	if r.onClose != nil {
		closeErr = r.onClose()
		r.onClose = nil
	}
	normErr := NormalizeError(errors.Join(opErr, closeErr))
	if tr != nil && tr.doneOnce.CompareAndSwap(false, true) {
		hasDoneHook := tr.hooks != nil && tr.hooks.OnQueryDone != nil
		if hasDoneHook || tr.slowLog != nil {
			now := tr.nowFn()
			totalDur := max(now.Sub(tr.openStart), 0)
			doneErr := r.err
			if doneErr == nil {
				doneErr = normErr
			}
			if hasDoneHook {
				tr.hooks.OnQueryDone(tr.ctx, QueryDoneInfo{
					Query:                 tr.query,
					OpenDuration:          tr.openDur,
					ExecActiveDuration:    tr.activeDur,
					TotalLifetimeDuration: totalDur,
					Rows:                  tr.rowsCount,
					PagesRead:             tr.pagesRead,
					PeakWorkMemBytes:      tr.peakMem,
					PlanCacheHit:          tr.cacheHit,
					Err:                   doneErr,
				})
			}
			if tr.slowLog != nil {
				tr.slowLog.maybeRecord(
					now,
					tr.activeDur,
					totalDur,
					tr.stmtKind,
					tr.cacheHit,
					tr.rowsCount,
					tr.pagesRead,
					tr.peakMem,
					doneErr,
					tr.query,
					tr.rawQuery,
				)
			}
		} else if tr.execSink != nil {
			tr.execSink.absorbRowsTrace(tr)
		}
	}
	return normErr
}
