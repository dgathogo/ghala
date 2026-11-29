package exec

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// evalIn implements PRQL's `in`: `in collection value` (the piped form
// `value | in collection` appends the value last). The collection is an array or
// a range; a NULL value is never a member.
func evalIn(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("'in' expects 2 arguments, got %d", len(c.Args))
	}
	coll, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	val, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(val) || isNullValue(coll) {
		return false, nil
	}
	switch col := coll.(type) {
	case []any:
		for _, item := range col {
			if valuesEqual(item, val) {
				return true, nil
			}
		}
		return false, nil
	case *RangeValue:
		return col.Contains(val), nil
	default:
		return nil, fmt.Errorf("'in' expects an array or range, got %T", coll)
	}
}

// evalFString concatenates an f-string's literal and interpolated parts. A NULL
// interpolation propagates, yielding NULL, matching SQL string concatenation.
func evalFString(f *prql.FString, ctx *EvalContext) (any, error) {
	var b strings.Builder
	for _, p := range f.Parts {
		if p.Expr == nil {
			b.WriteString(p.Text)
			continue
		}
		v, err := Eval(p.Expr, ctx)
		if err != nil {
			return nil, err
		}
		if isNullValue(v) {
			return nil, nil
		}
		b.WriteString(stringify(v))
	}
	return b.String(), nil
}

// stringify renders a non-null scalar as text for f-string interpolation.
func stringify(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// isContainer reports whether v is an array or tuple value, which support
// equality but not ordering.
func isContainer(v any) bool {
	switch v.(type) {
	case []any, *TupleValue:
		return true
	default:
		return false
	}
}

// ValuesEqual compares two values for equality, recursing into arrays and
// tuples. Scalars fall back to CompareValues.
func ValuesEqual(a, b any) bool {
	return valuesEqual(a, b)
}

// valuesEqual compares two values for equality, recursing into arrays and
// tuples. Scalars fall back to CompareValues.
func valuesEqual(a, b any) bool {
	switch av := a.(type) {
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !valuesEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case *TupleValue:
		bv, ok := b.(*TupleValue)
		if !ok || len(av.Fields) != len(bv.Fields) {
			return false
		}
		for i := range av.Fields {
			if av.Fields[i].Name != bv.Fields[i].Name ||
				!valuesEqual(av.Fields[i].Value, bv.Fields[i].Value) {
				return false
			}
		}
		return true
	default:
		return CompareValues(a, b) == 0
	}
}

// resolveColumnRef reads a resolved column reference from a tuple: the value at
// Index, then a path of durable field IDs into nested composite values. A NULL
// parent or a missing leaf yields nil.
func resolveColumnRef(ref *prql.ColumnRef, tup *Tuple) (any, error) {
	return resolveColumnRefAt(ref, tup, 0)
}

// resolveColumnRefAt is resolveColumnRef with a frame offset: the reference's
// index is read relative to offset, so an expression resolved against a wider
// frame can be evaluated against one side's narrower tuple.
func resolveColumnRefAt(ref *prql.ColumnRef, tup *Tuple, offset int) (any, error) {
	if tup == nil {
		return nil, errors.New("cannot evaluate a column reference without an active tuple")
	}
	idx := ref.Index - offset
	if idx < 0 || idx >= len(tup.Values) {
		return nil, nil
	}
	val := tup.Values[idx]
	for _, fid := range ref.Path {
		cv, ok := val.(*composite.Record)
		if !ok || cv == nil || cv.Null {
			return nil, nil
		}
		val = cv.Fields[catalog.FieldID(fid)]
	}
	return val, nil
}

func evalUnary(op token.Type, val any) (any, error) {
	switch op {
	case token.TokenMinus:
		if isNullValue(val) {
			return nil, nil
		}
		switch v := val.(type) {
		case int64:
			return -v, nil
		case float64:
			return -v, nil
		default:
			return nil, fmt.Errorf("cannot apply '-' to %T", val)
		}
	case token.TokenNot:
		if val == nil {
			// NOT unknown is unknown (SQL three-valued logic).
			return nil, nil
		}
		b, ok := val.(bool)
		if !ok {
			return nil, fmt.Errorf("cannot apply 'not' to %T", val)
		}
		return !b, nil
	default:
		return nil, fmt.Errorf("unknown unary operator %v", op)
	}
}

// evalAnd implements SQL three-valued AND: false dominates, true && unknown is
// unknown, and unknown && unknown is unknown. A non-nil non-boolean operand is
// a type error.
func evalAnd(left, right any) (any, error) {
	lb, lok := left.(bool)
	rb, rok := right.(bool)
	if left != nil && !lok {
		return nil, fmt.Errorf("cannot evaluate 'and' on %T and %T", left, right)
	}
	if right != nil && !rok {
		return nil, fmt.Errorf("cannot evaluate 'and' on %T and %T", left, right)
	}
	if (lok && !lb) || (rok && !rb) {
		return false, nil
	}
	if lok && rok {
		return true, nil
	}
	return nil, nil
}

// evalOr implements SQL three-valued OR: true dominates, false || unknown is
// unknown, and unknown || unknown is unknown. A non-nil non-boolean operand is
// a type error.
func evalOr(left, right any) (any, error) {
	lb, lok := left.(bool)
	rb, rok := right.(bool)
	if left != nil && !lok {
		return nil, fmt.Errorf("cannot evaluate 'or' on %T and %T", left, right)
	}
	if right != nil && !rok {
		return nil, fmt.Errorf("cannot evaluate 'or' on %T and %T", left, right)
	}
	if (lok && lb) || (rok && rb) {
		return true, nil
	}
	if lok && rok {
		return false, nil
	}
	return nil, nil
}

func evalBinary(op token.Type, left, right any) (any, error) {
	// Coalesce is type-agnostic and short-circuits on null, so it is handled
	// before the composite comparison below.
	if op == token.TokenCoalesce {
		if isNullValue(left) {
			return right, nil
		}
		return left, nil
	}

	// Arrays and tuples support equality only; NULL propagates per SQL 3VL.
	if isContainer(left) || isContainer(right) {
		switch op {
		case token.TokenEq:
			if isNullValue(left) || isNullValue(right) {
				return nil, nil
			}
			return valuesEqual(left, right), nil
		case token.TokenNeq:
			if isNullValue(left) || isNullValue(right) {
				return nil, nil
			}
			return !valuesEqual(left, right), nil
		default:
			return nil, fmt.Errorf(
				"%w: arrays and tuples do not support ordering operators",
				ErrTypeMismatch,
			)
		}
	}

	// Composite values support equality only. A NULL operand yields unknown
	// (SQL semantics), matching how PRQL compiles column comparisons.
	lc, lIsComp := left.(*composite.Record)
	rc, rIsComp := right.(*composite.Record)
	if lIsComp || rIsComp {
		switch op {
		case token.TokenEq:
			cmp, unknown := CompareComposites(lc, rc)
			if unknown {
				return nil, nil
			}
			return cmp == 0, nil
		case token.TokenNeq:
			cmp, unknown := CompareComposites(lc, rc)
			if unknown {
				return nil, nil
			}
			return cmp != 0, nil
		default:
			return nil, fmt.Errorf(
				"%w: composite types do not support ordering operators",
				ErrTypeMismatch,
			)
		}
	}

	// A comparison with a NULL operand is unknown (SQL semantics). PRQL's
	// value semantics for `null` are applied earlier, in sema, which rewrites
	// literal-null equality to a constant or a nullness test. Every comparison
	// that reaches here is therefore a column/parameter comparison, which PRQL
	// leaves to the database.
	switch op {
	case token.TokenEq,
		token.TokenNeq,
		token.TokenLt,
		token.TokenLte,
		token.TokenGt,
		token.TokenGte,
		token.TokenTilde,
		token.TokenRegex:
		if left == nil || right == nil {
			return nil, nil
		}
	}

	// The operands must be in the same type family. sema enforces this for the
	// query language; this is the runtime safety net for a value it cannot type,
	// such as a bound parameter whose value does not match its declared type.
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		if !sameValueFamily(left, right) {
			return nil, fmt.Errorf("%w: cannot compare %T with %T", ErrTypeMismatch, left, right)
		}
	}

	switch op {
	case token.TokenEq:
		return CompareValues(left, right) == 0, nil
	case token.TokenNeq:
		return CompareValues(left, right) != 0, nil
	case token.TokenLt:
		return CompareValues(left, right) < 0, nil
	case token.TokenLte:
		return CompareValues(left, right) <= 0, nil
	case token.TokenGt:
		return CompareValues(left, right) > 0, nil
	case token.TokenGte:
		return CompareValues(left, right) >= 0, nil
	case token.TokenAnd:
		return evalAnd(left, right)
	case token.TokenOr:
		return evalOr(left, right)
	case token.TokenPlus:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a + b },
			func(a, b int64) int64 { return a + b },
		)
	case token.TokenMinus:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a - b },
			func(a, b int64) int64 { return a - b },
		)
	case token.TokenStar:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a * b },
			func(a, b int64) int64 { return a * b },
		)
	case token.TokenSlash:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a / b },
			func(a, b int64) int64 {
				if b == 0 {
					return 0
				}
				return a / b
			},
		)
	case token.TokenPercent:
		return evalMath(left, right, math.Mod, func(a, b int64) int64 {
			if b == 0 {
				return 0
			}
			return a % b
		})
	case token.TokenIntDiv:
		return evalMath(left, right, func(a, b float64) float64 {
			if b == 0 {
				return 0
			}
			return math.Trunc(a / b)
		}, func(a, b int64) int64 {
			if b == 0 {
				return 0
			}
			return a / b
		})
	case token.TokenPow:
		return evalMath(left, right, math.Pow, intPow)
	case token.TokenRegex:
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return nil, fmt.Errorf("cannot apply '~=' to %T and %T", left, right)
		}
		re, err := compileCachedRegex(rs)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", rs, err)
		}
		return re.MatchString(ls), nil
	case token.TokenTilde:
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return nil, fmt.Errorf("cannot apply '~' to %T and %T", left, right)
		}
		return containsFoldAnyCase(ls, rs), nil
	default:
		return nil, fmt.Errorf("unsupported binary operator %v", op)
	}
}

// valueFamily groups runtime values by the type family a comparison is defined
// within. int and float are one numeric family; every other family is a single
// runtime type. A composite or container is handled before a scalar comparison
// reaches this, so it falls into familyOther.
type valueFamily int

const (
	familyOther valueFamily = iota
	familyNumeric
	familyText
	familyBool
	familyBytes
	familyTemporal
	familyTimeOfDay
	familyEnum
)

// familyOf returns the comparison family of a runtime value.
func familyOf(v any) valueFamily {
	switch v.(type) {
	case int64, int, int32, float64, float32:
		return familyNumeric
	case string:
		return familyText
	case bool:
		return familyBool
	case []byte:
		return familyBytes
	case encoding.TimestampTZ, encoding.Date, time.Time:
		return familyTemporal
	case encoding.TimeOfDay:
		return familyTimeOfDay
	case encoding.EnumValue:
		return familyEnum
	default:
		return familyOther
	}
}

// sameValueFamily reports whether two non-null values may be compared: they must
// be in the same type family.
func sameValueFamily(a, b any) bool {
	return familyOf(a) == familyOf(b)
}

// compileCachedRegex compiles and caches regex patterns up to a bounded size
// so per-row `~=` evaluations do not recompile the same pattern on every row.
var regexCache = struct {
	mu      sync.RWMutex
	entries map[string]*regexp.Regexp
}{entries: make(map[string]*regexp.Regexp)}

func compileCachedRegex(pattern string) (*regexp.Regexp, error) {
	regexCache.mu.RLock()
	re, ok := regexCache.entries[pattern]
	regexCache.mu.RUnlock()
	if ok {
		return re, nil
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	regexCache.mu.Lock()
	if len(regexCache.entries) >= 256 {
		clear(regexCache.entries)
	}
	regexCache.entries[pattern] = compiled
	regexCache.mu.Unlock()
	return compiled, nil
}

// isNullValue reports whether v is SQL NULL: a nil value or a null composite.
func isNullValue(v any) bool {
	if v == nil {
		return true
	}
	if cv, ok := v.(*composite.Record); ok {
		return cv == nil || cv.Null
	}
	return false
}

// intPow raises base to a non-negative integer exponent, wrapping on overflow.
func intPow(base, exp int64) int64 {
	if exp < 0 {
		return 0
	}
	result := int64(1)
	for exp > 0 {
		if exp&1 == 1 {
			result *= base
		}
		base *= base
		exp >>= 1
	}
	return result
}

func evalMath(
	left, right any,
	fOp func(float64, float64) float64,
	iOp func(int64, int64) int64,
) (any, error) {
	if isNullValue(left) || isNullValue(right) {
		return nil, nil
	}
	li, lok := toInt64(left)
	ri, rok := toInt64(right)
	if lok && rok {
		return iOp(li, ri), nil
	}

	lf, lok2 := toFloat64(left)
	rf, rok2 := toFloat64(right)
	if lok2 && rok2 {
		return fOp(lf, rf), nil
	}

	return nil, fmt.Errorf("cannot perform math operation on %T and %T", left, right)
}

func toInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case int32:
		return int64(val), true
	default:
		return 0, false
	}
}

func toFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case int32:
		return float64(val), true
	default:
		return 0, false
	}
}

// compareFloats orders two floats with NaN as the greatest value and equal to
// itself. A plain `a < b`/`a > b` pair returns 0 for NaN against any float (both
// comparisons are false), which would make NaN equal to every float — breaking
// the hash join's bit-pattern key, which matches NaN only to NaN, and leaving
// sorts and groups non-total.
func compareFloats(a, b float64) int {
	aNaN, bNaN := math.IsNaN(a), math.IsNaN(b)
	switch {
	case aNaN && bNaN:
		return 0
	case aNaN:
		return 1
	case bNaN:
		return -1
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func CompareValues(left, right any) int {
	if left == nil && right == nil {
		return 0
	}
	if left == nil {
		return -1
	}
	if right == nil {
		return 1
	}

	switch l := left.(type) {
	case int64:
		if r, ok := right.(int64); ok {
			return cmp.Compare(l, r)
		}
	case string:
		if r, ok := right.(string); ok {
			return strings.Compare(l, r)
		}
	}

	// Try integer comparison
	if li, lok := toInt64(left); lok {
		if ri, rok := toInt64(right); rok {
			if li < ri {
				return -1
			} else if li > ri {
				return 1
			}
			return 0
		}
	}

	// Try float comparison
	if lf, lok := toFloat64(left); lok {
		if rf, rok := toFloat64(right); rok {
			return compareFloats(lf, rf)
		}
	}

	// Try string comparison
	ls, lok := left.(string)
	rs, rok := right.(string)
	if lok && rok {
		return strings.Compare(ls, rs)
	}

	// Try byte-slice comparison (blob and jsonb values). Bytewise order is the
	// blob's natural order; it is also a stable, total order for jsonb payloads.
	lby, lok := left.([]byte)
	rby, rok := right.([]byte)
	if lok && rok {
		return bytes.Compare(lby, rby)
	}

	// Try bool comparison
	lb, lok := left.(bool)
	rb, rok := right.(bool)
	if lok && rok {
		if lb == rb {
			return 0
		}
		if !lb && rb {
			return -1
		}
		return 1
	}

	// Try EnumValue comparison
	le, lok := left.(encoding.EnumValue)
	re, rok := right.(encoding.EnumValue)
	if lok && rok {
		if le.TypeID < re.TypeID {
			return -1
		}
		if le.TypeID > re.TypeID {
			return 1
		}
		if le.Value < re.Value {
			return -1
		} else if le.Value > re.Value {
			return 1
		}
		return 0
	}

	// Try timestamp comparison. Strings and time.Time coerce by parsing, so
	// literals and query parameters compare against stored instants by
	// instant, not by textual form. An unparseable string never matches.
	lt, lok := asTimestamp(left)
	rt, rok := asTimestamp(right)
	if lok && rok {
		if lt.Nanos < rt.Nanos {
			return -1
		} else if lt.Nanos > rt.Nanos {
			return 1
		}
		return 0
	}

	// Try time-of-day comparison. Strings coerce by parsing.
	ltd, lok := asTimeOfDay(left)
	rtd, rok := asTimeOfDay(right)
	if lok && rok {
		if ltd.Nanos < rtd.Nanos {
			return -1
		} else if ltd.Nanos > rtd.Nanos {
			return 1
		}
		return 0
	}

	return -1
}

// asTimestamp coerces a comparison operand to a timestamp instant: an
// encoding.TimestampTZ passes through, a Date means its midnight-UTC
// instant, a time.Time converts, and a string parses (RFC 3339 or
// date-only). ok=false for anything else or an unparseable string.
func asTimestamp(v any) (encoding.TimestampTZ, bool) {
	switch t := v.(type) {
	case encoding.TimestampTZ:
		return t, true
	case encoding.Date:
		return encoding.TimestampTZFromTime(t.ToTime()), true
	case time.Time:
		return encoding.TimestampTZFromTime(t), true
	case string:
		ts, err := encoding.ParseTimestampTZ(t)
		return ts, err == nil
	default:
		return encoding.TimestampTZ{}, false
	}
}

// asTimeOfDay coerces a comparison operand to a time of day: a TimeOfDay
// passes through, a time.Time converts to its UTC clock, and a string
// parses. ok=false for anything else or an unparseable string.
func asTimeOfDay(v any) (encoding.TimeOfDay, bool) {
	switch t := v.(type) {
	case encoding.TimeOfDay:
		return t, true
	case time.Time:
		return encoding.TimeOfDayFromTime(t), true
	case string:
		tod, err := encoding.ParseTimeOfDay(t)
		return tod, err == nil
	default:
		return encoding.TimeOfDay{}, false
	}
}
