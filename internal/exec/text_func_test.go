package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the text.* scalar functions evaluate correctly, propagate NULL, and
// reject a non-text argument.

func textLit(s string) prql.Expr {
	return &prql.Literal{Value: s, Type: prql.TypeText}
}

func callText(t *testing.T, fn string, args ...prql.Expr) any {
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

func TestEvalTextFunctions(t *testing.T) {
	cases := []struct {
		name string
		fn   string
		args []string
		want any
	}{
		{"lower", "std.text.lower", []string{"AbC"}, "abc"},
		{"upper", "std.text.upper", []string{"AbC"}, "ABC"},
		{"length ascii", "std.text.length", []string{"abc"}, int64(3)},
		{"length unicode", "std.text.length", []string{"héllo"}, int64(5)},
		{"contains true", "std.text.contains", []string{"hello", "ell"}, true},
		{"contains false", "std.text.contains", []string{"hello", "xyz"}, false},
		{"starts_with true", "std.text.starts_with", []string{"hello", "he"}, true},
		{"starts_with false", "std.text.starts_with", []string{"hello", "lo"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := make([]prql.Expr, len(tc.args))
			for i, a := range tc.args {
				args[i] = textLit(a)
			}
			got := callText(t, tc.fn, args...)
			if got != tc.want {
				t.Fatalf("got %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}
}

func TestEvalTextFunctionsNullPropagates(t *testing.T) {
	nullLit := &prql.Literal{Value: nil, Type: prql.TypeText}
	for _, fn := range []string{"std.text.lower", "std.text.upper", "std.text.length"} {
		if got := callText(t, fn, nullLit); got != nil {
			t.Fatalf("%s(NULL) = %v, want NULL", fn, got)
		}
	}
	for _, fn := range []string{"std.text.contains", "std.text.starts_with"} {
		if got := callText(t, fn, textLit("abc"), nullLit); got != nil {
			t.Fatalf("%s(abc, NULL) = %v, want NULL", fn, got)
		}
	}
}

func TestEvalTextFunctionsTypeError(t *testing.T) {
	c := &prql.Call{Func: "std.text.lower", Args: []prql.CallArg{
		{Value: &prql.Literal{Value: int64(1), Type: prql.TypeInt}},
	}}
	if _, err := Eval(c, &EvalContext{}); err == nil {
		t.Fatal("expected an error for a non-text argument")
	}
}
