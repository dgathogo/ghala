package parser

import (
	"testing"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// Contract tests for parsing PRQL v1.0 declarations (`let`, `func`, `case`).

func TestParseLetDeclaration(t *testing.T) {
	stmt, err := ParseStatement("let x = 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	let, ok := stmt.(*ast.LetStmt)
	if !ok {
		t.Fatalf("expected *ast.LetStmt, got %T", stmt)
	}
	if let.Name != "x" {
		t.Errorf("name = %q, want %q", let.Name, "x")
	}
	lit, ok := let.Value.(*ast.LiteralExpr)
	if !ok || lit.Value != "1" || lit.Type != token.TokenNumber {
		t.Fatalf("value = %#v, want the number literal 1", let.Value)
	}
}

func TestParseLetArrowFunction(t *testing.T) {
	stmt, err := ParseStatement("let f = x -> x + 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	let, ok := stmt.(*ast.LetStmt)
	if !ok {
		t.Fatalf("expected *ast.LetStmt, got %T", stmt)
	}
	fn, ok := let.Value.(*ast.FuncExpr)
	if !ok {
		t.Fatalf("value = %T, want *ast.FuncExpr", let.Value)
	}
	if len(fn.Params) != 1 || fn.Params[0].Name != "x" {
		t.Fatalf("params = %#v, want a single param x", fn.Params)
	}
	if _, ok := fn.Body.(*ast.BinaryExpr); !ok {
		t.Fatalf("body = %T, want *ast.BinaryExpr", fn.Body)
	}
}

func TestParseFuncKeyword(t *testing.T) {
	expr, err := ParseExpr("func x y -> x")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	fn, ok := expr.(*ast.FuncExpr)
	if !ok {
		t.Fatalf("expected *ast.FuncExpr, got %T", expr)
	}
	if len(fn.Params) != 2 || fn.Params[0].Name != "x" || fn.Params[1].Name != "y" {
		t.Fatalf("params = %#v, want x and y", fn.Params)
	}
}

func TestParseFuncParamDefaults(t *testing.T) {
	// `low:0` is a named parameter with a default value.
	stmt, err := ParseStatement("let interp = low:0 high x -> (x - low) / (high - low)")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	let := stmt.(*ast.LetStmt)
	fn, ok := let.Value.(*ast.FuncExpr)
	if !ok {
		t.Fatalf("value = %T, want *ast.FuncExpr", let.Value)
	}
	if len(fn.Params) != 3 {
		t.Fatalf("params = %#v, want 3 params", fn.Params)
	}
	if fn.Params[0].Name != "low" || fn.Params[0].Default == nil {
		t.Errorf("param 0 = %#v, want low with a default", fn.Params[0])
	}
	if fn.Params[1].Name != "high" || fn.Params[1].Default != nil {
		t.Errorf("param 1 = %#v, want high with no default", fn.Params[1])
	}
	if fn.Params[2].Name != "x" {
		t.Errorf("param 2 = %#v, want x", fn.Params[2])
	}
}

func TestParseCase(t *testing.T) {
	expr, err := ParseExpr(`case [city == "Calgary" => 0, true => 500]`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cse, ok := expr.(*ast.CaseExpr)
	if !ok {
		t.Fatalf("expected *ast.CaseExpr, got %T", expr)
	}
	if len(cse.Branches) != 2 {
		t.Fatalf("branches = %#v, want 2", cse.Branches)
	}
	if _, ok := cse.Branches[0].Condition.(*ast.BinaryExpr); !ok {
		t.Errorf("branch 0 condition = %T, want *ast.BinaryExpr", cse.Branches[0].Condition)
	}
	if _, ok := cse.Branches[1].Condition.(*ast.LiteralExpr); !ok {
		t.Errorf("branch 1 condition = %T, want *ast.LiteralExpr", cse.Branches[1].Condition)
	}
}

func TestParseStatementsDeclarations(t *testing.T) {
	stmts, err := ParseStatements("let a = 1\nlet b = 2")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("got %d statements, want 2", len(stmts))
	}
	for i, s := range stmts {
		if _, ok := s.(*ast.LetStmt); !ok {
			t.Errorf("statement %d = %T, want *ast.LetStmt", i, s)
		}
	}
}

func TestParseDeclarationErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"let missing name", "let = 1"},
		{"let missing equals", "let x 1"},
		{"let missing value", "let x ="},
		{"module rejected", "module m"},
		{"import rejected", "import foo.bar"},
		{"internal rejected", "internal x = 1"},
		{"into rejected", "from t | take 1 into y"},
		{"func missing arrow", "func x"},
		{"case missing bracket", "case x"},
		{"case missing arrow", "case [a == 1]"},
		{"case unclosed bracket", "case [a == 1 => 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseStatement(tt.input); err == nil {
				t.Fatalf("expected error for %q, got nil", tt.input)
			}
		})
	}
}
