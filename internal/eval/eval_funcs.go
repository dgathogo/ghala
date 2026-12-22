package eval

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

type regexCache struct {
	mu      sync.Mutex
	entries map[string]*regexp.Regexp
	order   []string
}

func (rc *regexCache) compile(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > MaxRegexPatternBytes {
		return nil, fmt.Errorf(
			"%w: regex pattern length %d exceeds %d bytes",
			ErrInvalidArgument, len(pattern), MaxRegexPatternBytes,
		)
	}
	if !utf8.ValidString(pattern) {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, record.ErrInvalidUTF8)
	}
	if rc == nil {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidArgument, pattern, err)
		}
		return re, nil
	}

	rc.mu.Lock()
	if re, ok := rc.entries[pattern]; ok {
		rc.mu.Unlock()
		return re, nil
	}
	rc.mu.Unlock()

	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidArgument, pattern, err)
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.entries == nil {
		rc.entries = make(map[string]*regexp.Regexp, 16)
	}
	if existing, ok := rc.entries[pattern]; ok {
		return existing, nil
	}
	if len(rc.entries) >= maxRegexCacheEntries && len(rc.order) > 0 {
		evict := rc.order[0]
		rc.order = rc.order[1:]
		delete(rc.entries, evict)
	}
	rc.entries[pattern] = re
	rc.order = append(rc.order, pattern)
	return re, nil
}

func AddInt64(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func subInt64(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, ErrOverflow
	}
	return a - b, nil
}

func mulInt64(a, b int64) (int64, error) {
	if a == 0 || b == 0 {
		return 0, nil
	}
	if (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
		return 0, ErrOverflow
	}
	res := a * b
	if res/b != a {
		return 0, ErrOverflow
	}
	return res, nil
}

func divInt64(a, b int64) (int64, error) {
	if b == 0 {
		return 0, ErrDivisionByZero
	}
	if a == math.MinInt64 && b == -1 {
		return 0, ErrOverflow
	}
	return a / b, nil
}

func modInt64(a, b int64) (int64, error) {
	if b == 0 {
		return 0, ErrDivisionByZero
	}
	if b == -1 {
		return 0, nil
	}
	return a % b, nil
}

func negInt64(a int64) (int64, error) {
	if a == math.MinInt64 {
		return 0, ErrOverflow
	}
	return -a, nil
}

func asNumeric(v record.Value) (i64 int64, f64 float64, isFloat bool, err error) {
	switch v.Type() {
	case record.TypeInt:
		return v.Int64(), float64(v.Int64()), false, nil
	case record.TypeFloat:
		return 0, v.Float64(), true, nil
	default:
		return 0, 0, false, fmt.Errorf("%w: numeric operand required, got %s", record.ErrTypeMismatch, v.Type())
	}
}

func evalUnaryScalar(op token.Type, val record.Value) (record.Value, error) {
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	switch op {
	case token.TokenNot:
		tri, err := ValToTriBool(val)
		if err != nil {
			return record.Value{}, err
		}
		return triBoolToValue(tri.Not()), nil
	case token.TokenMinus:
		if val.IsNull() {
			return record.NullValue(), nil
		}
		switch val.Type() {
		case record.TypeInt:
			neg, err := negInt64(val.Int64())
			if err != nil {
				return record.Value{}, err
			}
			return record.IntValue(neg), nil
		case record.TypeFloat:
			return record.FloatValue(-val.Float64()), nil
		default:
			return record.Value{}, fmt.Errorf(
				"%w: unary '-' requires numeric operand, got %s",
				record.ErrTypeMismatch,
				val.Type(),
			)
		}
	case token.TokenPlus:
		if val.IsNull() {
			return record.NullValue(), nil
		}
		if val.Type() != record.TypeInt && val.Type() != record.TypeFloat {
			return record.Value{}, fmt.Errorf(
				"%w: unary '+' requires numeric operand, got %s",
				record.ErrTypeMismatch,
				val.Type(),
			)
		}
		return val, nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported unary operator %s", ErrUnimplemented, op)
	}
}

func evalArithBinary(op token.Type, left, right record.Value) (record.Value, error) {
	if left.IsToast() || right.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if left.IsNull() {
		if !right.IsNull() && right.Type() != record.TypeInt && right.Type() != record.TypeFloat {
			return record.Value{}, fmt.Errorf(
				"%w: numeric operand required, got %s",
				record.ErrTypeMismatch,
				right.Type(),
			)
		}
		return record.NullValue(), nil
	}
	if right.IsNull() {
		if left.Type() != record.TypeInt && left.Type() != record.TypeFloat {
			return record.Value{}, fmt.Errorf(
				"%w: numeric operand required, got %s",
				record.ErrTypeMismatch,
				left.Type(),
			)
		}
		return record.NullValue(), nil
	}

	li, lf, lFloat, err := asNumeric(left)
	if err != nil {
		return record.Value{}, err
	}
	ri, rf, rFloat, err := asNumeric(right)
	if err != nil {
		return record.Value{}, err
	}

	if op == token.TokenSlash {
		if rf == 0 {
			return record.Value{}, ErrDivisionByZero
		}
		return record.FloatValue(lf / rf), nil
	}
	if op == token.TokenPow {
		return record.FloatValue(math.Pow(lf, rf)), nil
	}
	if op == token.TokenIntDiv {
		if !lFloat && !rFloat {
			q, qerr := divInt64(li, ri)
			if qerr != nil {
				return record.Value{}, qerr
			}
			return record.IntValue(q), nil
		}
		if rf == 0 {
			return record.Value{}, ErrDivisionByZero
		}
		q, qerr := floatToInt64Checked(lf / rf)
		if qerr != nil {
			return record.Value{}, qerr
		}
		return record.IntValue(q), nil
	}
	if lFloat || rFloat {
		switch op {
		case token.TokenPlus:
			return record.FloatValue(lf + rf), nil
		case token.TokenMinus:
			return record.FloatValue(lf - rf), nil
		case token.TokenStar:
			return record.FloatValue(lf * rf), nil
		case token.TokenPercent:
			if rf == 0 {
				return record.Value{}, ErrDivisionByZero
			}
			return record.FloatValue(math.Mod(lf, rf)), nil
		default:
			return record.Value{}, fmt.Errorf("%w: unsupported arithmetic operator %s", ErrUnimplemented, op)
		}
	}

	var out int64
	switch op {
	case token.TokenPlus:
		out, err = AddInt64(li, ri)
	case token.TokenMinus:
		out, err = subInt64(li, ri)
	case token.TokenStar:
		out, err = mulInt64(li, ri)
	case token.TokenPercent:
		out, err = modInt64(li, ri)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported arithmetic operator %s", ErrUnimplemented, op)
	}
	if err != nil {
		return record.Value{}, err
	}
	return record.IntValue(out), nil
}

func unboxDynamicJSONScalar(v record.Value) (record.Value, error) {
	if v.IsNull() || v.Type() != record.TypeJSON {
		return v, nil
	}
	return jsonbElemToValue(v.Bytes())
}

func dynamicCrossTypeResult(op token.Type) (record.Value, error) {
	switch op {
	case token.TokenEq:
		return record.BoolValue(false), nil
	case token.TokenNeq:
		return record.BoolValue(true), nil
	case token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return record.NullValue(), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported comparison %s", ErrUnimplemented, op)
	}
}

func evalCompareBinary(
	op token.Type,
	left, right record.Value,
	opts valcmp.CompareOptions,
	dynamicCompare bool,
) (record.Value, error) {
	if dynamicCompare {
		var err error
		left, err = unboxDynamicJSONScalar(left)
		if err != nil {
			return record.Value{}, err
		}
		right, err = unboxDynamicJSONScalar(right)
		if err != nil {
			return record.Value{}, err
		}
	}
	if op == token.TokenEq || op == token.TokenNeq {
		tri, err := valcmp.Equal3VL(left, right, opts)
		if err != nil {
			if dynamicCompare && errors.Is(err, record.ErrTypeMismatch) {
				return dynamicCrossTypeResult(op)
			}
			return record.Value{}, err
		}
		if op == token.TokenNeq {
			tri = tri.Not()
		}
		return triBoolToValue(tri), nil
	}
	tri, cmpRes, err := valcmp.Compare3VL(left, right, opts)
	if err != nil {
		if dynamicCompare && errors.Is(err, record.ErrTypeMismatch) {
			return dynamicCrossTypeResult(op)
		}
		return record.Value{}, err
	}
	if tri == valcmp.TriUnknown {
		return record.NullValue(), nil
	}
	switch op {
	case token.TokenLt:
		return record.BoolValue(cmpRes < 0), nil
	case token.TokenLte:
		return record.BoolValue(cmpRes <= 0), nil
	case token.TokenGt:
		return record.BoolValue(cmpRes > 0), nil
	case token.TokenGte:
		return record.BoolValue(cmpRes >= 0), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported comparison %s", ErrUnimplemented, op)
	}
}

func ValToTriBool(v record.Value) (valcmp.TriBool, error) {
	if v.IsToast() {
		return valcmp.TriUnknown, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if v.IsNull() {
		return valcmp.TriUnknown, nil
	}
	if v.Type() != record.TypeBool {
		return valcmp.TriUnknown, fmt.Errorf("%w: expected bool, got %s", record.ErrTypeMismatch, v.Type())
	}
	if v.Bool() {
		return valcmp.TriTrue, nil
	}
	return valcmp.TriFalse, nil
}

func triBoolToValue(t valcmp.TriBool) record.Value {
	v, ok := t.Bool()
	if !ok {
		return record.NullValue()
	}
	return record.BoolValue(v)
}

func evalMatchBinary(op token.Type, left, right record.Value, rc *regexCache) (record.Value, error) {
	if left.IsToast() || right.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if left.IsNull() {
		if !right.IsNull() && right.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: text match requires text, got %s",
				record.ErrTypeMismatch,
				right.Type(),
			)
		}
		return record.NullValue(), nil
	}
	if right.IsNull() {
		if left.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: text match requires text, got %s",
				record.ErrTypeMismatch,
				left.Type(),
			)
		}
		return record.NullValue(), nil
	}
	if left.Type() != record.TypeText || right.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf(
			"%w: text match requires text operands, got %s and %s",
			record.ErrTypeMismatch, left.Type(), right.Type(),
		)
	}
	lStr, rStr := left.Text(), right.Text()
	if !utf8.ValidString(lStr) || !utf8.ValidString(rStr) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	if op == token.TokenTilde {
		return record.BoolValue(strings.Contains(lStr, rStr)), nil
	}
	re, err := rc.compile(rStr)
	if err != nil {
		return record.Value{}, err
	}
	return record.BoolValue(re.MatchString(lStr)), nil
}

var mathUnaryFuncs = map[string]func(float64) float64{
	"std.math.exp":     math.Exp,
	"std.math.ln":      math.Log,
	"std.math.log10":   math.Log10,
	"std.math.sqrt":    math.Sqrt,
	"std.math.degrees": func(r float64) float64 { return r * (180.0 / math.Pi) },
	"std.math.radians": func(d float64) float64 { return d * (math.Pi / 180.0) },
	"std.math.cos":     math.Cos,
	"std.math.acos":    math.Acos,
	"std.math.sin":     math.Sin,
	"std.math.asin":    math.Asin,
	"std.math.tan":     math.Tan,
	"std.math.atan":    math.Atan,
}

var textUnaryFuncs = map[string]func(string) string{
	"std.text.lower": strings.ToLower,
	"std.text.upper": strings.ToUpper,
	"std.text.ltrim": func(s string) string { return strings.TrimLeftFunc(s, unicode.IsSpace) },
	"std.text.rtrim": func(s string) string { return strings.TrimRightFunc(s, unicode.IsSpace) },
	"std.text.trim":  strings.TrimSpace,
}

var textPredFuncs = map[string]func(s, sub string) bool{
	"std.text.starts_with": strings.HasPrefix,
	"std.text.contains":    strings.Contains,
	"std.text.ends_with":   strings.HasSuffix,
}

func mathRound(digits int64, val float64) float64 {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return val
	}
	if digits == 0 {
		return math.Round(val)
	}
	if digits > 308 {
		return val
	}
	if digits < -308 {
		return 0
	}
	if digits > 0 {
		scale := math.Pow10(int(digits))
		scaled := val * scale
		if math.IsInf(scale, 0) || math.IsInf(scaled, 0) {
			return val
		}
		return math.Round(scaled) / scale
	}
	scale := math.Pow10(int(-digits))
	if math.IsInf(scale, 0) {
		return 0
	}
	return math.Round(val/scale) * scale
}

func textExtract(offset, length int64, s string) (string, error) {
	if length < 0 {
		return "", fmt.Errorf("%w: text.extract length %d must be non-negative", ErrInvalidArgument, length)
	}
	if length == 0 || len(s) == 0 {
		return "", nil
	}
	var startRune, endRune int64
	if offset <= 0 {
		// Negative or zero 1-based start clamps at rune 0 with reduced length:
		// endRune = (offset - 1) + length, checked against underflow/overflow.
		if offset <= 1-length {
			return "", nil
		}
		startRune = 0
		endRune = length - (1 - offset)
	} else {
		startRune = offset - 1
		if length > math.MaxInt64-startRune {
			endRune = math.MaxInt64
		} else {
			endRune = startRune + length
		}
	}
	if endRune <= startRune {
		return "", nil
	}

	runeIdx := int64(0)
	startByte := -1
	endByte := len(s)
	for bytePos := range s {
		if runeIdx == startRune {
			startByte = bytePos
		}
		if runeIdx == endRune {
			endByte = bytePos
			break
		}
		runeIdx++
	}
	if startByte < 0 {
		return "", nil
	}
	return s[startByte:endByte], nil
}

func normalizeTemporalUnit(unit string) string {
	u := strings.ToLower(strings.TrimSpace(unit))
	return strings.TrimSuffix(u, "s")
}

func valueToUTCTime(v record.Value) (time.Time, bool, error) {
	switch v.Type() {
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		return time.Unix(sec, int64(nsec)).UTC(), false, nil
	case record.TypeDate:
		return time.Unix(int64(v.DateDays())*record.SecondsPerDay, 0).UTC(), true, nil
	default:
		return time.Time{}, false, fmt.Errorf("%w: temporal type expected, got %s", record.ErrTypeMismatch, v.Type())
	}
}

func dateTrunc(unit string, v record.Value) (record.Value, error) {
	if v.IsNull() {
		return record.NullValue(), nil
	}
	t, isDate, err := valueToUTCTime(v)
	if err != nil {
		return record.Value{}, err
	}
	u := normalizeTemporalUnit(unit)
	if isDate {
		switch u {
		case "hour", "minute", "second", "millisecond", "microsecond":
			return v, nil
		}
	}
	var tr time.Time
	switch u {
	case "microsecond":
		tr = time.Date(
			t.Year(),
			t.Month(),
			t.Day(),
			t.Hour(),
			t.Minute(),
			t.Second(),
			(t.Nanosecond()/1000)*1000,
			time.UTC,
		)
	case "millisecond":
		tr = time.Date(
			t.Year(),
			t.Month(),
			t.Day(),
			t.Hour(),
			t.Minute(),
			t.Second(),
			(t.Nanosecond()/1_000_000)*1_000_000,
			time.UTC,
		)
	case "second":
		tr = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	case "minute":
		tr = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	case "hour":
		tr = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	case "day":
		tr = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case "week":
		offset := (int(t.Weekday()) + 6) % 7
		tr = time.Date(t.Year(), t.Month(), t.Day()-offset, 0, 0, 0, 0, time.UTC)
	case "month":
		tr = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	case "quarter":
		qm := ((int(t.Month())-1)/3)*3 + 1
		tr = time.Date(t.Year(), time.Month(qm), 1, 0, 0, 0, 0, time.UTC)
	case "year":
		tr = time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported date.trunc unit %q", ErrInvalidArgument, unit)
	}
	if isDate {
		days := record.FloorDivInt64(tr.Unix(), record.SecondsPerDay)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	return record.TimestampValue(tr.Unix(), uint32(tr.Nanosecond()))
}

func dateDiff(unit string, startVal, endVal record.Value) (record.Value, error) {
	if startVal.IsNull() || endVal.IsNull() {
		return record.NullValue(), nil
	}
	u := normalizeTemporalUnit(unit)
	if startVal.Type() == record.TypeTime && endVal.Type() == record.TypeTime {
		return timeDiff(u, startVal.TimeNanos(), endVal.TimeNanos())
	}
	st, _, err := valueToUTCTime(startVal)
	if err != nil {
		return record.Value{}, err
	}
	et, _, err := valueToUTCTime(endVal)
	if err != nil {
		return record.Value{}, err
	}
	switch u {
	case "year":
		return record.IntValue(int64(et.Year() - st.Year())), nil
	case "quarter":
		sq := int64(st.Year())*4 + int64((int(st.Month())-1)/3)
		eq := int64(et.Year())*4 + int64((int(et.Month())-1)/3)
		return record.IntValue(eq - sq), nil
	case "month":
		sm := int64(st.Year())*12 + int64(st.Month())
		em := int64(et.Year())*12 + int64(et.Month())
		return record.IntValue(em - sm), nil
	case "week":
		sOff := (int(st.Weekday()) + 6) % 7
		eOff := (int(et.Weekday()) + 6) % 7
		sWeek := time.Date(st.Year(), st.Month(), st.Day()-sOff, 0, 0, 0, 0, time.UTC)
		eWeek := time.Date(et.Year(), et.Month(), et.Day()-eOff, 0, 0, 0, 0, time.UTC)
		return subInt64Val(
			record.FloorDivInt64(eWeek.Unix(), 7*record.SecondsPerDay),
			record.FloorDivInt64(sWeek.Unix(), 7*record.SecondsPerDay),
		)
	case "day":
		return subInt64Val(
			record.FloorDivInt64(et.Unix(), record.SecondsPerDay),
			record.FloorDivInt64(st.Unix(), record.SecondsPerDay),
		)
	case "hour":
		return subInt64Val(record.FloorDivInt64(et.Unix(), 3600), record.FloorDivInt64(st.Unix(), 3600))
	case "minute":
		return subInt64Val(record.FloorDivInt64(et.Unix(), 60), record.FloorDivInt64(st.Unix(), 60))
	case "second":
		return subInt64Val(et.Unix(), st.Unix())
	case "millisecond":
		dSec, err := subInt64(et.Unix(), st.Unix())
		if err != nil {
			return record.Value{}, err
		}
		ms, err := mulInt64(dSec, 1000)
		if err != nil {
			return record.Value{}, err
		}
		return addInt64Val(ms, int64(et.Nanosecond()/1_000_000)-int64(st.Nanosecond()/1_000_000))
	case "microsecond":
		dSec, err := subInt64(et.Unix(), st.Unix())
		if err != nil {
			return record.Value{}, err
		}
		us, err := mulInt64(dSec, 1_000_000)
		if err != nil {
			return record.Value{}, err
		}
		return addInt64Val(us, int64(et.Nanosecond()/1000)-int64(st.Nanosecond()/1000))
	case "nanosecond":
		dSec, err := subInt64(et.Unix(), st.Unix())
		if err != nil {
			return record.Value{}, err
		}
		ns, err := mulInt64(dSec, record.NanosPerSecond)
		if err != nil {
			return record.Value{}, err
		}
		return addInt64Val(ns, int64(et.Nanosecond())-int64(st.Nanosecond()))
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported date.diff unit %q", ErrInvalidArgument, unit)
	}
}

func subInt64Val(a, b int64) (record.Value, error) {
	res, err := subInt64(a, b)
	if err != nil {
		return record.Value{}, err
	}
	return record.IntValue(res), nil
}

func addInt64Val(a, b int64) (record.Value, error) {
	res, err := AddInt64(a, b)
	if err != nil {
		return record.Value{}, err
	}
	return record.IntValue(res), nil
}

func timeDiff(u string, sNanos, eNanos int64) (record.Value, error) {
	switch u {
	case "hour":
		return record.IntValue(eNanos/record.NanosPerHour - sNanos/record.NanosPerHour), nil
	case "minute":
		return record.IntValue(eNanos/record.NanosPerMinute - sNanos/record.NanosPerMinute), nil
	case "second":
		return record.IntValue(eNanos/record.NanosPerSecond - sNanos/record.NanosPerSecond), nil
	case "millisecond":
		return record.IntValue(eNanos/record.NanosPerMillisecond - sNanos/record.NanosPerMillisecond), nil
	case "microsecond":
		return record.IntValue(eNanos/record.NanosPerMicrosecond - sNanos/record.NanosPerMicrosecond), nil
	case "nanosecond":
		return record.IntValue(eNanos - sNanos), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported time diff unit %q", ErrInvalidArgument, u)
	}
}

func dateToText(format string, val record.Value) (record.Value, error) {
	if !utf8.ValidString(format) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	if val.IsNull() {
		return record.NullValue(), nil
	}
	var t time.Time
	switch val.Type() {
	case record.TypeTimestamp, record.TypeDate:
		var err error
		t, _, err = valueToUTCTime(val)
		if err != nil {
			return record.Value{}, err
		}
	case record.TypeTime:
		nanos := val.TimeNanos()
		h := int(nanos / record.NanosPerHour)
		rem := nanos % record.NanosPerHour
		m := int(rem / record.NanosPerMinute)
		rem %= record.NanosPerMinute
		s := int(rem / record.NanosPerSecond)
		ns := int(rem % record.NanosPerSecond)
		t = time.Date(1970, 1, 1, h, m, s, ns, time.UTC)
	default:
		return record.Value{}, fmt.Errorf(
			"%w: date.to_text requires temporal value, got %s",
			record.ErrTypeMismatch,
			val.Type(),
		)
	}

	var b strings.Builder
	b.Grow(len(format) + 8)
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			b.WriteByte(format[i])
			continue
		}
		if i+1 >= len(format) {
			return record.Value{}, fmt.Errorf("%w: trailing '%%' in date format %q", ErrInvalidArgument, format)
		}
		i++
		if format[i] == '-' {
			if i+1 >= len(format) {
				return record.Value{}, fmt.Errorf("%w: trailing '%%-' in date format %q", ErrInvalidArgument, format)
			}
			i++
			switch format[i] {
			case 'm':
				fmt.Fprintf(&b, "%d", int(t.Month()))
			case 'd':
				fmt.Fprintf(&b, "%d", t.Day())
			case 'H':
				fmt.Fprintf(&b, "%d", t.Hour())
			default:
				return record.Value{}, fmt.Errorf(
					"%w: unsupported format specifier %%-%c",
					ErrInvalidArgument,
					format[i],
				)
			}
			continue
		}
		if err := writeDateSpecifier(&b, format[i], t); err != nil {
			return record.Value{}, err
		}
	}
	return record.TextValue(b.String()), nil
}

func writeDateSpecifier(b *strings.Builder, spec byte, t time.Time) error {
	h12 := t.Hour() % 12
	if h12 == 0 {
		h12 = 12
	}
	ampm := "AM"
	if t.Hour() >= 12 {
		ampm = "PM"
	}
	switch spec {
	case 'Y':
		fmt.Fprintf(b, "%04d", t.Year())
	case 'y':
		y := t.Year() % 100
		if y < 0 {
			y += 100
		}
		fmt.Fprintf(b, "%02d", y)
	case 'm':
		fmt.Fprintf(b, "%02d", int(t.Month()))
	case 'b':
		b.WriteString(shortMonthNames[int(t.Month())-1])
	case 'B':
		b.WriteString(fullMonthNames[int(t.Month())-1])
	case 'd':
		fmt.Fprintf(b, "%02d", t.Day())
	case 'a':
		b.WriteString(shortWeekdayNames[int(t.Weekday())])
	case 'A':
		b.WriteString(fullWeekdayNames[int(t.Weekday())])
	case 'D', 'x':
		fmt.Fprintf(b, "%02d/%02d/%02d", int(t.Month()), t.Day(), ((t.Year()%100)+100)%100)
	case 'F':
		fmt.Fprintf(b, "%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
	case 'H':
		fmt.Fprintf(b, "%02d", t.Hour())
	case 'I':
		fmt.Fprintf(b, "%02d", h12)
	case 'p':
		b.WriteString(ampm)
	case 'M':
		fmt.Fprintf(b, "%02d", t.Minute())
	case 'S':
		fmt.Fprintf(b, "%02d", t.Second())
	case 'f':
		fmt.Fprintf(b, "%06d", t.Nanosecond()/1000)
	case 'R':
		fmt.Fprintf(b, "%02d:%02d", t.Hour(), t.Minute())
	case 'T', 'X':
		fmt.Fprintf(b, "%02d:%02d:%02d", t.Hour(), t.Minute(), t.Second())
	case 'r':
		fmt.Fprintf(b, "%02d:%02d:%02d %s", h12, t.Minute(), t.Second(), ampm)
	case '+':
		b.WriteString(t.Format("2006-01-02T15:04:05.000000Z"))
	case 't':
		b.WriteByte('\t')
	case 'n':
		b.WriteByte('\n')
	case '%':
		b.WriteByte('%')
	default:
		return fmt.Errorf("%w: unsupported format specifier %%%c", ErrInvalidArgument, spec)
	}
	return nil
}

func jsonGet(path string, doc record.Value) (record.Value, error) {
	bin, done, err := jsonGetDocBytes(doc)
	if done || err != nil {
		return record.NullValue(), err
	}
	rawElem, err := jsonb.GetPath(bin, path)
	if err != nil {
		return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if len(rawElem) == 0 {
		return record.NullValue(), nil
	}
	return jsonbElemToValue(rawElem)
}

func jsonGetCompiled(cp jsonb.CompiledPath, cpErr error, doc record.Value) (record.Value, error) {
	bin, done, err := jsonGetDocBytes(doc)
	if done || err != nil {
		return record.NullValue(), err
	}
	if cpErr != nil {
		return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, cpErr)
	}
	rawElem, err := jsonb.GetCompiledPath(bin, cp)
	if err != nil {
		return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if len(rawElem) == 0 {
		return record.NullValue(), nil
	}
	return jsonbElemToValue(rawElem)
}

func jsonGetDocBytes(doc record.Value) ([]byte, bool, error) {
	if doc.IsToast() {
		return nil, false, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if doc.IsNull() {
		return nil, true, nil
	}
	switch doc.Type() {
	case record.TypeJSON:
		return doc.Bytes(), false, nil
	case record.TypeText:
		bin, err := jsonb.Encode([]byte(doc.Text()))
		if err != nil {
			return nil, false, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		return bin, false, nil
	default:
		return nil, false, fmt.Errorf(
			"%w: json.get requires json or text, got %s",
			record.ErrTypeMismatch,
			doc.Type(),
		)
	}
}

func decodeJSONBInt64(bin []byte) (int64, error) {
	if len(bin) != 9 || jsonb.Type(bin[0]) != jsonb.TypeInt64 {
		return 0, record.ErrInvalidJSONB
	}
	return int64(binary.LittleEndian.Uint64(bin[1:9])), nil
}

func decodeJSONBFloat64(bin []byte) (float64, error) {
	if len(bin) != 9 || jsonb.Type(bin[0]) != jsonb.TypeNumber {
		return 0, record.ErrInvalidJSONB
	}
	f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, record.ErrInvalidJSONB
	}
	return f, nil
}

func decodeJSONBStringBytes(bin []byte) ([]byte, error) {
	if len(bin) < 5 || jsonb.Type(bin[0]) != jsonb.TypeString {
		return nil, record.ErrInvalidJSONB
	}
	ulen := uint64(binary.LittleEndian.Uint32(bin[1:5]))
	if ulen > uint64(jsonb.MaxVarLength) || uint64(len(bin)-5) != ulen {
		return nil, record.ErrInvalidJSONB
	}
	s := bin[5:]
	if !utf8.Valid(s) {
		return nil, record.ErrInvalidUTF8
	}
	return s, nil
}

func jsonbElemToValue(bin []byte) (record.Value, error) {
	if len(bin) == 0 {
		return record.NullValue(), nil
	}
	switch jsonb.Type(bin[0]) {
	case jsonb.TypeNull:
		if len(bin) != 1 {
			return record.Value{}, record.ErrInvalidJSONB
		}
		return record.NullValue(), nil
	case jsonb.TypeTrue:
		if len(bin) != 1 {
			return record.Value{}, record.ErrInvalidJSONB
		}
		return record.BoolValue(true), nil
	case jsonb.TypeFalse:
		if len(bin) != 1 {
			return record.Value{}, record.ErrInvalidJSONB
		}
		return record.BoolValue(false), nil
	case jsonb.TypeInt64:
		iv, err := decodeJSONBInt64(bin)
		if err != nil {
			return record.Value{}, err
		}
		return record.IntValue(iv), nil
	case jsonb.TypeNumber:
		f, err := decodeJSONBFloat64(bin)
		if err != nil {
			return record.Value{}, err
		}
		return record.FloatValue(f), nil
	case jsonb.TypeString:
		s, err := decodeJSONBStringBytes(bin)
		if err != nil {
			return record.Value{}, err
		}
		return record.TextValue(string(s)), nil
	case jsonb.TypeArray, jsonb.TypeObject:
		return record.JSONBValue(bin)
	default:
		return record.Value{}, record.ErrInvalidJSONB
	}
}

func validateJSONB(bin []byte) error {
	err := jsonb.Validate(bin)
	if err == nil {
		return nil
	}
	if errors.Is(err, jsonb.ErrVarLengthTooLarge) {
		return record.ErrValueTooLarge
	}
	if errors.Is(err, jsonb.ErrInvalidUTF8) {
		return fmt.Errorf("%w: %w", record.ErrInvalidJSONB, record.ErrInvalidUTF8)
	}
	return record.ErrInvalidJSONB
}

func encodeJSONBStringDirect(s string) ([]byte, error) {
	if !utf8.ValidString(s) {
		return nil, record.ErrInvalidUTF8
	}
	if len(s) > jsonb.MaxVarLength {
		return nil, record.ErrValueTooLarge
	}
	out := make([]byte, 5+len(s))
	out[0] = byte(jsonb.TypeString)
	binary.LittleEndian.PutUint32(out[1:5], uint32(len(s)))
	copy(out[5:], s)
	return out, nil
}

func ValueToJSONBBytes(v record.Value) ([]byte, error) {
	if v.IsToast() {
		return nil, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if v.IsNull() {
		return []byte{byte(jsonb.TypeNull)}, nil
	}
	switch v.Type() {
	case record.TypeJSON:
		return slices.Clone(v.Bytes()), nil
	case record.TypeText:
		return encodeJSONBStringDirect(v.Text())
	case record.TypeBool:
		if v.Bool() {
			return []byte{byte(jsonb.TypeTrue)}, nil
		}
		return []byte{byte(jsonb.TypeFalse)}, nil
	case record.TypeInt:
		out := make([]byte, 9)
		out[0] = byte(jsonb.TypeInt64)
		binary.LittleEndian.PutUint64(out[1:9], uint64(v.Int64()))
		return out, nil
	case record.TypeFloat:
		f := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: cannot encode non-finite float as JSON", record.ErrValueOutOfRange)
		}
		out := make([]byte, 9)
		out[0] = byte(jsonb.TypeNumber)
		binary.LittleEndian.PutUint64(out[1:9], math.Float64bits(f))
		return out, nil
	default:
		s, err := formatValueText(v)
		if err != nil {
			return nil, err
		}
		return encodeJSONBStringDirect(s)
	}
}
