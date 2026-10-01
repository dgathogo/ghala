package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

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
		{"not active", token.TokenNot},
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

	// a == b and c != d => ((a == b) and (c != d))
	expr, err = ParseExpr("a == b and c != d")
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

	// a and b or c and d => ((a and b) or (c and d))
	expr, err = ParseExpr("a and b or c and d")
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
	// count()
	expr, err := ParseExpr("count()")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Func != "count" || len(call.Args) != 0 {
		t.Fatalf("expected count(), got %v", expr)
	}

	// sum(price, 0.1)
	expr, err = ParseExpr("sum(price, 0.1)")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	call, ok = expr.(*ast.CallExpr)
	if !ok || call.Func != "sum" || len(call.Args) != 2 {
		t.Fatalf("expected sum(2 args), got %v", expr)
	}
}

func TestParseExprErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"trailing binary op", "a +"},
		{"consecutive binary ops", "a == == b"},
		{"unclosed parenthesis", "(a + b"},
		{"trailing dot", "location."},
		{"invalid dot target", "location.123"},
		{"unclosed call", "sum(price"},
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
