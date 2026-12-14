package eval

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

const (
	minInt64AsFloat64      = -0x1p63
	maxInt64PlusOneFloat64 = 0x1p63
)

var (
	shortMonthNames = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	fullMonthNames  = [12]string{
		"January",
		"February",
		"March",
		"April",
		"May",
		"June",
		"July",
		"August",
		"September",
		"October",
		"November",
		"December",
	}
	shortWeekdayNames = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	fullWeekdayNames  = [7]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
)

func IRTypeToRecordType(t ir.Type) record.Type {
	switch t {
	case ir.TypeNull:
		return record.TypeNull
	case ir.TypeBool:
		return record.TypeBool
	case ir.TypeInt:
		return record.TypeInt
	case ir.TypeFloat:
		return record.TypeFloat
	case ir.TypeText:
		return record.TypeText
	case ir.TypeBlob:
		return record.TypeBlob
	case ir.TypeDate:
		return record.TypeDate
	case ir.TypeTime:
		return record.TypeTime
	case ir.TypeTimestamp:
		return record.TypeTimestamp
	case ir.TypeUUID:
		return record.TypeUUID
	case ir.TypeEnum:
		return record.TypeEnum
	case ir.TypeJSON:
		return record.TypeJSON
	case ir.TypeComposite, ir.TypeTuple:
		return record.TypeStruct
	default:
		return record.TypeNull
	}
}

// ColumnTypesFromPRQL converts resolved PRQL schema columns into execution ColumnTypes.
// When resolveComposite is non-nil, composite types without inline fields are resolved via it.
func ColumnTypesFromPRQL(
	cols []ir.Column,
	resolveComposite func(typeName string) ([]ir.Column, bool),
) []ColumnType {
	if len(cols) == 0 {
		return nil
	}
	out := make([]ColumnType, len(cols))
	for i, c := range cols {
		out[i] = ColumnTypeFromPRQL(c, resolveComposite)
	}
	return out
}

// ColumnTypeFromPRQL converts one resolved PRQL column into an execution ColumnType.
func ColumnTypeFromPRQL(
	c ir.Column,
	resolveComposite func(typeName string) ([]ir.Column, bool),
) ColumnType {
	rt := IRTypeToRecordType(c.Type)
	if rt == record.TypeStruct {
		fields := c.Fields
		if len(fields) == 0 && c.TypeName != "" && resolveComposite != nil {
			if cf, ok := resolveComposite(c.TypeName); ok {
				fields = cf
			}
		}
		if len(fields) == 0 {
			return ColumnType{Type: record.TypeBool, Nullable: true}
		}
		return ColumnType{
			Type:         record.TypeStruct,
			Nullable:     true,
			StructFields: ColumnTypesFromPRQL(fields, resolveComposite),
		}
	}
	if !rt.ValidColumnType() {
		return ColumnType{Type: record.TypeBool, Nullable: true}
	}
	return ColumnType{
		Type:     rt,
		Nullable: true,
		EnumID:   c.EnumID,
	}
}

func parseCastTargetType(name string) (record.Type, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "int", "int64", "integer", "bigint":
		return record.TypeInt, true
	case "float", "float64", "double", "real":
		return record.TypeFloat, true
	case "bool", "boolean":
		return record.TypeBool, true
	case "text", "string", "varchar":
		return record.TypeText, true
	case "blob", "bytes", "bytea":
		return record.TypeBlob, true
	case "date":
		return record.TypeDate, true
	case "time":
		return record.TypeTime, true
	case "timestamp", "datetime", "timestamptz":
		return record.TypeTimestamp, true
	case "uuid":
		return record.TypeUUID, true
	case "json", "jsonb":
		return record.TypeJSON, true
	case "enum":
		return record.TypeEnum, true
	default:
		return record.TypeNull, false
	}
}

func wrapRecordParseErr(err error) error {
	if errors.Is(err, record.ErrInvalidArgument) {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return err
}

func parseDateString(s string) (record.Value, error) {
	v, err := record.ParseDate(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimeString(s string) (record.Value, error) {
	v, err := record.ParseTime(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimestampString(s string) (record.Value, error) {
	v, err := record.ParseTimestampLiteral(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseUUIDString(s string) (record.Value, error) {
	v, err := record.ParseUUID(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

// EvalLiteral evaluates a pure PRQL literal value without allocating an evaluator tree.
//
//nolint:revive // canonical eval entry point name
func EvalLiteral(lit *ir.Literal) (record.Value, error) {
	if lit == nil {
		return record.NullValue(), fmt.Errorf("%w: nil literal", ErrInvalidArgument)
	}
	return evalLiteral(lit)
}

func evalLiteral(lit *ir.Literal) (record.Value, error) {
	if lit.Type == ir.TypeNull || lit.Value == nil {
		return record.NullValue(), nil
	}
	switch lit.Type {
	case ir.TypeBool:
		b, ok := lit.Value.(bool)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid bool literal %T", ErrInvalidArgument, lit.Value)
		}
		return record.BoolValue(b), nil
	case ir.TypeInt:
		return literalIntValue(lit.Value)
	case ir.TypeFloat:
		return literalFloatValue(lit.Value)
	case ir.TypeText:
		s, ok := lit.Value.(string)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid text literal %T", ErrInvalidArgument, lit.Value)
		}
		if !utf8.ValidString(s) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(s), nil
	case ir.TypeBlob:
		switch v := lit.Value.(type) {
		case []byte:
			return record.BlobValue(v), nil
		case string:
			return record.BlobValue([]byte(v)), nil
		default:
			return record.Value{}, fmt.Errorf("%w: invalid blob literal %T", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeDate:
		switch v := lit.Value.(type) {
		case string:
			return parseDateString(v)
		case int32:
			return record.DateValue(v), nil
		case int64:
			if v < math.MinInt32 || v > math.MaxInt32 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			return record.DateValue(int32(v)), nil
		default:
			return record.Value{}, fmt.Errorf("%w: invalid date literal %T", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeTime:
		switch v := lit.Value.(type) {
		case string:
			return parseTimeString(v)
		case int64:
			return record.TimeValue(v)
		default:
			return record.Value{}, fmt.Errorf("%w: invalid time literal %T", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeTimestamp:
		s, ok := lit.Value.(string)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid timestamp literal %T", ErrInvalidArgument, lit.Value)
		}
		return parseTimestampString(s)
	case ir.TypeUUID:
		switch v := lit.Value.(type) {
		case string:
			return parseUUIDString(v)
		case [16]byte:
			return record.UUIDValue(v), nil
		default:
			return record.Value{}, fmt.Errorf("%w: invalid uuid literal %T", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeJSON:
		switch v := lit.Value.(type) {
		case string:
			return record.JSONTextValue([]byte(v))
		case []byte:
			return record.JSONTextValue(v)
		default:
			return record.Value{}, fmt.Errorf("%w: invalid json literal %T", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeEnum:
		switch v := lit.Value.(type) {
		case int16:
			return record.EnumValue(v), nil
		case int64:
			if v < math.MinInt16 || v > math.MaxInt16 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			return record.EnumValue(int16(v)), nil
		default:
			return record.Value{}, fmt.Errorf("%w: unresolved enum literal %v", ErrInvalidArgument, lit.Value)
		}
	case ir.TypeUnknown:
		return evalDynamicLiteral(lit.Value)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported literal type %s", record.ErrTypeMismatch, lit.Type)
	}
}

func literalIntValue(v any) (record.Value, error) {
	switch n := v.(type) {
	case int64:
		return record.IntValue(n), nil
	case int:
		return record.IntValue(int64(n)), nil
	case int32:
		return record.IntValue(int64(n)), nil
	default:
		return record.Value{}, fmt.Errorf("%w: invalid int literal %T", ErrInvalidArgument, v)
	}
}

func literalFloatValue(v any) (record.Value, error) {
	switch f := v.(type) {
	case float64:
		return record.FloatValue(f), nil
	case float32:
		return record.FloatValue(float64(f)), nil
	case int64:
		return record.FloatValue(float64(f)), nil
	case int:
		return record.FloatValue(float64(f)), nil
	default:
		return record.Value{}, fmt.Errorf("%w: invalid float literal %T", ErrInvalidArgument, v)
	}
}

func evalDynamicLiteral(v any) (record.Value, error) {
	switch x := v.(type) {
	case nil:
		return record.NullValue(), nil
	case bool:
		return record.BoolValue(x), nil
	case int64:
		return record.IntValue(x), nil
	case int:
		return record.IntValue(int64(x)), nil
	case float64:
		return record.FloatValue(x), nil
	case string:
		if !utf8.ValidString(x) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(x), nil
	case []byte:
		return record.BlobValue(x), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported literal value %T", ErrInvalidArgument, v)
	}
}

// EvalParam evaluates a bound PRQL parameter without compiling an evaluator tree.
//
//nolint:revive // canonical eval entry point name
func EvalParam(p *ir.Param, params Params) (record.Value, error) {
	if p == nil {
		return record.NullValue(), fmt.Errorf("%w: nil param", ErrInvalidArgument)
	}
	return coerceParamValue(p, params)
}

func coerceParamValue(p *ir.Param, params Params) (record.Value, error) {
	if p.Index <= 0 || p.Index > len(params) {
		return record.Value{}, fmt.Errorf(
			"%w: parameter $%d out of range [1..%d]",
			ErrInvalidArgument, p.Index, len(params),
		)
	}
	val := params[p.Index-1]
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST parameter must be detoasted", record.ErrInvalidArgument)
	}
	if val.IsNull() {
		return val, nil
	}
	if val.Type() == record.TypeText && !utf8.ValidString(val.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	if p.Type == ir.TypeUnknown || p.Type == ir.TypeNull {
		return val, nil
	}
	target := IRTypeToRecordType(p.Type)
	if val.Type() == target {
		return val, nil
	}
	// Preserve exact int64 precision for numeric comparison/arithmetic against TypeFloat.
	if (target == record.TypeFloat && val.Type() == record.TypeInt) ||
		(target == record.TypeInt && val.Type() == record.TypeFloat) {
		return val, nil
	}
	if val.Type() == record.TypeText {
		trimmed := strings.TrimSpace(val.Text())
		switch target {
		case record.TypeDate:
			return parseDateString(trimmed)
		case record.TypeTime:
			return parseTimeString(trimmed)
		case record.TypeTimestamp:
			return parseTimestampString(trimmed)
		case record.TypeUUID:
			return parseUUIDString(trimmed)
		case record.TypeJSON:
			return record.JSONTextValue([]byte(val.Text()))
		}
	}
	if target == record.TypeTimestamp && val.Type() == record.TypeDate {
		return record.TimestampValue(int64(val.DateDays())*record.SecondsPerDay, 0)
	}
	if target == record.TypeDate && val.Type() == record.TypeTimestamp {
		sec, _ := val.Timestamp()
		days := record.FloorDivInt64(sec, record.SecondsPerDay)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	return record.Value{}, fmt.Errorf(
		"%w: parameter $%d type %s cannot be coerced to %s",
		record.ErrTypeMismatch, p.Index, val.Type(), p.Type,
	)
}

func formatValueText(val record.Value) (string, error) {
	if val.IsNull() {
		return "", nil
	}
	if val.IsToast() {
		return "", fmt.Errorf("%w: TOAST value must be detoasted before formatting", record.ErrInvalidArgument)
	}
	switch val.Type() {
	case record.TypeBool:
		if val.Bool() {
			return "true", nil
		}
		return "false", nil
	case record.TypeInt:
		return strconv.FormatInt(val.Int64(), 10), nil
	case record.TypeFloat:
		return strconv.FormatFloat(val.Float64(), 'g', -1, 64), nil
	case record.TypeText:
		if !utf8.ValidString(val.Text()) {
			return "", record.ErrInvalidUTF8
		}
		return val.Text(), nil
	case record.TypeBlob:
		return hex.EncodeToString(val.Bytes()), nil
	case record.TypeDate:
		t := time.Unix(int64(val.DateDays())*record.SecondsPerDay, 0).UTC()
		return fmt.Sprintf("%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day()), nil
	case record.TypeTime:
		return formatTimeNanos(val.TimeNanos()), nil
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC().Format(time.RFC3339Nano), nil
	case record.TypeUUID:
		return formatUUID(val.UUID()), nil
	case record.TypeEnum:
		return strconv.FormatInt(int64(val.Enum()), 10), nil
	case record.TypeJSON:
		return jsonb.ToJSONString(val.Bytes())
	case record.TypeStruct:
		fields := val.StructFields()
		var b strings.Builder
		b.WriteByte('{')
		for i, f := range fields {
			if i > 0 {
				b.WriteString(", ")
			}
			if f.IsNull() {
				b.WriteString("null")
				continue
			}
			s, err := formatValueText(f)
			if err != nil {
				return "", err
			}
			b.WriteString(s)
		}
		b.WriteByte('}')
		return b.String(), nil
	default:
		return "", fmt.Errorf("%w: unsupported value type %s", record.ErrTypeMismatch, val.Type())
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
	frac := fmt.Sprintf("%09d", ns)
	frac = strings.TrimRight(frac, "0")
	return fmt.Sprintf("%02d:%02d:%02d.%s", h, m, s, frac)
}

func formatUUID(u [16]byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], u[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], u[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], u[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], u[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], u[10:16])
	return string(buf[:])
}

func castValue(val record.Value, target record.Type) (record.Value, error) {
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted before cast", record.ErrInvalidArgument)
	}
	if val.IsNull() {
		return record.NullValue(), nil
	}
	if val.Type() == target {
		if target == record.TypeText && !utf8.ValidString(val.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return val, nil
	}
	switch target {
	case record.TypeInt:
		return castToInt(val)
	case record.TypeFloat:
		return castToFloat(val)
	case record.TypeBool:
		return castToBool(val)
	case record.TypeText:
		s, err := formatValueText(val)
		if err != nil {
			return record.Value{}, err
		}
		return record.TextValue(s), nil
	case record.TypeDate:
		return castToDate(val)
	case record.TypeTime:
		return castToTime(val)
	case record.TypeTimestamp:
		return castToTimestamp(val)
	case record.TypeUUID:
		return castToUUID(val)
	case record.TypeJSON:
		return castToJSON(val)
	case record.TypeBlob:
		return castToBlob(val)
	case record.TypeEnum:
		return castToEnum(val)
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to %s", record.ErrTypeMismatch, val.Type(), target)
	}
}

func floatToInt64Checked(f float64) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, record.ErrValueOutOfRange
	}
	trunc := math.Trunc(f)
	if trunc == minInt64AsFloat64 {
		return math.MinInt64, nil
	}
	if trunc < minInt64AsFloat64 || trunc >= maxInt64PlusOneFloat64 {
		return 0, record.ErrValueOutOfRange
	}
	return int64(trunc), nil
}

func castToInt(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeFloat:
		i, err := floatToInt64Checked(val.Float64())
		if err != nil {
			return record.Value{}, err
		}
		return record.IntValue(i), nil
	case record.TypeBool:
		if val.Bool() {
			return record.IntValue(1), nil
		}
		return record.IntValue(0), nil
	case record.TypeText:
		i, err := strconv.ParseInt(strings.TrimSpace(val.Text()), 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return record.Value{}, fmt.Errorf("%w: %w", record.ErrValueOutOfRange, err)
			}
			return record.Value{}, fmt.Errorf("%w: invalid int %q", ErrInvalidArgument, val.Text())
		}
		return record.IntValue(i), nil
	case record.TypeEnum:
		return record.IntValue(int64(val.Enum())), nil
	case record.TypeJSON:
		sc, err := jsonb.DecodeScalar(val.Bytes())
		if err != nil {
			return record.Value{}, err
		}
		switch x := sc.(type) {
		case int64:
			return record.IntValue(x), nil
		case float64:
			i, err := floatToInt64Checked(x)
			if err != nil {
				return record.Value{}, err
			}
			return record.IntValue(i), nil
		default:
			return record.Value{}, fmt.Errorf("%w: cannot cast json value to int", record.ErrTypeMismatch)
		}
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to int", record.ErrTypeMismatch, val.Type())
	}
}

func castToFloat(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeInt:
		return record.FloatValue(float64(val.Int64())), nil
	case record.TypeBool:
		if val.Bool() {
			return record.FloatValue(1), nil
		}
		return record.FloatValue(0), nil
	case record.TypeText:
		f, err := strconv.ParseFloat(strings.TrimSpace(val.Text()), 64)
		if err != nil {
			return record.Value{}, fmt.Errorf("%w: invalid float %q", ErrInvalidArgument, val.Text())
		}
		return record.FloatValue(f), nil
	case record.TypeJSON:
		sc, err := jsonb.DecodeScalar(val.Bytes())
		if err != nil {
			return record.Value{}, err
		}
		switch x := sc.(type) {
		case int64:
			return record.FloatValue(float64(x)), nil
		case float64:
			return record.FloatValue(x), nil
		default:
			return record.Value{}, fmt.Errorf("%w: cannot cast json value to float", record.ErrTypeMismatch)
		}
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to float", record.ErrTypeMismatch, val.Type())
	}
}

func castToBool(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeInt:
		return record.BoolValue(val.Int64() != 0), nil
	case record.TypeFloat:
		f := val.Float64()
		if math.IsNaN(f) {
			return record.Value{}, fmt.Errorf("%w: cannot cast NaN to bool", record.ErrValueOutOfRange)
		}
		return record.BoolValue(f != 0), nil
	case record.TypeText:
		switch strings.ToLower(strings.TrimSpace(val.Text())) {
		case "true", "t", "1", "yes", "y", "on":
			return record.BoolValue(true), nil
		case "false", "f", "0", "no", "n", "off":
			return record.BoolValue(false), nil
		default:
			return record.Value{}, fmt.Errorf("%w: invalid bool %q", ErrInvalidArgument, val.Text())
		}
	case record.TypeJSON:
		sc, err := jsonb.DecodeScalar(val.Bytes())
		if err != nil {
			return record.Value{}, err
		}
		b, ok := sc.(bool)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: cannot cast json value to bool", record.ErrTypeMismatch)
		}
		return record.BoolValue(b), nil
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to bool", record.ErrTypeMismatch, val.Type())
	}
}

func castToDate(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeTimestamp:
		sec, _ := val.Timestamp()
		days := record.FloorDivInt64(sec, record.SecondsPerDay)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	case record.TypeText:
		return parseDateString(strings.TrimSpace(val.Text()))
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to date", record.ErrTypeMismatch, val.Type())
	}
}

func castToTime(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeTimestamp:
		sec, nsec := val.Timestamp()
		daySec := ((sec % record.SecondsPerDay) + record.SecondsPerDay) % record.SecondsPerDay
		return record.TimeValue(daySec*record.NanosPerSecond + int64(nsec))
	case record.TypeText:
		return parseTimeString(strings.TrimSpace(val.Text()))
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to time", record.ErrTypeMismatch, val.Type())
	}
}

func castToTimestamp(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeDate:
		return record.TimestampValue(int64(val.DateDays())*record.SecondsPerDay, 0)
	case record.TypeText:
		return parseTimestampString(strings.TrimSpace(val.Text()))
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to timestamp", record.ErrTypeMismatch, val.Type())
	}
}

func castToUUID(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeText:
		return parseUUIDString(strings.TrimSpace(val.Text()))
	case record.TypeBlob:
		b := val.Bytes()
		if len(b) != 16 {
			return record.Value{}, fmt.Errorf("%w: uuid requires 16 bytes, got %d", ErrInvalidArgument, len(b))
		}
		var u [16]byte
		copy(u[:], b)
		return record.UUIDValue(u), nil
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to uuid", record.ErrTypeMismatch, val.Type())
	}
}

func castToJSON(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeText:
		return record.JSONTextValue([]byte(val.Text()))
	case record.TypeBool:
		if val.Bool() {
			return record.JSONTextValue([]byte("true"))
		}
		return record.JSONTextValue([]byte("false"))
	case record.TypeInt:
		return record.JSONTextValue([]byte(strconv.FormatInt(val.Int64(), 10)))
	case record.TypeFloat:
		f := val.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.JSONTextValue([]byte(strconv.FormatFloat(f, 'g', -1, 64)))
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to json", record.ErrTypeMismatch, val.Type())
	}
}

func castToBlob(val record.Value) (record.Value, error) {
	switch val.Type() {
	case record.TypeText:
		if !utf8.ValidString(val.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.BlobValue([]byte(val.Text())), nil
	case record.TypeUUID:
		u := val.UUID()
		return record.BlobValue(u[:]), nil
	default:
		return record.Value{}, fmt.Errorf("%w: cannot cast %s to blob", record.ErrTypeMismatch, val.Type())
	}
}

func castToEnum(val record.Value) (record.Value, error) {
	if val.Type() == record.TypeInt {
		v := val.Int64()
		if v < math.MinInt16 || v > math.MaxInt16 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.EnumValue(int16(v)), nil
	}
	return record.Value{}, fmt.Errorf("%w: cannot cast %s to enum", record.ErrTypeMismatch, val.Type())
}

func IsStorableColumnType(ct ColumnType) bool {
	if !ct.Type.ValidColumnType() {
		return false
	}
	if ct.Type == record.TypeStruct {
		if len(ct.StructFields) == 0 {
			return false
		}
		for _, f := range ct.StructFields {
			if !IsStorableColumnType(f) {
				return false
			}
		}
	}
	return true
}

func inferExprColumnType(expr ir.Expr, inputTypes []ColumnType, schema []ir.Column) ColumnType {
	switch ex := expr.(type) {
	case *ir.Literal:
		rt := IRTypeToRecordType(ex.Type)
		if rt == record.TypeNull {
			return ColumnType{Type: record.TypeNull, Nullable: true}
		}
		return ColumnType{Type: rt, Nullable: false}
	case *ir.BlobLit:
		return ColumnType{Type: record.TypeBlob}
	case *ir.EnumRef:
		return ColumnType{Type: record.TypeEnum, EnumID: ex.EnumID}
	case *ir.Param:
		rt := IRTypeToRecordType(ex.Type)
		if rt == record.TypeNull || rt == record.TypeStruct {
			return ColumnType{Type: record.TypeNull, Nullable: true}
		}
		return ColumnType{Type: rt, Nullable: true, EnumID: ex.EnumID}
	case *ir.ColumnRef:
		return inferColRefColumnType(ex.Index, ex.Path, ex.Type, ex.EnumID, inputTypes, schema)
	case *ir.ExcludedRef:
		return inferColRefColumnType(ex.Index, ex.Path, ex.Type, ex.EnumID, inputTypes, schema)
	case *ir.RowRef:
		fields := make([]ColumnType, 0, len(ex.Names))
		for i := range ex.Names {
			idx := ex.Offset + i
			if idx >= 0 && idx < len(inputTypes) && IsStorableColumnType(inputTypes[idx]) {
				fields = append(fields, inputTypes[idx])
			} else {
				return ColumnType{Type: record.TypeNull, Nullable: true}
			}
		}
		if len(fields) == 0 {
			return ColumnType{Type: record.TypeNull, Nullable: true}
		}
		return ColumnType{Type: record.TypeStruct, StructFields: fields}
	case *ir.Tuple:
		if len(ex.Fields) == 0 {
			return ColumnType{Type: record.TypeNull, Nullable: true}
		}
		fields := make([]ColumnType, len(ex.Fields))
		for i, f := range ex.Fields {
			ct := inferExprColumnType(f.Value, inputTypes, schema)
			if !IsStorableColumnType(ct) {
				ct = ColumnType{Type: record.TypeBool, Nullable: true}
			}
			fields[i] = ct
		}
		return ColumnType{Type: record.TypeStruct, StructFields: fields}
	case *ir.IsNull:
		return ColumnType{Type: record.TypeBool}
	case *ir.FString:
		return ColumnType{Type: record.TypeText, Nullable: true}
	case *ir.Unary:
		if ex.Op == token.TokenNot {
			return ColumnType{Type: record.TypeBool, Nullable: true}
		}
		return inferExprColumnType(ex.Expr, inputTypes, schema)
	case *ir.Binary:
		return inferBinaryColumnType(ex, inputTypes, schema)
	case *ir.Case:
		return inferCaseColumnType(ex, inputTypes, schema)
	case *ir.Call:
		return inferCallColumnType(ex, inputTypes, schema)
	default:
		return ColumnType{Type: record.TypeNull, Nullable: true}
	}
}

func inferColRefColumnType(
	colIdx int,
	path []int,
	irType ir.Type,
	enumID int,
	inputTypes []ColumnType,
	schema []ir.Column,
) ColumnType {
	if colIdx >= 0 && colIdx < len(inputTypes) {
		ct := inputTypes[colIdx]
		var colMeta *ir.Column
		if colIdx < len(schema) {
			colMeta = &schema[colIdx]
		}
		for _, fid := range path {
			childIdx := resolveStructFieldIdx(fid, len(ct.StructFields), colMeta)
			if childIdx < 0 || childIdx >= len(ct.StructFields) {
				ct = ColumnType{}
				break
			}
			ct = ct.StructFields[childIdx]
			if colMeta != nil && childIdx < len(colMeta.Fields) {
				colMeta = &colMeta.Fields[childIdx]
			} else {
				colMeta = nil
			}
		}
		if IsStorableColumnType(ct) {
			return ct
		}
	}
	rt := IRTypeToRecordType(irType)
	if rt == record.TypeNull || rt == record.TypeStruct {
		return ColumnType{Type: record.TypeNull, Nullable: true}
	}
	return ColumnType{Type: rt, Nullable: true, EnumID: enumID}
}

func resolveStructFieldIdx(fid, numFields int, colMeta *ir.Column) int {
	if colMeta != nil && len(colMeta.Fields) > 0 {
		for i, f := range colMeta.Fields {
			if f.FieldID == fid {
				if i >= numFields {
					return -1
				}
				return i
			}
		}
		return -1
	}
	idx := fid - 1
	if idx < 0 || idx >= numFields {
		return -1
	}
	return idx
}

func combineColumnTypes(a, b ColumnType) ColumnType {
	if !IsStorableColumnType(a) {
		if IsStorableColumnType(b) {
			return b
		}
		return ColumnType{Type: record.TypeNull, Nullable: true}
	}
	if !IsStorableColumnType(b) {
		return a
	}
	if (a.Type == record.TypeInt && b.Type == record.TypeFloat) ||
		(a.Type == record.TypeFloat && b.Type == record.TypeInt) {
		return ColumnType{Type: record.TypeFloat, Nullable: true}
	}
	if a.Type == b.Type {
		if a.Type == record.TypeEnum {
			if a.EnumID != 0 && b.EnumID != 0 && a.EnumID != b.EnumID {
				return ColumnType{Type: record.TypeNull, Nullable: true}
			}
			out := a
			if out.EnumID == 0 {
				out.EnumID = b.EnumID
			}
			out.Nullable = a.Nullable || b.Nullable
			return out
		}
		if a.Type == record.TypeStruct {
			if len(a.StructFields) != len(b.StructFields) {
				return ColumnType{Type: record.TypeNull, Nullable: true}
			}
			sf := make([]ColumnType, len(a.StructFields))
			for i := range a.StructFields {
				f := combineColumnTypes(a.StructFields[i], b.StructFields[i])
				if !IsStorableColumnType(f) {
					return ColumnType{Type: record.TypeNull, Nullable: true}
				}
				sf[i] = f
			}
			return ColumnType{
				Type:         record.TypeStruct,
				Nullable:     a.Nullable || b.Nullable,
				StructFields: sf,
			}
		}
		out := a
		out.Nullable = a.Nullable || b.Nullable
		return out
	}
	return ColumnType{Type: record.TypeNull, Nullable: true}
}

func inferBinaryColumnType(ex *ir.Binary, inputTypes []ColumnType, schema []ir.Column) ColumnType {
	switch ex.Op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte,
		token.TokenGt, token.TokenGte, token.TokenAnd, token.TokenOr,
		token.TokenRegex, token.TokenTilde:
		return ColumnType{Type: record.TypeBool, Nullable: true}
	case token.TokenSlash, token.TokenPow:
		return ColumnType{Type: record.TypeFloat, Nullable: true}
	case token.TokenIntDiv:
		return ColumnType{Type: record.TypeInt, Nullable: true}
	case token.TokenCoalesce:
		lt := inferExprColumnType(ex.Left, inputTypes, schema)
		rt := inferExprColumnType(ex.Right, inputTypes, schema)
		return combineColumnTypes(lt, rt)
	case token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenPercent:
		lt := inferExprColumnType(ex.Left, inputTypes, schema)
		rt := inferExprColumnType(ex.Right, inputTypes, schema)
		return combineColumnTypes(lt, rt)
	default:
		return ColumnType{Type: record.TypeNull, Nullable: true}
	}
}

func inferCaseColumnType(ex *ir.Case, inputTypes []ColumnType, schema []ir.Column) ColumnType {
	var acc ColumnType
	for _, br := range ex.Branches {
		vt := inferExprColumnType(br.Value, inputTypes, schema)
		acc = combineColumnTypes(acc, vt)
	}
	if acc.Type.ValidColumnType() {
		acc.Nullable = true
		return acc
	}
	if rt := IRTypeToRecordType(ex.Type); rt.ValidColumnType() {
		return ColumnType{Type: rt, Nullable: true}
	}
	return ColumnType{Type: record.TypeNull, Nullable: true}
}

func inferCallColumnType(ex *ir.Call, inputTypes []ColumnType, schema []ir.Column) ColumnType {
	switch ex.Func {
	case "std.in", "std.eq", "std.ne", "std.gt", "std.lt", "std.gte", "std.lte",
		"std.and", "std.or", "std.not", "std.regex_search",
		"std.text.starts_with", "std.text.contains", "std.text.ends_with":
		return ColumnType{Type: record.TypeBool, Nullable: true}
	case "std.div_i", "std.math.floor", "std.math.ceil", "std.text.length", "std.date.diff":
		return ColumnType{Type: record.TypeInt, Nullable: true}
	case "std.div_f", "std.math.pi", "std.math.exp", "std.math.ln", "std.math.log10",
		"std.math.log", "std.math.sqrt", "std.math.degrees", "std.math.radians",
		"std.math.cos", "std.math.acos", "std.math.sin", "std.math.asin",
		"std.math.tan", "std.math.atan", "std.math.pow", "std.math.round":
		return ColumnType{Type: record.TypeFloat, Nullable: true}
	case "std.text.lower", "std.text.upper", "std.text.ltrim", "std.text.rtrim",
		"std.text.trim", "std.text.extract", "std.text.replace", "std.date.to_text",
		"std.prql.version":
		return ColumnType{Type: record.TypeText, Nullable: true}
	case "std.date.now":
		return ColumnType{Type: record.TypeTimestamp}
	case "std.date.trunc":
		if len(ex.Args) == 2 {
			return inferExprColumnType(ex.Args[1].Value, inputTypes, schema)
		}
		return ColumnType{Type: record.TypeTimestamp, Nullable: true}
	case "std.math.abs", "std.neg":
		if len(ex.Args) == 1 {
			return inferExprColumnType(ex.Args[0].Value, inputTypes, schema)
		}
	case "std.add", "std.sub", "std.mul", "std.mod":
		if len(ex.Args) == 2 {
			return combineColumnTypes(
				inferExprColumnType(ex.Args[0].Value, inputTypes, schema),
				inferExprColumnType(ex.Args[1].Value, inputTypes, schema),
			)
		}
	case "std.coalesce":
		var acc ColumnType
		for _, a := range ex.Args {
			acc = combineColumnTypes(acc, inferExprColumnType(a.Value, inputTypes, schema))
		}
		return acc
	case "std.as":
		if t, ok := resolveAsTargetType(ex); ok {
			return ColumnType{Type: t, Nullable: true}
		}
	case "std.json.get":
		return ColumnType{Type: record.TypeNull, Nullable: true}
	}
	if rt := IRTypeToRecordType(ex.Type); rt.ValidColumnType() {
		return ColumnType{Type: rt, Nullable: true}
	}
	return ColumnType{Type: record.TypeNull, Nullable: true}
}

func resolveAsTargetType(call *ir.Call) (record.Type, bool) {
	if len(call.Args) == 2 {
		switch arg0 := call.Args[0].Value.(type) {
		case *ir.Literal:
			if s, ok := arg0.Value.(string); ok {
				if t, ok := parseCastTargetType(s); ok {
					return t, true
				}
			}
		case *ir.ColumnRef:
			if t, ok := parseCastTargetType(arg0.Name); ok {
				return t, true
			}
		}
	}
	if rt := IRTypeToRecordType(call.Type); rt.ValidColumnType() {
		return rt, true
	}
	return record.TypeNull, false
}
