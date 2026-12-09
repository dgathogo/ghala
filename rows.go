package ghala

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/record"
)

const secondsPerDay = 86_400

// Rows streams query result rows.
type Rows struct {
	rows       *db.Rows
	cols       []string
	colMeta    []colMeta
	schemaKey  string
	schemaInit bool
	lastType   reflect.Type
	lastPlan   *structPlan
}

// Row represents a single query result row returned by QueryRow.
type Row struct {
	rows *Rows
	err  error
	done bool
}

// Columns returns the result column names.
func (r *Rows) Columns() []string {
	if r == nil || r.rows == nil {
		return nil
	}
	if r.cols != nil {
		return slices.Clone(r.cols)
	}
	return r.rows.Columns()
}

// ColumnTypes returns metadata for each result column.
func (r *Rows) ColumnTypes() []ColumnType {
	if r == nil || r.rows == nil {
		return nil
	}
	names := r.Columns()
	cts := r.rows.ColumnTypes()
	n := max(len(names), len(cts))
	if n == 0 {
		return nil
	}
	out := make([]ColumnType, n)
	for i := range n {
		if i < len(names) {
			out[i].Name = names[i]
		}
		if i < len(cts) {
			out[i].TypeName = cts[i].Type.String()
			out[i].Nullable = cts[i].Nullable
		}
	}
	return out
}

// Next advances to the next row, returning false on EOF or error.
func (r *Rows) Next() bool {
	if r == nil || r.rows == nil {
		return false
	}
	return r.rows.Next()
}

// Scan copies the current row's columns into dest pointers.
func (r *Rows) Scan(dest ...any) error {
	if r == nil || r.rows == nil {
		return fmt.Errorf("%w: Scan called on nil Rows", ErrInvalidArgument)
	}
	raw, err := r.rows.RawRow()
	if err != nil {
		return err
	}
	if len(dest) != len(raw) {
		return fmt.Errorf(
			"%w: Scan expected %d destination arguments, got %d",
			ErrInvalidArgument,
			len(raw),
			len(dest),
		)
	}
	for i, d := range dest {
		if err := scanValueInto(raw[i], d); err != nil {
			return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, i, err)
		}
	}
	return nil
}

// ScanStruct scans the current row into the struct pointed to by dst.
func (r *Rows) ScanStruct(dst any) error {
	if r == nil || r.rows == nil {
		return fmt.Errorf("%w: ScanStruct called on nil Rows", ErrInvalidArgument)
	}
	return r.scanStruct(dst)
}

// Err returns any error encountered during iteration.
func (r *Rows) Err() error {
	if r == nil || r.rows == nil {
		return nil
	}
	return mapError(r.rows.Err())
}

// Close releases result resources.
func (r *Rows) Close() error {
	if r == nil || r.rows == nil {
		return nil
	}
	return mapError(r.rows.Close())
}

// Scan copies the single row's columns into dest pointers and closes the row.
func (r *Row) Scan(dest ...any) error {
	return r.finish(func(rows *Rows) error {
		return rows.Scan(dest...)
	})
}

// ScanStruct scans the single row into the struct pointed to by dst and closes the row.
func (r *Row) ScanStruct(dst any) error {
	return r.finish(func(rows *Rows) error {
		return rows.ScanStruct(dst)
	})
}

func (r *Row) finish(fn func(*Rows) error) error {
	if r == nil {
		return fmt.Errorf("%w: nil Row", ErrInvalidArgument)
	}
	if r.err != nil {
		return r.err
	}
	if r.done || r.rows == nil {
		return ErrNoRows
	}
	r.done = true
	defer func() { _ = r.rows.Close() }()

	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return ErrNoRows
	}
	scanErr := fn(r.rows)
	closeErr := r.rows.Close()
	if scanErr != nil {
		return scanErr
	}
	return closeErr
}

// Err returns any error encountered while executing QueryRow.
func (r *Row) Err() error {
	if r == nil {
		return nil
	}
	if r.err != nil {
		return r.err
	}
	if r.rows != nil {
		return r.rows.Err()
	}
	return nil
}

func scanValueInto(val record.Value, dest any) error {
	if dest == nil {
		return errors.New("nil Scan destination")
	}
	switch d := dest.(type) {
	case *any:
		if d == nil {
			return errors.New("nil *any")
		}
		v, err := recordValueToAny(val)
		if err != nil {
			return err
		}
		*d = v
		return nil
	case *[]byte:
		if d == nil {
			return errors.New("nil *[]byte")
		}
		return scanBytesInto(val, d)
	case *bool:
		if d == nil {
			return errors.New("nil *bool")
		}
		b, err := extractBool(val)
		if err != nil {
			return err
		}
		*d = b
		return nil
	case *int64:
		if d == nil {
			return errors.New("nil *int64")
		}
		n, err := extractInt64(val)
		if err != nil {
			return err
		}
		*d = n
		return nil
	case *int:
		if d == nil {
			return errors.New("nil *int")
		}
		n, err := extractInt64(val)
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
			return errors.New("nil *float64")
		}
		f, err := extractFloat64(val)
		if err != nil {
			return err
		}
		*d = f
		return nil
	case *string:
		if d == nil {
			return errors.New("nil *string")
		}
		s, err := extractString(val)
		if err != nil {
			return err
		}
		*d = s
		return nil
	case *time.Time:
		if d == nil {
			return errors.New("nil *time.Time")
		}
		t, err := extractTime(val)
		if err != nil {
			return err
		}
		*d = t
		return nil
	case *time.Duration:
		if d == nil {
			return errors.New("nil *time.Duration")
		}
		dur, err := extractDuration(val)
		if err != nil {
			return err
		}
		*d = dur
		return nil
	case *[16]byte:
		if d == nil {
			return errors.New("nil *[16]byte")
		}
		u, err := extractUUID(val)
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
		v, err := recordValueToAny(val)
		if err != nil {
			return err
		}
		return sc.Scan(v)
	}
	elem := rv.Elem()
	if elem.Kind() == reflect.Struct {
		return fmt.Errorf("unsupported Scan destination %T (use ScanStruct for structs)", dest)
	}
	return setReflectValue(elem, val)
}

func scanBytesInto(val record.Value, dst *[]byte) error {
	if val.IsNull() {
		*dst = nil
		return nil
	}
	switch val.Type() {
	case record.TypeBlob:
		*dst = slices.Clone(val.Bytes())
		return nil
	case record.TypeJSON:
		b, err := jsonb.ToJSON(val.Bytes())
		if err != nil {
			return err
		}
		*dst = b
		return nil
	case record.TypeText:
		*dst = []byte(val.Text())
		return nil
	case record.TypeUUID:
		u := val.UUID()
		*dst = slices.Clone(u[:])
		return nil
	default:
		return fmt.Errorf("cannot scan %s into *[]byte", val.Type())
	}
}

func extractBool(val record.Value) (bool, error) {
	if val.IsNull() {
		return false, errors.New("cannot scan NULL into bool")
	}
	if val.Type() != record.TypeBool {
		return false, fmt.Errorf("cannot scan %s into bool", val.Type())
	}
	return val.Bool(), nil
}

func extractInt64(val record.Value) (int64, error) {
	if val.IsNull() {
		return 0, errors.New("cannot scan NULL into int")
	}
	switch val.Type() {
	case record.TypeInt:
		return val.Int64(), nil
	case record.TypeEnum:
		return int64(val.Enum()), nil
	default:
		return 0, fmt.Errorf("cannot scan %s into int", val.Type())
	}
}

func extractFloat64(val record.Value) (float64, error) {
	if val.IsNull() {
		return 0, errors.New("cannot scan NULL into float")
	}
	switch val.Type() {
	case record.TypeFloat:
		return val.Float64(), nil
	case record.TypeInt:
		return float64(val.Int64()), nil
	default:
		return 0, fmt.Errorf("cannot scan %s into float", val.Type())
	}
}

func extractString(val record.Value) (string, error) {
	if val.IsNull() {
		return "", errors.New("cannot scan NULL into string")
	}
	switch val.Type() {
	case record.TypeText:
		return val.Text(), nil
	case record.TypeJSON:
		return jsonb.ToJSONString(val.Bytes())
	case record.TypeUUID:
		return formatUUID(val.UUID()), nil
	default:
		return "", fmt.Errorf("cannot scan %s into string", val.Type())
	}
}

func extractTime(val record.Value) (time.Time, error) {
	if val.IsNull() {
		return time.Time{}, errors.New("cannot scan NULL into time.Time")
	}
	switch val.Type() {
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC(), nil
	case record.TypeDate:
		return time.Unix(int64(val.DateDays())*secondsPerDay, 0).UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("cannot scan %s into time.Time", val.Type())
	}
}

func extractDuration(val record.Value) (time.Duration, error) {
	if val.IsNull() {
		return 0, errors.New("cannot scan NULL into time.Duration")
	}
	if val.Type() != record.TypeTime {
		return 0, fmt.Errorf("cannot scan %s into time.Duration", val.Type())
	}
	return time.Duration(val.TimeNanos()), nil
}

func extractUUID(val record.Value) ([16]byte, error) {
	if val.IsNull() {
		return [16]byte{}, errors.New("cannot scan NULL into [16]byte")
	}
	if val.Type() != record.TypeUUID {
		return [16]byte{}, fmt.Errorf("cannot scan %s into [16]byte", val.Type())
	}
	return val.UUID(), nil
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

func recordValueToAny(val record.Value) (any, error) {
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
			v, err := recordValueToAny(f)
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
