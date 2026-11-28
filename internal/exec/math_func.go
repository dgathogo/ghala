package exec

import (
	"errors"
	"fmt"
	"math"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// The math.* scalar functions. All are null-propagating: a NULL argument yields
// NULL. Argument order follows PRQL: the base/digits argument comes first, the
// value last, so the piped form reads naturally (`age | math.pow 2` is
// `math.pow 2 age`).

// evalMathArgs evaluates a math function's arguments and coerces each to a
// float64. null is true when any argument is NULL.
func evalMathArgs(c *prql.Call, ctx *EvalContext, want int) (args []float64, null bool, err error) {
	if len(c.Args) != want {
		return nil, false, fmt.Errorf("%s expects %d arguments, got %d", c.Func, want, len(c.Args))
	}
	args = make([]float64, want)
	for i, a := range c.Args {
		v, err := Eval(a.Value, ctx)
		if err != nil {
			return nil, false, err
		}
		if isNullValue(v) {
			return nil, true, nil
		}
		f, ok := toFloat64(v)
		if !ok {
			return nil, false, fmt.Errorf("%s expects numeric arguments, got %T", c.Func, v)
		}
		args[i] = f
	}
	return args, false, nil
}

// evalMathUnary applies a one-argument float transform.
func evalMathUnary(c *prql.Call, ctx *EvalContext, f func(float64) float64) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	return f(args[0]), nil
}

// evalMathAbs returns the absolute value of its argument, preserving the
// argument's integer or float kind.
func evalMathAbs(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 1 {
		return nil, fmt.Errorf("math.abs expects 1 argument, got %d", len(c.Args))
	}
	v, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(v) {
		return nil, nil
	}
	if i, ok := toInt64(v); ok {
		if i == math.MinInt64 {
			return nil, errors.New("math.abs overflow on MinInt64")
		}
		if i < 0 {
			return -i, nil
		}
		return i, nil
	}
	f, ok := toFloat64(v)
	if !ok {
		return nil, fmt.Errorf("math.abs expects a numeric argument, got %T", v)
	}
	return math.Abs(f), nil
}

// evalMathFloor rounds its argument down to an integer.
func evalMathFloor(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	v := math.Floor(args[0])
	i, ok := integralKey(v)
	if !ok {
		return nil, fmt.Errorf("math.floor result %v out of int64 range", v)
	}
	return i, nil
}

// evalMathCeil rounds its argument up to an integer.
func evalMathCeil(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	v := math.Ceil(args[0])
	i, ok := integralKey(v)
	if !ok {
		return nil, fmt.Errorf("math.ceil result %v out of int64 range", v)
	}
	return i, nil
}

// evalMathPi returns the constant π.
func evalMathPi(c *prql.Call) (any, error) {
	if len(c.Args) != 0 {
		return nil, fmt.Errorf("math.pi takes no arguments, got %d", len(c.Args))
	}
	return math.Pi, nil
}

// evalMathPow computes `math.pow b col` = col raised to the power b.
func evalMathPow(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 2)
	if err != nil || null {
		return nil, err
	}
	return math.Pow(args[1], args[0]), nil
}

// evalMathLog computes `math.log b col` = the base-b logarithm of col.
func evalMathLog(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 2)
	if err != nil || null {
		return nil, err
	}
	return math.Log(args[1]) / math.Log(args[0]), nil
}

// evalMathRound computes `math.round n col` = col rounded to n decimal places.
// A non-finite scale (an extreme n) leaves the value unchanged.
func evalMathRound(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalMathArgs(c, ctx, 2)
	if err != nil || null {
		return nil, err
	}
	col := args[1]
	shift := math.Pow(10, args[0])
	if shift == 0 || math.IsInf(shift, 0) {
		return col, nil
	}
	return math.Round(col*shift) / shift, nil
}
