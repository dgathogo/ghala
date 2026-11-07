package exec

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// EvalContext provides execution context for evaluating resolved IR expressions.
// Excluded, when set, is the proposed row an `on conflict … do update`
// assignment's `excluded.<col>` references resolve against.
type EvalContext struct {
	Tuple    *Tuple
	Excluded *Tuple
	Params   []any
}

// Eval evaluates a resolved IR expression in the given context.
func Eval(expr prql.Expr, ctx *EvalContext) (any, error) {
	if expr == nil {
		return nil, errors.New("cannot evaluate nil expression")
	}

	switch e := expr.(type) {
	case *prql.ColumnRef:
		return resolveColumnRef(e, ctx.Tuple)

	case *prql.ExcludedRef:
		if ctx.Excluded == nil {
			return nil, errors.New("cannot evaluate `excluded` outside an on conflict do update")
		}
		return resolveColumnRef(&prql.ColumnRef{
			Index: e.Index,
			Path:  e.Path,
			Name:  e.Name,
			Type:  e.Type,
		}, ctx.Excluded)

	case *prql.Literal:
		switch e.Type {
		case prql.TypeTimestamp:
			if s, ok := e.Value.(string); ok {
				ts, err := encoding.ParseTimestampTZ(s)
				if err != nil {
					return nil, fmt.Errorf("timestamp literal %q: %w", s, err)
				}
				return ts, nil
			}
		case prql.TypeDate:
			if s, ok := e.Value.(string); ok {
				d, err := encoding.ParseDate(s)
				if err != nil {
					return nil, fmt.Errorf("date literal %q: %w", s, err)
				}
				return d, nil
			}
		case prql.TypeTime:
			if s, ok := e.Value.(string); ok {
				tod, err := encoding.ParseTimeOfDay(s)
				if err != nil {
					return nil, fmt.Errorf("time literal %q: %w", s, err)
				}
				return tod, nil
			}
		}
		return e.Value, nil

	case *prql.EnumRef:
		return encoding.EnumValue{TypeID: encoding.TypeID(e.EnumID), Value: e.Value}, nil

	case *prql.Param:
		if e.Index <= 0 || e.Index > len(ctx.Params) {
			return nil, fmt.Errorf(
				"parameter index $%d out of bounds (have %d params)",
				e.Index,
				len(ctx.Params),
			)
		}
		return ctx.Params[e.Index-1], nil

	case *prql.IsNull:
		val, err := Eval(e.Expr, ctx)
		if err != nil {
			return nil, err
		}
		if e.Not {
			return !isNullValue(val), nil
		}
		return isNullValue(val), nil

	case *prql.Unary:
		val, err := Eval(e.Expr, ctx)
		if err != nil {
			return nil, err
		}
		return evalUnary(e.Op, val)

	case *prql.Binary:
		left, err := Eval(e.Left, ctx)
		if err != nil {
			return nil, err
		}
		right, err := Eval(e.Right, ctx)
		if err != nil {
			return nil, err
		}
		return evalBinary(e.Op, left, right)

	case *prql.Call:
		return evalCall(e, ctx)

	case *prql.Case:
		return evalCase(e, ctx)

	case *prql.Range:
		return evalRange(e, ctx)

	case *prql.RowRef:
		return evalRowRef(e, ctx)

	case *prql.FString:
		return evalFString(e, ctx)

	case *prql.Array:
		items := make([]any, len(e.Items))
		for i, it := range e.Items {
			val, err := Eval(it, ctx)
			if err != nil {
				return nil, err
			}
			items[i] = val
		}
		return items, nil

	case *prql.Tuple:
		fields := make([]TupleFieldValue, len(e.Fields))
		for i, f := range e.Fields {
			val, err := Eval(f.Value, ctx)
			if err != nil {
				return nil, err
			}
			fields[i] = TupleFieldValue{Name: f.Name, Value: val}
		}
		return &TupleValue{Fields: fields}, nil

	default:
		return nil, fmt.Errorf("unsupported expression type %T", expr)
	}
}

func evalRange(r *prql.Range, ctx *EvalContext) (any, error) {
	rv := &RangeValue{}
	if r.Start != nil {
		v, err := Eval(r.Start, ctx)
		if err != nil {
			return nil, err
		}
		rv.Start, rv.HasStart = v, true
	}
	if r.End != nil {
		v, err := Eval(r.End, ctx)
		if err != nil {
			return nil, err
		}
		rv.End, rv.HasEnd = v, true
	}
	return rv, nil
}

// evalRowRef materializes a whole-row reference (bare `this` / `that`) as a
// tuple value over the referenced columns of the active tuple.
func evalRowRef(r *prql.RowRef, ctx *EvalContext) (any, error) {
	if ctx.Tuple == nil {
		return nil, errors.New("cannot evaluate a row reference without an active tuple")
	}
	fields := make([]TupleFieldValue, len(r.Names))
	for i, name := range r.Names {
		idx := r.Offset + i
		var v any
		if idx >= 0 && idx < len(ctx.Tuple.Values) {
			v = ctx.Tuple.Values[idx]
		}
		fields[i] = TupleFieldValue{Name: name, Value: v}
	}
	return &TupleValue{Fields: fields}, nil
}

// evalCall evaluates a built-in function call. Only the stdlib functions the
// engine implements are recognized; anything else is an error.
func evalCall(c *prql.Call, ctx *EvalContext) (any, error) {
	switch c.Func {
	case "std.in":
		return evalIn(c, ctx)
	case "std.text.lower":
		return evalTextUnary(c, ctx, strings.ToLower)
	case "std.text.upper":
		return evalTextUnary(c, ctx, strings.ToUpper)
	case "std.text.length":
		return evalTextLength(c, ctx)
	case "std.text.contains":
		return evalTextPredicate(c, ctx, strings.Contains)
	case "std.text.starts_with":
		return evalTextPredicate(c, ctx, strings.HasPrefix)
	case "std.text.ends_with":
		return evalTextPredicate(c, ctx, strings.HasSuffix)
	case "std.text.ltrim":
		return evalTextUnary(c, ctx, func(s string) string {
			return strings.TrimLeftFunc(s, unicode.IsSpace)
		})
	case "std.text.rtrim":
		return evalTextUnary(c, ctx, func(s string) string {
			return strings.TrimRightFunc(s, unicode.IsSpace)
		})
	case "std.text.trim":
		return evalTextUnary(c, ctx, strings.TrimSpace)
	case "std.text.replace":
		return evalTextReplace(c, ctx)
	case "std.text.extract":
		return evalTextExtract(c, ctx)
	case "std.date.now":
		return evalDateNow(c)
	case "std.date.trunc":
		return evalDateTrunc(c, ctx)
	case "std.date.diff":
		return evalDateDiff(c, ctx)
	case "std.date.to_text":
		return evalDateToText(c, ctx)
	case "std.prql.version":
		return evalPrqlVersion(c)
	case "std.math.abs":
		return evalMathAbs(c, ctx)
	case "std.math.floor":
		return evalMathFloor(c, ctx)
	case "std.math.ceil":
		return evalMathCeil(c, ctx)
	case "std.math.pi":
		return evalMathPi(c)
	case "std.math.pow":
		return evalMathPow(c, ctx)
	case "std.math.log":
		return evalMathLog(c, ctx)
	case "std.math.round":
		return evalMathRound(c, ctx)
	case "std.math.exp":
		return evalMathUnary(c, ctx, math.Exp)
	case "std.math.ln":
		return evalMathUnary(c, ctx, math.Log)
	case "std.math.log10":
		return evalMathUnary(c, ctx, math.Log10)
	case "std.math.sqrt":
		return evalMathUnary(c, ctx, math.Sqrt)
	case "std.math.degrees":
		return evalMathUnary(c, ctx, func(x float64) float64 { return x * 180 / math.Pi })
	case "std.math.radians":
		return evalMathUnary(c, ctx, func(x float64) float64 { return x * math.Pi / 180 })
	case "std.math.cos":
		return evalMathUnary(c, ctx, math.Cos)
	case "std.math.acos":
		return evalMathUnary(c, ctx, math.Acos)
	case "std.math.sin":
		return evalMathUnary(c, ctx, math.Sin)
	case "std.math.asin":
		return evalMathUnary(c, ctx, math.Asin)
	case "std.math.tan":
		return evalMathUnary(c, ctx, math.Tan)
	case "std.math.atan":
		return evalMathUnary(c, ctx, math.Atan)
	default:
		return nil, fmt.Errorf("unknown function %q", c.Func)
	}
}

// prqlVersion is the PRQL front-end version reported by `prql.version`.
const prqlVersion = "0.13.0"

// evalPrqlVersion returns the embedded PRQL front-end version.
func evalPrqlVersion(c *prql.Call) (any, error) {
	if len(c.Args) != 0 {
		return nil, fmt.Errorf("prql.version takes no arguments, got %d", len(c.Args))
	}
	return prqlVersion, nil
}

// evalCase evaluates a `case [ cond => value, ... ]` expression: the first
// branch whose condition is true wins; with no match the result is null.
func evalCase(c *prql.Case, ctx *EvalContext) (any, error) {
	for _, b := range c.Branches {
		cond, err := Eval(b.Condition, ctx)
		if err != nil {
			return nil, err
		}
		if v, ok := cond.(bool); ok && v {
			return Eval(b.Value, ctx)
		}
	}
	return nil, nil
}

// evalDateNow returns the current instant. The value is a time.Time so the
// statement layer can coerce it to the target column's temporal type (date,
// time, or timestamp).
func evalDateNow(c *prql.Call) (any, error) {
	if len(c.Args) != 0 {
		return nil, fmt.Errorf("date.now takes no arguments, got %d", len(c.Args))
	}
	return time.Now(), nil
}

// evalTextArgs evaluates a text function's arguments and coerces each to a
// string. null is true when any argument is NULL: the text functions are
// null-propagating and yield NULL.
func evalTextArgs(c *prql.Call, ctx *EvalContext, want int) (args []string, null bool, err error) {
	if len(c.Args) != want {
		return nil, false, fmt.Errorf("%s expects %d arguments, got %d", c.Func, want, len(c.Args))
	}
	args = make([]string, want)
	for i, a := range c.Args {
		v, err := Eval(a.Value, ctx)
		if err != nil {
			return nil, false, err
		}
		if isNullValue(v) {
			return nil, true, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v)
		}
		args[i] = s
	}
	return args, false, nil
}

// evalTextUnary applies a one-argument string transform.
func evalTextUnary(c *prql.Call, ctx *EvalContext, f func(string) string) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	return f(args[0]), nil
}

// evalTextLength returns the number of Unicode code points in its argument,
// matching SQLite's `length()` on text.
func evalTextLength(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	return int64(utf8.RuneCountInString(args[0])), nil
}

// evalTextPredicate applies a two-argument string predicate. PRQL orders the
// arguments pattern-first, column-last (`text.contains sub col`), so the column
// is args[1] and the pattern is args[0]; f is called as f(col, pattern).
func evalTextPredicate(c *prql.Call, ctx *EvalContext, f func(col, pattern string) bool) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 2)
	if err != nil || null {
		return nil, err
	}
	return f(args[1], args[0]), nil
}

// evalTextReplace implements `text.replace before after col`, replacing every
// occurrence of before with after in col.
func evalTextReplace(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 3)
	if err != nil || null {
		return nil, err
	}
	return strings.ReplaceAll(args[2], args[0], args[1]), nil
}

// evalTextExtract implements `text.extract idx len col`: the substring of col
// starting at the 1-based rune index idx with length len runes. An index past
// the end, or a non-positive length, yields the empty string.
func evalTextExtract(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 3 {
		return nil, fmt.Errorf("text.extract expects 3 arguments, got %d", len(c.Args))
	}
	idxV, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	lenV, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	colV, err := Eval(c.Args[2].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(idxV) || isNullValue(lenV) || isNullValue(colV) {
		return nil, nil
	}
	idx, ok := toInt64(idxV)
	if !ok {
		return nil, fmt.Errorf("text.extract expects an integer index, got %T", idxV)
	}
	length, ok := toInt64(lenV)
	if !ok {
		return nil, fmt.Errorf("text.extract expects an integer length, got %T", lenV)
	}
	col, ok := colV.(string)
	if !ok {
		return nil, fmt.Errorf("text.extract expects a text column, got %T", colV)
	}
	runes := []rune(col)
	start := idx - 1
	if start < 0 {
		start = 0
	}
	if length <= 0 || start >= int64(len(runes)) {
		return "", nil
	}
	end := start + length
	if end > int64(len(runes)) {
		end = int64(len(runes))
	}
	return string(runes[start:end]), nil
}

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
	if tup == nil {
		return nil, errors.New("cannot evaluate a column reference without an active tuple")
	}
	if ref.Index < 0 || ref.Index >= len(tup.Values) {
		return nil, nil
	}
	val := tup.Values[ref.Index]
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

	// Arrays and tuples support equality only.
	if isContainer(left) || isContainer(right) {
		switch op {
		case token.TokenEq:
			return valuesEqual(left, right), nil
		case token.TokenNeq:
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
		token.TokenTilde:
		if left == nil || right == nil {
			return nil, nil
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
		re, err := regexp.Compile(rs)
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
		return strings.Contains(strings.ToLower(ls), strings.ToLower(rs)), nil
	default:
		return nil, fmt.Errorf("unsupported binary operator %v", op)
	}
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
			if lf < rf {
				return -1
			} else if lf > rf {
				return 1
			}
			return 0
		}
	}

	// Try string comparison
	ls, lok := left.(string)
	rs, rok := right.(string)
	if lok && rok {
		return strings.Compare(ls, rs)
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
		if le.TypeID != re.TypeID {
			return -1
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
