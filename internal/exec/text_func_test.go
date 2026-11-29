package exec

import (
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the text.* scalar functions evaluate correctly, propagate NULL, and
// reject a non-text argument. PRQL orders the arguments pattern-first,
// column-last (`text.contains sub col`), so the piped form reads naturally.

func textLit(s string) prql.Expr {
	return &prql.Literal{Value: s, Type: prql.TypeText}
}

func intLit(n int64) prql.Expr {
	return &prql.Literal{Value: n, Type: prql.TypeInt}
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
		args []prql.Expr
		want any
	}{
		{"lower", "std.text.lower", []prql.Expr{textLit("AbC")}, "abc"},
		{"upper", "std.text.upper", []prql.Expr{textLit("AbC")}, "ABC"},
		{"length ascii", "std.text.length", []prql.Expr{textLit("abc")}, int64(3)},
		{"length unicode", "std.text.length", []prql.Expr{textLit("héllo")}, int64(5)},
		{"contains true", "std.text.contains", []prql.Expr{textLit("ell"), textLit("hello")}, true},
		{"contains false", "std.text.contains", []prql.Expr{textLit("xyz"), textLit("hello")}, false},
		{"starts_with true", "std.text.starts_with", []prql.Expr{textLit("he"), textLit("hello")}, true},
		{"starts_with false", "std.text.starts_with", []prql.Expr{textLit("lo"), textLit("hello")}, false},
		{"ends_with true", "std.text.ends_with", []prql.Expr{textLit("lo"), textLit("hello")}, true},
		{"ends_with false", "std.text.ends_with", []prql.Expr{textLit("he"), textLit("hello")}, false},
		{"ltrim", "std.text.ltrim", []prql.Expr{textLit("  hi  ")}, "hi  "},
		{"rtrim", "std.text.rtrim", []prql.Expr{textLit("  hi  ")}, "  hi"},
		{"trim", "std.text.trim", []prql.Expr{textLit("  hi  ")}, "hi"},
		{"replace", "std.text.replace", []prql.Expr{textLit("l"), textLit("L"), textLit("hello")}, "heLLo"},
		{"extract", "std.text.extract", []prql.Expr{intLit(2), intLit(3), textLit("hello")}, "ell"},
		{"extract clamps to end", "std.text.extract", []prql.Expr{intLit(4), intLit(10), textLit("hello")}, "lo"},
		{"extract past end", "std.text.extract", []prql.Expr{intLit(10), intLit(2), textLit("hello")}, ""},
		{"extract unicode", "std.text.extract", []prql.Expr{intLit(2), intLit(2), textLit("héllo")}, "él"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := callText(t, tc.fn, tc.args...)
			if got != tc.want {
				t.Fatalf("got %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}
}

func TestEvalTextFunctionsNullPropagates(t *testing.T) {
	nullLit := &prql.Literal{Value: nil, Type: prql.TypeText}
	for _, fn := range []string{
		"std.text.lower", "std.text.upper", "std.text.length",
		"std.text.ltrim", "std.text.rtrim", "std.text.trim",
	} {
		if got := callText(t, fn, nullLit); got != nil {
			t.Fatalf("%s(NULL) = %v, want NULL", fn, got)
		}
	}
	for _, fn := range []string{"std.text.contains", "std.text.starts_with", "std.text.ends_with"} {
		if got := callText(t, fn, textLit("abc"), nullLit); got != nil {
			t.Fatalf("%s(abc, NULL) = %v, want NULL", fn, got)
		}
	}
	if got := callText(t, "std.text.replace", textLit("a"), textLit("b"), nullLit); got != nil {
		t.Fatalf("text.replace(a, b, NULL) = %v, want NULL", got)
	}
	if got := callText(t, "std.text.extract", intLit(1), intLit(2), nullLit); got != nil {
		t.Fatalf("text.extract(1, 2, NULL) = %v, want NULL", got)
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

func TestContainsFold_ASCIIAndUnicodeParity(t *testing.T) {
	cases := []struct {
		haystack string
		needle   string
	}{
		{"Radio Jazz FM", "jazz"},
		{"Radio Jazz FM", "JAZZ"},
		{"Hello", ""},
		{"short", "longer-needle"},
		{"abc", "XYZ"},
		{"Café Étude", "été"},
		{"Café Étude", "ÉTUDE"},
		{"Kelvin \u212a", "k"},
		{"hello k", "\u212a"},
	}
	for _, tc := range cases {
		want := strings.Contains(strings.ToLower(tc.haystack), strings.ToLower(tc.needle))
		if got := containsFold(tc.haystack, strings.ToLower(tc.needle)); got != want {
			t.Errorf("containsFold(%q, %q) = %v, want %v", tc.haystack, strings.ToLower(tc.needle), got, want)
		}
		if got := containsFoldAnyCase(tc.haystack, tc.needle); got != want {
			t.Errorf("containsFoldAnyCase(%q, %q) = %v, want %v", tc.haystack, tc.needle, got, want)
		}
	}
}
