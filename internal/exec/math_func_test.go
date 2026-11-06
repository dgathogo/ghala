package exec

import (
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the math.* scalar functions evaluate correctly, propagate NULL, and
// reject a non-numeric argument.

func numLit(v any) prql.Expr {
	typ := prql.TypeFloat
	if _, ok := v.(int64); ok {
		typ = prql.TypeInt
	}
	return &prql.Literal{Value: v, Type: typ}
}

func callMath(t *testing.T, fn string, args ...prql.Expr) any {
	t.Helper()
	c := &prql.Call{Func: fn}
	for _, a := range args {
		c.Args = append(c.Args, prql.CallArg{Value: a})
	}
	v, err := Eval(c, &EvalContext{})
	if err != nil {
		t.Fatalf("%s: %v", fn, err)
	}
	return v
}

// mathEq compares a math result to its expectation, tolerating float rounding
// and distinguishing the integer results of abs/floor/ceil.
func mathEq(got, want any) bool {
	if gi, ok := got.(int64); ok {
		wi, ok := want.(int64)
		return ok && gi == wi
	}
	gf, ok := got.(float64)
	if !ok {
		return false
	}
	wf, ok := want.(float64)
	if !ok {
		return false
	}
	return math.Abs(gf-wf) < 1e-9
}

func TestEvalMathFunctions(t *testing.T) {
	cases := []struct {
		name string
		fn   string
		args []any
		want any
	}{
		{"abs int", "std.math.abs", []any{int64(-5)}, int64(5)},
		{"abs float", "std.math.abs", []any{-5.5}, 5.5},
		{"floor", "std.math.floor", []any{3.7}, int64(3)},
		{"ceil", "std.math.ceil", []any{3.2}, int64(4)},
		{"pi", "std.math.pi", nil, math.Pi},
		{"sqrt", "std.math.sqrt", []any{9.0}, 3.0},
		{"exp", "std.math.exp", []any{0.0}, 1.0},
		{"ln", "std.math.ln", []any{1.0}, 0.0},
		{"log10", "std.math.log10", []any{100.0}, 2.0},
		{"degrees", "std.math.degrees", []any{math.Pi}, 180.0},
		{"radians", "std.math.radians", []any{180.0}, math.Pi},
		{"cos", "std.math.cos", []any{0.0}, 1.0},
		{"sin", "std.math.sin", []any{0.0}, 0.0},
		{"tan", "std.math.tan", []any{0.0}, 0.0},
		{"acos", "std.math.acos", []any{1.0}, 0.0},
		{"asin", "std.math.asin", []any{0.0}, 0.0},
		{"atan", "std.math.atan", []any{0.0}, 0.0},
		// `math.pow b col` = col^b: pow 2 3 = 3^2 = 9.
		{"pow", "std.math.pow", []any{2.0, 3.0}, 9.0},
		// `math.log b col` = log base b of col: log 2 8 = 3.
		{"log base", "std.math.log", []any{2.0, 8.0}, 3.0},
		// `math.round n col` rounds col to n decimals.
		{"round", "std.math.round", []any{2.0, 3.14159}, 3.14},
		{"round zero", "std.math.round", []any{0.0, 3.7}, 4.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := make([]prql.Expr, len(tc.args))
			for i, a := range tc.args {
				args[i] = numLit(a)
			}
			got := callMath(t, tc.fn, args...)
			if !mathEq(got, tc.want) {
				t.Fatalf("got %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}
}

func TestEvalMathFunctionsNullPropagates(t *testing.T) {
	nullLit := &prql.Literal{Value: nil, Type: prql.TypeFloat}
	for _, fn := range []string{
		"std.math.abs", "std.math.floor", "std.math.ceil", "std.math.sqrt",
		"std.math.exp", "std.math.ln", "std.math.log10", "std.math.cos",
	} {
		if got := callMath(t, fn, nullLit); got != nil {
			t.Fatalf("%s(NULL) = %v, want NULL", fn, got)
		}
	}
	for _, fn := range []string{"std.math.pow", "std.math.log", "std.math.round"} {
		if got := callMath(t, fn, numLit(2.0), nullLit); got != nil {
			t.Fatalf("%s(2, NULL) = %v, want NULL", fn, got)
		}
	}
}

func TestEvalMathFunctionsTypeError(t *testing.T) {
	c := &prql.Call{Func: "std.math.abs", Args: []prql.CallArg{
		{Value: &prql.Literal{Value: "x", Type: prql.TypeText}},
	}}
	if _, err := Eval(c, &EvalContext{}); err == nil {
		t.Fatal("expected an error for a non-numeric argument")
	}
}

func TestEvalMathFunctionsArityError(t *testing.T) {
	c := &prql.Call{Func: "std.math.sqrt", Args: []prql.CallArg{
		{Value: numLit(1.0)},
		{Value: numLit(2.0)},
	}}
	if _, err := Eval(c, &EvalContext{}); err == nil {
		t.Fatal("expected an error for the wrong argument count")
	}
}
