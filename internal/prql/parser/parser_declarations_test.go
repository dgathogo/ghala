package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Contract tests for parsing PRQL declarations. The parser must encode the full
// grammar — `let`, `func`, `module`, `import`, `internal`, `into`, and `case` —
// rather than rejecting them as unimplemented. Capability is decided later, in
// the backend.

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

func TestParseModule(t *testing.T) {
	stmt, err := ParseStatement("module my_playlists { let x = 1 }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mod, ok := stmt.(*ast.ModuleStmt)
	if !ok {
		t.Fatalf("expected *ast.ModuleStmt, got %T", stmt)
	}
	if mod.Name != "my_playlists" {
		t.Errorf("name = %q, want %q", mod.Name, "my_playlists")
	}
	if len(mod.Decls) != 1 {
		t.Fatalf("decls = %#v, want one declaration", mod.Decls)
	}
	if _, ok := mod.Decls[0].(*ast.LetStmt); !ok {
		t.Errorf("decl = %T, want *ast.LetStmt", mod.Decls[0])
	}

	// A module without a body references a module loaded from a file.
	stmt, err = ParseStatement("module sales")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	fileMod := stmt.(*ast.ModuleStmt)
	if fileMod.Name != "sales" || fileMod.Decls != nil {
		t.Fatalf("got %#v, want a bodyless module named sales", fileMod)
	}
}

func TestParseImport(t *testing.T) {
	stmt, err := ParseStatement("import foo.bar")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	imp, ok := stmt.(*ast.ImportStmt)
	if !ok {
		t.Fatalf("expected *ast.ImportStmt, got %T", stmt)
	}
	if imp.Path != "foo.bar" || imp.Alias != "" {
		t.Fatalf("got %#v, want path foo.bar with no alias", imp)
	}

	stmt, err = ParseStatement("import foo.bar as baz")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	imp = stmt.(*ast.ImportStmt)
	if imp.Path != "foo.bar" || imp.Alias != "baz" {
		t.Fatalf("got %#v, want path foo.bar aliased baz", imp)
	}
}

func TestParseInternal(t *testing.T) {
	stmt, err := ParseStatement("internal x = 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	internal, ok := stmt.(*ast.InternalStmt)
	if !ok {
		t.Fatalf("expected *ast.InternalStmt, got %T", stmt)
	}
	if internal.Name != "x" {
		t.Errorf("name = %q, want %q", internal.Name, "x")
	}
	if _, ok := internal.Value.(*ast.LiteralExpr); !ok {
		t.Errorf("value = %T, want *ast.LiteralExpr", internal.Value)
	}
}

func TestParseInto(t *testing.T) {
	stmt, err := ParseStatement("from employees | take 5 into first_50")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	into, ok := stmt.(*ast.IntoExpr)
	if !ok {
		t.Fatalf("expected *ast.IntoExpr, got %T", stmt)
	}
	if into.Name != "first_50" {
		t.Errorf("name = %q, want %q", into.Name, "first_50")
	}
	pipe, ok := into.Value.(*ast.PipelineStmt)
	if !ok {
		t.Fatalf("value = %T, want *ast.PipelineStmt", into.Value)
	}
	if len(pipe.Calls) != 2 {
		t.Errorf("pipeline has %d calls, want 2", len(pipe.Calls))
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

func TestParseDeclarationsAreNotRejected(t *testing.T) {
	// The parser must accept these declarations as valid PRQL; capability
	// gating is a backend decision, not a parse-time one.
	inputs := []string{
		"let x = 1",
		"let f = x -> x",
		"module m { let x = 1 }",
		"module m",
		"import foo.bar",
		"internal x = 1",
		"from t | take 1 into y",
		"case [true => 1]",
	}
	for _, input := range inputs {
		if _, err := ParseStatement(input); err != nil {
			t.Errorf("ParseStatement(%q) = %v, want nil", input, err)
		}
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
		{"module missing name", "module"},
		{"module unclosed brace", "module m { let x = 1"},
		{"import missing path", "import"},
		{"import missing alias", "import foo as"},
		{"internal missing equals", "internal x 1"},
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
