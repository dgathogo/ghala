package exec

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// EvalContext provides execution context for evaluating resolved IR expressions.
// Excluded, when set, is the proposed row an `on conflict … do update`
// assignment's `excluded.<col>` references resolve against. FrameOffset shifts
// every column reference's index down by that many positions, so an expression
// resolved against a wider frame (a join condition over `[outer..., inner...]`)
// can be evaluated against one side's narrower tuple.
const maxEvalDepth = 512

type EvalContext struct {
	Tuple       *Tuple
	Excluded    *Tuple
	Params      []any
	FrameOffset int
	depth       int
}

// Eval evaluates a resolved IR expression in the given context.
func Eval(expr prql.Expr, ctx *EvalContext) (any, error) {
	if expr == nil {
		return nil, errors.New("cannot evaluate nil expression")
	}
	if ctx != nil {
		ctx.depth++
		if ctx.depth > maxEvalDepth {
			ctx.depth--
			return nil, errors.New("expression evaluation exceeded maximum nesting depth")
		}
		defer func() { ctx.depth-- }()
	}

	switch e := expr.(type) {
	case *prql.ColumnRef:
		return resolveColumnRefAt(e, ctx.Tuple, ctx.FrameOffset)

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
		return coerceTemporalValue(e.Type, e.Value)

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
		return coerceTemporalValue(e.Type, ctx.Params[e.Index-1])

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
		switch e.Op {
		case token.TokenCoalesce:
			if !isNullValue(left) {
				return left, nil
			}
			return Eval(e.Right, ctx)
		case token.TokenAnd:
			if lb, ok := left.(bool); ok && !lb {
				return false, nil
			}
		case token.TokenOr:
			if lb, ok := left.(bool); ok && lb {
				return true, nil
			}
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

// coerceTemporalValue parses a string value into the temporal type typ, so a
// string literal or parameter compared to a temporal column becomes the right
// value. A non-string value, or a non-temporal type, is returned unchanged.
func coerceTemporalValue(typ prql.Type, value any) (any, error) {
	s, ok := value.(string)
	if !ok {
		return value, nil
	}
	switch typ {
	case prql.TypeTimestamp:
		ts, err := encoding.ParseTimestampTZ(s)
		if err != nil {
			return nil, fmt.Errorf("timestamp value %q: %w", s, err)
		}
		return ts, nil
	case prql.TypeDate:
		d, err := encoding.ParseDate(s)
		if err != nil {
			return nil, fmt.Errorf("date value %q: %w", s, err)
		}
		return d, nil
	case prql.TypeTime:
		tod, err := encoding.ParseTimeOfDay(s)
		if err != nil {
			return nil, fmt.Errorf("time value %q: %w", s, err)
		}
		return tod, nil
	default:
		return value, nil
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
		idx := r.Offset + i - ctx.FrameOffset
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
	case "std.text.search":
		return evalTextSearch(c, ctx)
	case "std.json.get":
		return evalJSONGet(c, ctx)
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
