package exec

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// EvalContext provides execution context for evaluating PRQL expressions on a tuple.
type EvalContext struct {
	Schema []string
	Tuple  *Tuple
	Params []any
}

// Eval evaluates a PRQL expression in the given context.
func Eval(expr prql.Expr, ctx *EvalContext) (any, error) {
	if expr == nil {
		return nil, errors.New("cannot evaluate nil expression")
	}

	switch e := expr.(type) {
	case *prql.LiteralExpr:
		return evalLiteral(e)

	case *prql.ParamExpr:
		if e.Index <= 0 || e.Index > len(ctx.Params) {
			return nil, fmt.Errorf("parameter index $%d out of bounds (have %d params)", e.Index, len(ctx.Params))
		}
		return ctx.Params[e.Index-1], nil

	case *prql.IdentExpr:
		return evalIdent(e.Name, ctx)

	case *prql.FieldAccessExpr:
		// Full dotted identifier: e.g. location.city
		if e.CachedPath == "" {
			e.CachedPath = extractDottedPath(e)
		}
		return evalIdent(e.CachedPath, ctx)

	case *prql.IsNullExpr:
		val, err := Eval(e.Expr, ctx)
		if err != nil {
			return nil, err
		}
		var isNull bool
		if val == nil {
			isNull = true
		} else if cv, ok := val.(*CompositeValue); ok && (cv == nil || cv.Null) {
			isNull = true
		}
		if e.Not {
			return !isNull, nil
		}
		return isNull, nil

	case *prql.UnaryExpr:
		val, err := Eval(e.Expr, ctx)
		if err != nil {
			return nil, err
		}
		return evalUnary(e.Op, val)

	case *prql.BinaryExpr:
		left, err := Eval(e.Left, ctx)
		if err != nil {
			return nil, err
		}
		right, err := Eval(e.Right, ctx)
		if err != nil {
			return nil, err
		}
		return evalBinary(e.Op, left, right)

	default:
		return nil, fmt.Errorf("unsupported expression type %T", expr)
	}
}

func evalLiteral(lit *prql.LiteralExpr) (any, error) {
	if lit.ParsedValue != nil {
		return lit.ParsedValue, nil
	}
	var (
		val any
		err error
	)
	switch lit.Type {
	case prql.TokenString:
		val = lit.Value
	case prql.TokenNumber:
		if strings.Contains(lit.Value, ".") {
			val, err = strconv.ParseFloat(lit.Value, 64)
		} else {
			val, err = strconv.ParseInt(lit.Value, 10, 64)
		}
		if err != nil {
			return nil, err
		}
	case prql.TokenKeyword:
		switch lit.Value {
		case "true":
			val = true
		case "false":
			val = false
		case "null":
			val = nil
		default:
			val = lit.Value
		}
	case prql.TokenDate, prql.TokenBlob:
		val = lit.Value
	default:
		val = lit.Value
	}
	lit.ParsedValue = val
	return val, nil
}

func evalIdent(name string, ctx *EvalContext) (any, error) {
	if ctx.Tuple == nil {
		return nil, errors.New("cannot evaluate identifier without active tuple")
	}
	return ResolveField(ctx.Tuple, ctx.Schema, name)
}

func extractDottedPath(fa *prql.FieldAccessExpr) string {
	var parts []string
	var curr prql.Expr = fa
	for curr != nil {
		if f, ok := curr.(*prql.FieldAccessExpr); ok {
			parts = append([]string{f.Field}, parts...)
			curr = f.Parent
		} else if id, ok := curr.(*prql.IdentExpr); ok {
			parts = append([]string{id.Name}, parts...)
			break
		} else {
			break
		}
	}
	return strings.Join(parts, ".")
}

func evalUnary(op prql.TokenType, val any) (any, error) {
	switch op {
	case prql.TokenMinus:
		switch v := val.(type) {
		case int64:
			return -v, nil
		case float64:
			return -v, nil
		default:
			return nil, fmt.Errorf("cannot apply '-' to %T", val)
		}
	case prql.TokenNot:
		b, ok := val.(bool)
		if !ok {
			return nil, fmt.Errorf("cannot apply 'not' to %T", val)
		}
		return !b, nil
	default:
		return nil, fmt.Errorf("unknown unary operator %v", op)
	}
}

func evalBinary(op prql.TokenType, left, right any) (any, error) {
	// Handle CompositeValue 3VL comparison
	lc, lIsComp := left.(*CompositeValue)
	rc, rIsComp := right.(*CompositeValue)
	if lIsComp || rIsComp {
		switch op {
		case prql.TokenEq:
			cmp, unknown := CompareComposites(lc, rc)
			if unknown {
				return nil, nil // 3VL unknown
			}
			return cmp == 0, nil
		case prql.TokenNeq:
			cmp, unknown := CompareComposites(lc, rc)
			if unknown {
				return nil, nil // 3VL unknown
			}
			return cmp != 0, nil
		default:
			return nil, fmt.Errorf("%w: composite types do not support ordering operators", ErrTypeMismatch)
		}
	}

	// Three-valued logic: any comparison with a NULL operand is unknown —
	// never true, never false. IS NULL / IS NOT NULL are the only nullness
	// tests. Unknown results are filtered out by consuming operators.
	switch op {
	case prql.TokenEq, prql.TokenNeq, prql.TokenLt, prql.TokenLte, prql.TokenGt, prql.TokenGte:
		if left == nil || right == nil {
			return nil, nil
		}
	}

	switch op {
	case prql.TokenEq:
		return compareValues(left, right) == 0, nil
	case prql.TokenNeq:
		return compareValues(left, right) != 0, nil
	case prql.TokenLt:
		return compareValues(left, right) < 0, nil
	case prql.TokenLte:
		return compareValues(left, right) <= 0, nil
	case prql.TokenGt:
		return compareValues(left, right) > 0, nil
	case prql.TokenGte:
		return compareValues(left, right) >= 0, nil
	case prql.TokenAnd:
		lb, lok := left.(bool)
		rb, rok := right.(bool)
		if !lok || !rok {
			return nil, fmt.Errorf("cannot evaluate 'and' on %T and %T", left, right)
		}
		return lb && rb, nil
	case prql.TokenOr:
		lb, lok := left.(bool)
		rb, rok := right.(bool)
		if !lok || !rok {
			return nil, fmt.Errorf("cannot evaluate 'or' on %T and %T", left, right)
		}
		return lb || rb, nil
	case prql.TokenPlus:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a + b },
			func(a, b int64) int64 { return a + b },
		)
	case prql.TokenMinus:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a - b },
			func(a, b int64) int64 { return a - b },
		)
	case prql.TokenStar:
		return evalMath(
			left,
			right,
			func(a, b float64) float64 { return a * b },
			func(a, b int64) int64 { return a * b },
		)
	case prql.TokenSlash:
		return evalMath(left, right, func(a, b float64) float64 { return a / b }, func(a, b int64) int64 {
			if b == 0 {
				return 0
			}
			return a / b
		})
	default:
		return nil, fmt.Errorf("unsupported binary operator %v", op)
	}
}

func evalMath(left, right any, fOp func(float64, float64) float64, iOp func(int64, int64) int64) (any, error) {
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

func compareValues(left, right any) int {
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
		if le.Index < re.Index {
			return -1
		} else if le.Index > re.Index {
			return 1
		}
		return 0
	}

	return -1
}
