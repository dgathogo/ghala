package parser

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

func TestParseNamedParameters(t *testing.T) {
	expr, err := ParseExpr(`$id`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok := expr.(*ast.ParamExpr)
	if !ok || p.Name != "id" || p.Index != 1 {
		t.Fatalf("got %#v, want name=id index=1", expr)
	}

	// Named ids are assigned indices by first appearance.
	expr, err = ParseExpr(`$b == $a`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok {
		t.Fatalf("got %T, want *ast.BinaryExpr", expr)
	}
	left, lok := bin.Left.(*ast.ParamExpr)
	right, rok := bin.Right.(*ast.ParamExpr)
	if !lok || !rok || left.Name != "b" || left.Index != 1 || right.Name != "a" ||
		right.Index != 2 {
		t.Errorf("got %#v, want b=1 and a=2", expr)
	}

	// Numeric ids are positional, not first-appearance.
	expr, err = ParseExpr(`$3`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok = expr.(*ast.ParamExpr)
	if !ok || p.Name != "3" || p.Index != 3 {
		t.Fatalf("got %#v, want name=3 index=3", expr)
	}

	// Mixing numeric and named ids is rejected.
	if _, err := ParseExpr(`$1 == $id`); err == nil {
		t.Error("expected an error mixing numeric and named parameters")
	}
}

func TestParseArrayAndTupleLiterals(t *testing.T) {
	expr, err := ParseExpr(`[1, 2, 3]`)
	if err != nil {
		t.Fatalf("parse array: %v", err)
	}
	arr, ok := expr.(*ast.ArrayExpr)
	if !ok || len(arr.Items) != 3 {
		t.Fatalf("got %#v, want an array of 3 items", expr)
	}

	expr, err = ParseExpr(`{a = 1, b}`)
	if err != nil {
		t.Fatalf("parse tuple: %v", err)
	}
	tup, ok := expr.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 2 {
		t.Fatalf("got %#v, want a tuple of 2 fields", expr)
	}
	if tup.Fields[0].Name != "a" {
		t.Errorf("field 0 name: got %q, want %q", tup.Fields[0].Name, "a")
	}
	if tup.Fields[1].Name != "" {
		t.Errorf("field 1 name: got %q, want positional", tup.Fields[1].Name)
	}
	if id, ok := tup.Fields[1].Value.(*ast.IdentExpr); !ok || id.Name != "b" {
		t.Errorf("field 1 value: got %#v, want ident b", tup.Fields[1].Value)
	}
}

func TestParseArrayTupleErrors(t *testing.T) {
	for _, input := range []string{`[1, 2`, `{a = 1`, `[1 2]`, `{a = 1 b}`} {
		if _, err := ParseExpr(input); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}

func TestParseFString(t *testing.T) {
	expr, err := ParseExpr(`f"{first} {last}"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	fs, ok := expr.(*ast.FStringExpr)
	if !ok {
		t.Fatalf("got %T, want *ast.FStringExpr", expr)
	}
	if len(fs.Parts) != 3 {
		t.Fatalf("got %d parts, want 3: %+v", len(fs.Parts), fs.Parts)
	}
	first, ok := fs.Parts[0].Expr.(*ast.IdentExpr)
	if !ok || first.Name != "first" {
		t.Errorf("part 0: got %+v, want ident first", fs.Parts[0])
	}
	if fs.Parts[1].Expr != nil || fs.Parts[1].Text != " " {
		t.Errorf("part 1: got %+v, want text %q", fs.Parts[1], " ")
	}
	last, ok := fs.Parts[2].Expr.(*ast.IdentExpr)
	if !ok || last.Name != "last" {
		t.Errorf("part 2: got %+v, want ident last", fs.Parts[2])
	}
}

func TestParseFStringBraces(t *testing.T) {
	expr, err := ParseExpr(`f"{{literal}}"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	fs := expr.(*ast.FStringExpr)
	if len(fs.Parts) != 1 || fs.Parts[0].Expr != nil || fs.Parts[0].Text != "{literal}" {
		t.Errorf("got %+v, want a single literal part {literal}", fs.Parts)
	}
}

func TestParseFStringErrors(t *testing.T) {
	for _, input := range []string{`f"{}"`, `f"{+}"`, `f"{unclosed"`, `f"stray }"`} {
		if _, err := ParseExpr(input); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}

func TestParseFStringExpressions(t *testing.T) {
	for _, input := range []string{
		`f"{a + b}"`,
		"f\"hi {`first name`}\"",
		`f"{ { a = 1 } }"`,
		`f"{ { a = 1 } }}}"`,
		`f"x={a ?? \"y\"}"`,
		`f"{coalesce a """x}y"""}"`,
		`f"{coalesce a r"x}y"}"`,
		"f\"{a # }\n + 1}\"",
	} {
		expr, err := ParseExpr(input)
		if err != nil {
			t.Fatalf("ParseExpr(%q) err = %v", input, err)
		}
		if _, ok := expr.(*ast.FStringExpr); !ok {
			t.Fatalf("ParseExpr(%q) = %T, want *ast.FStringExpr", input, expr)
		}
	}

	// Literal keywords {true}, {false}, {null} must parse as LiteralExpr, not IdentExpr!
	for _, kw := range []string{"true", "false", "null"} {
		expr, err := ParseExpr(`f"{` + kw + `}"`)
		if err != nil {
			t.Fatalf("ParseExpr(%s): %v", kw, err)
		}
		fs := expr.(*ast.FStringExpr)
		if len(fs.Parts) != 1 {
			t.Fatalf("kw %s parts = %+v", kw, fs.Parts)
		}
		if _, ok := fs.Parts[0].Expr.(*ast.LiteralExpr); !ok {
			t.Fatalf("f\"{%s}\" parsed as %T, want *ast.LiteralExpr", kw, fs.Parts[0].Expr)
		}
	}
	// Backtick-quoted literal keyword name must still parse as IdentExpr.
	qExpr, err := ParseExpr("f\"{`true`}\"")
	if err != nil {
		t.Fatalf("ParseExpr backtick true: %v", err)
	}
	if id, ok := qExpr.(*ast.FStringExpr).Parts[0].Expr.(*ast.IdentExpr); !ok || id.Name != "true" || !id.Quoted {
		t.Fatalf("f\"{`true`}\" = %#v, want quoted IdentExpr(true)", qExpr)
	}
}

func TestParseExprLiteralsAndIdents(t *testing.T) {
	tests := []struct {
		input    string
		wantType string
		wantVal  string
	}{
		{"123", "number", "123"},
		{"45.67", "number", "45.67"},
		{"\"hello world\"", "string", "hello world"},
		{"'foo bar'", "string", "foo bar"},
		{"@2026-09-15", "date", "2026-09-15"},
		{"$1", "param", "1"},
		{"true", "bool", "true"},
		{"false", "bool", "false"},
		{"null", "null", "null"},
		{"user_id", "ident", "user_id"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			expr, err := ParseExpr(tt.input)
			if err != nil {
				t.Fatalf("unexpected error parsing %q: %v", tt.input, err)
			}
			switch tt.wantType {
			case "number", "string", "date", "bool", "null":
				lit, ok := expr.(*ast.LiteralExpr)
				if !ok {
					t.Fatalf("expected *ast.LiteralExpr, got %T", expr)
				}
				if lit.Value != tt.wantVal {
					t.Errorf("got value %q, want %q", lit.Value, tt.wantVal)
				}
			case "param":
				param, ok := expr.(*ast.ParamExpr)
				if !ok {
					t.Fatalf("expected *ast.ParamExpr, got %T", expr)
				}
				if param.Index != 1 {
					t.Errorf("got index %d, want 1", param.Index)
				}
			case "ident":
				ident, ok := expr.(*ast.IdentExpr)
				if !ok {
					t.Fatalf("expected *ast.IdentExpr, got %T", expr)
				}
				if ident.Name != tt.wantVal {
					t.Errorf("got name %q, want %q", ident.Name, tt.wantVal)
				}
			}
		})
	}
}

func TestParseExprPrefix(t *testing.T) {
	tests := []struct {
		input  string
		wantOp token.Type
	}{
		{"-x", token.TokenMinus},
		{"!active", token.TokenNot},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			expr, err := ParseExpr(tt.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			unary, ok := expr.(*ast.UnaryExpr)
			if !ok {
				t.Fatalf("expected *ast.UnaryExpr, got %T", expr)
			}
			if unary.Op != tt.wantOp {
				t.Errorf("got op %v, want %v", unary.Op, tt.wantOp)
			}
		})
	}
}

func TestParseExprPrecedence(t *testing.T) {
	// a + b * c  => (a + (b * c))
	expr, err := ParseExpr("a + b * c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenPlus {
		t.Fatalf("top op should be +, got %T (%v)", expr, bin)
	}
	rightBin, ok := bin.Right.(*ast.BinaryExpr)
	if !ok || rightBin.Op != token.TokenStar {
		t.Fatalf("right op should be *, got %T (%v)", bin.Right, rightBin)
	}

	// a == b && c != d => ((a == b) && (c != d))
	expr, err = ParseExpr("a == b && c != d")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenAnd {
		t.Fatalf("top op should be token.TokenAnd, got %T (%v)", expr, bin)
	}
	if _, ok := bin.Left.(*ast.BinaryExpr); !ok {
		t.Fatalf("left should be ast.BinaryExpr, got %T", bin.Left)
	}
	if _, ok := bin.Right.(*ast.BinaryExpr); !ok {
		t.Fatalf("right should be ast.BinaryExpr, got %T", bin.Right)
	}

	// a && b || c && d => ((a && b) || (c && d))
	expr, err = ParseExpr("a && b || c && d")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenOr {
		t.Fatalf("top op should be token.TokenOr, got %T (%v)", expr, bin)
	}

	// (a + b) * c => ((a + b) * c)
	expr, err = ParseExpr("(a + b) * c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenStar {
		t.Fatalf("top op should be *, got %T (%v)", expr, bin)
	}
	if _, ok := bin.Left.(*ast.BinaryExpr); !ok {
		t.Fatalf("left should be ast.BinaryExpr, got %T", bin.Left)
	}
}

func TestParseExprOperatorPrecedence(t *testing.T) {
	// `**` is right-associative: a ** b ** c => a ** (b ** c).
	expr, err := ParseExpr("a ** b ** c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenPow {
		t.Fatalf("top op should be **, got %T", expr)
	}
	if _, ok := bin.Left.(*ast.IdentExpr); !ok {
		t.Errorf("left should be a bare identifier, got %T", bin.Left)
	}
	if inner, ok := bin.Right.(*ast.BinaryExpr); !ok || inner.Op != token.TokenPow {
		t.Errorf("right should be a nested **, got %T", bin.Right)
	}

	// `??` binds looser than comparison: a == b ?? c => (a == b) ?? c.
	expr, err = ParseExpr("a == b ?? c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenCoalesce {
		t.Fatalf("top op should be ??, got %T", expr)
	}
	if left, ok := bin.Left.(*ast.BinaryExpr); !ok || left.Op != token.TokenEq {
		t.Errorf("left should be a == binary, got %T", bin.Left)
	}

	// `&&` binds looser than `??`: a ?? b && c => (a ?? b) && c.
	expr, err = ParseExpr("a ?? b && c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenAnd {
		t.Fatalf("top op should be &&, got %T", expr)
	}

	// `*` binds tighter than `+`.
	expr, err = ParseExpr("a + b * c")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok = expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenPlus {
		t.Fatalf("top op should be +, got %T", expr)
	}
}

func TestParseExprDotNotation(t *testing.T) {
	// location.zip
	expr, err := ParseExpr("location.zip")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	fa, ok := expr.(*ast.FieldAccessExpr)
	if !ok {
		t.Fatalf("expected *ast.FieldAccessExpr, got %T", expr)
	}
	if fa.Field != "zip" {
		t.Errorf("got field %q, want 'zip'", fa.Field)
	}
	parentIdent, ok := fa.Parent.(*ast.IdentExpr)
	if !ok || parentIdent.Name != "location" {
		t.Errorf("parent mismatch: %v", fa.Parent)
	}

	// user.location.city == "New York"
	expr, err = ParseExpr(`user.location.city == "New York"`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenEq {
		t.Fatalf("expected == binary expr, got %v", expr)
	}
	fa2, ok := bin.Left.(*ast.FieldAccessExpr)
	if !ok || fa2.Field != "city" {
		t.Fatalf("expected field city, got %v", bin.Left)
	}
	fa1, ok := fa2.Parent.(*ast.FieldAccessExpr)
	if !ok || fa1.Field != "location" {
		t.Fatalf("expected field location, got %v", fa2.Parent)
	}
}

func TestParseExprCall(t *testing.T) {
	// Whitespace application: `count this`.
	expr, err := ParseExpr("count this")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Func != "count" || len(call.Args) != 1 {
		t.Fatalf("expected count this, got %v", expr)
	}
	if id, ok := call.Args[0].Value.(*ast.IdentExpr); !ok || id.Name != "this" {
		t.Fatalf("expected `this` argument, got %v", call.Args[0].Value)
	}

	// Multiple positional args: `math.round 2 x`.
	expr, err = ParseExpr("math.round 2 x")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "math.round" || len(call.Args) != 2 {
		t.Fatalf("expected math.round(2 args), got %v", expr)
	}

	// Named argument: `f k:v`.
	expr, err = ParseExpr("f k:v")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "f" || len(call.Args) != 1 || call.Args[0].Name != "k" {
		t.Fatalf("expected f k:v, got %v", expr)
	}

	// Function application binds loosest: `sum a + b` is `sum (a + b)`.
	expr, err = ParseExpr("sum a + b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "sum" || len(call.Args) != 1 {
		t.Fatalf("expected sum(a + b), got %v", expr)
	}
	if _, ok := call.Args[0].Value.(*ast.BinaryExpr); !ok {
		t.Fatalf("expected binary argument, got %v", call.Args[0].Value)
	}

	// Nested calls require parentheses: `math.round 0 (sum distance)`.
	expr, err = ParseExpr("math.round 0 (sum distance)")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "math.round" || len(call.Args) != 2 {
		t.Fatalf("expected math.round(0, sum distance), got %v", expr)
	}
	if inner, ok := call.Args[1].Value.(*ast.CallExpr); !ok || inner.Func != "sum" {
		t.Fatalf("expected nested sum call, got %v", call.Args[1].Value)
	}
}

func TestParseRange(t *testing.T) {
	// Closed range `start..end`.
	expr, err := ParseExpr(`25..40`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok := expr.(*ast.RangeExpr)
	if !ok || r.Start == nil || r.End == nil {
		t.Fatalf("expected a closed range, got %v", expr)
	}

	// Open end `start..`.
	expr, err = ParseExpr(`0..`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok = expr.(*ast.RangeExpr)
	if !ok || r.Start == nil || r.End != nil {
		t.Fatalf("expected an open-ended range, got %v", expr)
	}

	// Open start `..end`.
	expr, err = ParseExpr(`..10`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok = expr.(*ast.RangeExpr)
	if !ok || r.Start != nil || r.End == nil {
		t.Fatalf("expected an open-start range, got %v", expr)
	}

	// `..` binds tighter than comparison: `a > 5..10` is `a > (5..10)`.
	expr, err = ParseExpr(`a > 5..10`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenGt {
		t.Fatalf("expected a comparison, got %v", expr)
	}
	if _, ok := bin.Right.(*ast.RangeExpr); !ok {
		t.Fatalf("expected a range on the right, got %v", bin.Right)
	}
}

func TestParsePipe(t *testing.T) {
	// `age | in 25..40` is `in (25..40) age`: the piped value is the last arg.
	expr, err := ParseExpr(`age | in 25..40`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Func != "in" || len(call.Args) != 2 {
		t.Fatalf("expected in(2 args), got %v", expr)
	}
	if _, ok := call.Args[0].Value.(*ast.RangeExpr); !ok {
		t.Fatalf("expected a range first argument, got %v", call.Args[0].Value)
	}
	if id, ok := call.Args[1].Value.(*ast.IdentExpr); !ok || id.Name != "age" {
		t.Fatalf("expected `age` as the last argument, got %v", call.Args[1].Value)
	}

	// A bare function name on the right: `x | foo` is `foo x`.
	expr, err = ParseExpr(`x | foo`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "foo" || len(call.Args) != 1 {
		t.Fatalf("expected foo(x), got %v", expr)
	}

	// Pipes are left-associative: `a | foo 3 | bar` is `bar (foo 3 a)`.
	expr, err = ParseExpr(`a | foo 3 | bar`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	outer, ok := expr.(*ast.CallExpr)
	if !ok || outer.Func != "bar" || len(outer.Args) != 1 {
		t.Fatalf("expected bar(...), got %v", expr)
	}
	inner, ok := outer.Args[0].Value.(*ast.CallExpr)
	if !ok || inner.Func != "foo" || len(inner.Args) != 2 {
		t.Fatalf("expected foo(3, a), got %v", outer.Args[0].Value)
	}

	// The right side of a pipe must be a function call.
	if _, err := ParseExpr(`a | 3`); err == nil {
		t.Error("expected an error for a non-call pipe right side")
	}
}

func TestParseRangeDisambiguation(t *testing.T) {
	// An adjacent `..` is the infix range operator: `lo..hi` is a range.
	expr, err := ParseExpr(`lo..hi`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok := expr.(*ast.RangeExpr)
	if !ok || r.Start == nil || r.End == nil {
		t.Fatalf("expected lo..hi to be a range, got %v", expr)
	}

	// A `..` separated from a callable name by whitespace begins a prefix-range
	// argument: `in ..10` is `in (..10)`.
	expr, err = ParseExpr(`in ..10`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Func != "in" || len(call.Args) != 1 {
		t.Fatalf("expected in(..10), got %v", expr)
	}
	r, ok = call.Args[0].Value.(*ast.RangeExpr)
	if !ok || r.Start != nil || r.End == nil {
		t.Fatalf("expected a prefix-range argument, got %v", call.Args[0].Value)
	}

	// A fully open range `..`.
	expr, err = ParseExpr(`..`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok = expr.(*ast.RangeExpr)
	if !ok || r.Start != nil || r.End != nil {
		t.Fatalf("expected a fully open range, got %v", expr)
	}

	// `f ..10` is `f (..10)`.
	expr, err = ParseExpr(`f ..10`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "f" || len(call.Args) != 1 {
		t.Fatalf("expected f(..10), got %v", expr)
	}

	// String bounds are adjacent, so they form a range (whitespace detection
	// must not depend on the literal's source length).
	expr, err = ParseExpr(`"a".."m"`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, ok = expr.(*ast.RangeExpr)
	if !ok || r.Start == nil || r.End == nil {
		t.Fatalf("expected a string-bounded range, got %v", expr)
	}

	// Whitespace on both sides makes `..` a prefix-range argument: `lo .. hi`
	// is `lo(.., hi)`, matching PRQL's bind_left/bind_right model.
	expr, err = ParseExpr(`lo .. hi`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "lo" || len(call.Args) != 2 {
		t.Fatalf("expected lo(.., hi), got %v", expr)
	}
	if r, ok := call.Args[0].Value.(*ast.RangeExpr); !ok || r.Start != nil || r.End != nil {
		t.Fatalf("expected an unbounded range first argument, got %v", call.Args[0].Value)
	}
	if id, ok := call.Args[1].Value.(*ast.IdentExpr); !ok || id.Name != "hi" {
		t.Fatalf("expected `hi` as the second argument, got %v", call.Args[1].Value)
	}
}

func TestParseErrorFormat(t *testing.T) {
	_, err := ParseExpr("1 +")
	if err == nil {
		t.Fatal("expected an error for a dangling operator")
	}
	var pe *ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("error type = %T, want *ParseError", err)
	}
	if pe.Pos.Line == 0 {
		t.Errorf("ParseError.Pos not set: %v", pe)
	}
	if got := pe.Error(); !strings.HasPrefix(got, "syntax error at line ") {
		t.Errorf("ParseError.Error() = %q", got)
	}
}

func TestParseExprErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"trailing binary op", "a +"},
		{"unary eq without operand", "=="},
		{"unclosed parenthesis", "(a + b"},
		{"trailing dot", "location."},
		{"invalid dot target", "location.123"},
		{"comma in parens", "sum(price, 0.1)"},
		{"empty arg list", "count()"},
		{"non-function application", "1 2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseExpr(tt.input)
			if err == nil {
				t.Fatalf("expected error for input %q, got nil", tt.input)
			}
			if _, ok := errors.AsType[*ParseError](err); !ok {
				t.Logf("error returned: %v", err)
			}
		})
	}
}

func TestParseExpr_RecursionDepthLimit(t *testing.T) {
	nested := strings.Repeat("(", 600) + "1" + strings.Repeat(")", 600)
	_, err := ParseExpr(nested)
	if err == nil {
		t.Fatal("expected error on deeply nested expression, got nil")
	}
	var parseErr *ParseError
	if !errors.As(err, &parseErr) {
		t.Fatalf("expected *ParseError, got %T: %v", err, err)
	}
	if !strings.Contains(parseErr.Msg, "maximum expression nesting depth exceeded") {
		t.Fatalf("unexpected error message: %q", parseErr.Msg)
	}
}

func TestParseFStringEscapedBracesLiteral(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  string
	}{
		{`f"\x7b"`, "{"},
		{`f"\x7d"`, "}"},
		{`f"\x7bcol\x7d"`, "{col}"},
		{`f"\u{7b}col\u{7d}"`, "{col}"},
	} {
		expr, err := ParseExpr(tt.input)
		if err != nil {
			t.Fatalf("ParseExpr(%s): %v", tt.input, err)
		}
		fs, ok := expr.(*ast.FStringExpr)
		if !ok {
			t.Fatalf("ParseExpr(%s) = %T, want *ast.FStringExpr", tt.input, expr)
		}
		if len(fs.Parts) != 1 || fs.Parts[0].Expr != nil || fs.Parts[0].Text != tt.want {
			t.Fatalf("ParseExpr(%s) parts = %+v, want literal %q", tt.input, fs.Parts, tt.want)
		}
	}
}
