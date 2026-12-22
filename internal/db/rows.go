package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// Rows streams or iterates query result rows.
type Rows struct {
	ctx      context.Context
	op       exec.Operator
	onClose  func() error
	colNames []string
	colTypes []eval.ColumnType
	prqlCols []ir.Column

	curChunk    *eval.Chunk
	rowIdx      int
	rowBuf      []record.Value
	rowBufValid bool

	matChunks []*eval.Chunk
	matIdx    int
	isMat     bool

	hasRow    bool
	err       error
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
	eof       bool
	trace     *rowsTraceState

	colMeta    []colMeta
	schemaKey  string
	schemaInit bool
	lastType   reflect.Type
	lastPlan   *structPlan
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
	mem          *eval.MemoryAccount
	cacheHit     bool
	doneOnce     atomic.Bool
}

func newStreamingRows(
	ctx context.Context,
	op exec.Operator,
	colNames []string,
	colTypes []eval.ColumnType,
	prqlCols []ir.Column,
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
	colTypes []eval.ColumnType,
	prqlCols []ir.Column,
	chunks []*eval.Chunk,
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
	col := ir.Column{Name: "plan", Type: ir.TypeText}
	colTypes := []eval.ColumnType{{Type: record.TypeText, Nullable: false}}
	ch, err := eval.NewChunk(colTypes, 1, nil)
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
		[]ir.Column{col},
		[]*eval.Chunk{ch},
	), nil
}

func newEmptyRows() *Rows {
	return newMaterializedRows(nil, nil, nil, nil)
}

func closeChunks(chunks []*eval.Chunk) {
	for _, ch := range chunks {
		if ch != nil {
			ch.Close()
		}
	}
}

func materializeAndCloseOperatorWithStats(
	ctx context.Context,
	op exec.Operator,
	mem *eval.MemoryAccount,
	collectStats, keepChunks bool,
) ([]*eval.Chunk, int64, error) {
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
	var chunks []*eval.Chunk
	var chunkSchema []eval.ColumnType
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
			chunkSchema = make([]eval.ColumnType, len(ch.Cols))
			for i, col := range ch.Cols {
				chunkSchema[i] = col.ColumnType()
			}
		}
		dst, err := eval.NewChunk(chunkSchema, n, mem)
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
func (r *Rows) ColumnTypes() []eval.ColumnType {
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

// ColumnFieldType describes a nested struct field's type metadata without exposing internal/eval.
type ColumnFieldType struct {
	TypeName string
	Nullable bool
	Fields   []ColumnFieldType
}

// ColumnStructFields returns the nested field types for a struct column.
func (r *Rows) ColumnStructFields(index int) []ColumnFieldType {
	if r == nil || index < 0 || index >= len(r.colTypes) || len(r.colTypes[index].StructFields) == 0 {
		return nil
	}
	return convertColumnFieldTypes(r.colTypes[index].StructFields)
}

func convertColumnFieldTypes(fields []eval.ColumnType) []ColumnFieldType {
	if len(fields) == 0 {
		return nil
	}
	out := make([]ColumnFieldType, len(fields))
	for i, f := range fields {
		out[i] = ColumnFieldType{
			TypeName: f.Type.String(),
			Nullable: f.Nullable,
			Fields:   convertColumnFieldTypes(f.StructFields),
		}
	}
	return out
}

// PRQLColumnsRef returns the read-only PRQL column metadata slice without cloning.
func (r *Rows) PRQLColumnsRef() []ir.Column {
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
func (r *Rows) CurrentChunkRow() (*eval.Chunk, int, bool) {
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
func wrapScanColumnErr(colIdx int, err error) error {
	norm := NormalizeError(err)
	if isHighPrioritySentinel(norm) {
		return fmt.Errorf("column %d: %w", colIdx, norm)
	}
	return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, colIdx, norm)
}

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
	dst = dst[:len(ch.Cols)]
	for i := range dst {
		v, err := vectorRowToDriverValue(ch.Cols[i], phys)
		if err != nil {
			return wrapScanColumnErr(i, err)
		}
		dst[i] = v
	}
	return nil
}

func vectorRowToDriverValue(vec *eval.Vector, phys int) (driver.Value, error) {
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
		return time.Unix(int64(int32(vec.Ints()[phys]))*record.SecondsPerDay, 0).UTC(), nil
	case record.TypeTime:
		return formatTimeNanos(vec.Ints()[phys]), nil
	case record.TypeTimestamp:
		return time.Unix(vec.Ints()[phys], int64(vec.Nanos()[phys])).UTC(), nil
	case record.TypeUUID:
		return slices.Clone(vec.BytesAt(phys)), nil
	case record.TypeEnum:
		return int64(int16(vec.Ints()[phys])), nil
	case record.TypeJSON:
		return jsonb.ToJSON(vec.BytesAt(phys))
	case record.TypeStruct:
		anyVal, err := vectorToStructJSONAny(vec, phys)
		if err != nil {
			return nil, err
		}
		return json.Marshal(anyVal)
	default:
		return nil, fmt.Errorf("%w: unsupported column type %d", ErrCorrupt, vec.Type())
	}
}

func vectorToStructJSONAny(vec *eval.Vector, phys int) (any, error) {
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
	case record.TypeJSON:
		b, err := jsonb.ToJSON(vec.BytesAt(phys))
		if err != nil {
			return nil, err
		}
		return jsontext.Value(b), nil
	case record.TypeDate:
		return time.Unix(int64(int32(vec.Ints()[phys]))*record.SecondsPerDay, 0).UTC().Format(time.DateOnly), nil
	case record.TypeTime:
		return formatTimeNanos(vec.Ints()[phys]), nil
	case record.TypeTimestamp:
		return time.Unix(vec.Ints()[phys], int64(vec.Nanos()[phys])).UTC().Format(time.RFC3339Nano), nil
	case record.TypeUUID:
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return nil, err
		}
		return formatUUID(u), nil
	case record.TypeEnum:
		return int64(int16(vec.Ints()[phys])), nil
	case record.TypeStruct:
		numFields := vec.NumChildren()
		out := make([]any, numFields)
		for i := range numFields {
			v, err := vectorToStructJSONAny(vec.Child(i), phys)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported column type %d", ErrCorrupt, vec.Type())
	}
}

func formatTimeNanos(nanos int64) string {
	h := nanos / record.NanosPerHour
	rem := nanos % record.NanosPerHour
	m := rem / record.NanosPerMinute
	rem %= record.NanosPerMinute
	s := rem / record.NanosPerSecond
	ns := rem % record.NanosPerSecond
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
			ch  *eval.Chunk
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

func (r *Rows) activateChunk(ch *eval.Chunk) bool {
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
	if r == nil {
		return fmt.Errorf("%w: Scan called on nil Rows", ErrInvalidArgument)
	}
	ch, phys, ok := r.CurrentChunkRow()
	if !ok {
		return fmt.Errorf("%w: no current row", ErrInvalidArgument)
	}
	if len(dest) != len(ch.Cols) {
		return fmt.Errorf(
			"%w: Scan expected %d destination arguments, got %d",
			ErrInvalidArgument,
			len(ch.Cols),
			len(dest),
		)
	}
	for i, d := range dest {
		if err := scanVectorInto(ch.Cols[i], phys, d); err != nil {
			return wrapScanColumnErr(i, err)
		}
	}
	return nil
}

func scanVectorInto(vec *eval.Vector, phys int, dest any) error {
	if dest == nil {
		return fmt.Errorf("%w: nil Scan destination", ErrInvalidArgument)
	}
	switch d := dest.(type) {
	case *record.Value:
		if d == nil {
			return fmt.Errorf("%w: nil *record.Value", ErrInvalidArgument)
		}
		*d = vec.GetValue(phys).Clone()
		return nil
	case *any:
		if d == nil {
			return fmt.Errorf("%w: nil *any", ErrInvalidArgument)
		}
		v, err := vectorValueToAny(vec, phys)
		if err != nil {
			return err
		}
		*d = v
		return nil
	case *[]byte:
		if d == nil {
			return fmt.Errorf("%w: nil *[]byte", ErrInvalidArgument)
		}
		return scanBytesVecInto(vec, phys, d)
	case *bool:
		if d == nil {
			return fmt.Errorf("%w: nil *bool", ErrInvalidArgument)
		}
		b, err := extractBoolVec(vec, phys)
		if err != nil {
			return err
		}
		*d = b
		return nil
	case *int64:
		if d == nil {
			return fmt.Errorf("%w: nil *int64", ErrInvalidArgument)
		}
		n, err := extractInt64Vec(vec, phys)
		if err != nil {
			return err
		}
		*d = n
		return nil
	case *int:
		if d == nil {
			return fmt.Errorf("%w: nil *int", ErrInvalidArgument)
		}
		n, err := extractInt64Vec(vec, phys)
		if err != nil {
			return err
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
		f, err := extractFloat64Vec(vec, phys)
		if err != nil {
			return err
		}
		*d = f
		return nil
	case *string:
		if d == nil {
			return fmt.Errorf("%w: nil *string", ErrInvalidArgument)
		}
		s, err := extractStringVec(vec, phys)
		if err != nil {
			return err
		}
		*d = s
		return nil
	case *time.Time:
		if d == nil {
			return fmt.Errorf("%w: nil *time.Time", ErrInvalidArgument)
		}
		t, err := extractTimeVec(vec, phys)
		if err != nil {
			return err
		}
		*d = t
		return nil
	case *time.Duration:
		if d == nil {
			return fmt.Errorf("%w: nil *time.Duration", ErrInvalidArgument)
		}
		dur, err := extractDurationVec(vec, phys)
		if err != nil {
			return err
		}
		*d = dur
		return nil
	case *[16]byte:
		if d == nil {
			return fmt.Errorf("%w: nil *[16]byte", ErrInvalidArgument)
		}
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return err
		}
		*d = u
		return nil
	}

	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("Scan destination %T must be a non-nil pointer", dest)
	}
	if sc, ok := dest.(sql.Scanner); ok {
		v, err := vectorValueToAny(vec, phys)
		if err != nil {
			return err
		}
		return sc.Scan(v)
	}
	elem := rv.Elem()
	if elem.Kind() == reflect.Struct {
		return fmt.Errorf("unsupported Scan destination %T (use ScanStruct for structs)", dest)
	}
	return setReflectValueVec(elem, vec, phys)
}

func scanBytesVecInto(vec *eval.Vector, phys int, dst *[]byte) error {
	if vec.IsNull(phys) {
		*dst = nil
		return nil
	}
	switch vec.Type() {
	case record.TypeBlob:
		*dst = slices.Clone(vec.BytesAt(phys))
		return nil
	case record.TypeJSON:
		b, err := jsonb.ToJSON(vec.BytesAt(phys))
		if err != nil {
			return err
		}
		*dst = b
		return nil
	case record.TypeText:
		*dst = slices.Clone(vec.BytesAt(phys))
		return nil
	case record.TypeUUID:
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return err
		}
		*dst = slices.Clone(u[:])
		return nil
	default:
		return fmt.Errorf("cannot scan %s into *[]byte", vec.Type())
	}
}

func extractBoolVec(vec *eval.Vector, phys int) (bool, error) {
	if vec.IsNull(phys) {
		return false, errors.New("cannot scan NULL into bool")
	}
	if vec.Type() != record.TypeBool {
		return false, fmt.Errorf("cannot scan %s into bool", vec.Type())
	}
	return vec.Bools()[phys], nil
}

func extractInt64Vec(vec *eval.Vector, phys int) (int64, error) {
	if vec.IsNull(phys) {
		return 0, errors.New("cannot scan NULL into int")
	}
	switch vec.Type() {
	case record.TypeInt:
		return vec.Ints()[phys], nil
	case record.TypeEnum:
		return int64(int16(vec.Ints()[phys])), nil
	default:
		return 0, fmt.Errorf("cannot scan %s into int", vec.Type())
	}
}

func extractFloat64Vec(vec *eval.Vector, phys int) (float64, error) {
	if vec.IsNull(phys) {
		return 0, errors.New("cannot scan NULL into float")
	}
	switch vec.Type() {
	case record.TypeFloat:
		return vec.Floats()[phys], nil
	case record.TypeInt:
		return float64(vec.Ints()[phys]), nil
	default:
		return 0, fmt.Errorf("cannot scan %s into float", vec.Type())
	}
}

func extractStringVec(vec *eval.Vector, phys int) (string, error) {
	if vec.IsNull(phys) {
		return "", errors.New("cannot scan NULL into string")
	}
	switch vec.Type() {
	case record.TypeText:
		return string(vec.BytesAt(phys)), nil
	case record.TypeJSON:
		return jsonb.ToJSONString(vec.BytesAt(phys))
	case record.TypeUUID:
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return "", err
		}
		return formatUUID(u), nil
	default:
		return "", fmt.Errorf("cannot scan %s into string", vec.Type())
	}
}

func extractTimeVec(vec *eval.Vector, phys int) (time.Time, error) {
	if vec.IsNull(phys) {
		return time.Time{}, errors.New("cannot scan NULL into time.Time")
	}
	switch vec.Type() {
	case record.TypeTimestamp:
		return time.Unix(vec.Ints()[phys], int64(vec.Nanos()[phys])).UTC(), nil
	case record.TypeDate:
		return time.Unix(int64(int32(vec.Ints()[phys]))*record.SecondsPerDay, 0).UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("cannot scan %s into time.Time", vec.Type())
	}
}

func extractDurationVec(vec *eval.Vector, phys int) (time.Duration, error) {
	if vec.IsNull(phys) {
		return 0, errors.New("cannot scan NULL into time.Duration")
	}
	if vec.Type() != record.TypeTime {
		return 0, fmt.Errorf("cannot scan %s into time.Duration", vec.Type())
	}
	return time.Duration(vec.Ints()[phys]), nil
}

func extractUUIDVec(vec *eval.Vector, phys int) ([16]byte, error) {
	if vec.IsNull(phys) {
		return [16]byte{}, errors.New("cannot scan NULL into [16]byte")
	}
	if vec.Type() != record.TypeUUID {
		return [16]byte{}, fmt.Errorf("cannot scan %s into [16]byte", vec.Type())
	}
	b := vec.BytesAt(phys)
	if len(b) != 16 {
		return [16]byte{}, fmt.Errorf("corrupt UUID vector payload length %d", len(b))
	}
	var u [16]byte
	copy(u[:], b)
	return u, nil
}

func vectorValueToAny(vec *eval.Vector, phys int) (any, error) {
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
	case record.TypeJSON:
		return jsonb.ToJSON(vec.BytesAt(phys))
	case record.TypeDate:
		return time.Unix(int64(int32(vec.Ints()[phys]))*record.SecondsPerDay, 0).UTC(), nil
	case record.TypeTime:
		return time.Duration(vec.Ints()[phys]), nil
	case record.TypeTimestamp:
		return time.Unix(vec.Ints()[phys], int64(vec.Nanos()[phys])).UTC(), nil
	case record.TypeUUID:
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return nil, err
		}
		return slices.Clone(u[:]), nil
	case record.TypeEnum:
		return int64(int16(vec.Ints()[phys])), nil
	case record.TypeStruct:
		numFields := vec.NumChildren()
		out := make([]any, numFields)
		for i := range numFields {
			v, err := vectorValueToAny(vec.Child(i), phys)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported column type %d", ErrCorrupt, vec.Type())
	}
}

func formatUUID(u [16]byte) string {
	const hexDigits = "0123456789abcdef"
	var buf [36]byte
	pos := 0
	for i, b := range u {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[pos] = '-'
			pos++
		}
		buf[pos] = hexDigits[b>>4]
		buf[pos+1] = hexDigits[b&0x0f]
		pos += 2
	}
	return string(buf[:])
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
	if r == nil {
		return nil
	}
	first := false
	r.closeOnce.Do(func() {
		first = true
		r.closed.Store(true)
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
		r.closeErr = normErr
	})
	if !first {
		return nil
	}
	return r.closeErr
}
