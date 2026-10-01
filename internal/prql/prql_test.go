package prql

import "testing"

// TestFacadeEntryPoints exercises each public entry point through the facade,
// confirming it delegates to the parser subpackage.
func TestFacadeEntryPoints(t *testing.T) {
	if _, err := ParseStatement("checkpoint"); err != nil {
		t.Errorf("ParseStatement: %v", err)
	}
	if stmts, err := ParseStatements("begin\ncommit"); err != nil || len(stmts) != 2 {
		t.Errorf("ParseStatements: got %d statements, err %v", len(stmts), err)
	}
	if _, err := ParsePipeline("from t | take 1"); err != nil {
		t.Errorf("ParsePipeline: %v", err)
	}
	if _, err := ParseDDL("drop table t"); err != nil {
		t.Errorf("ParseDDL: %v", err)
	}
	if _, err := ParseDML("insert t [ { id: 1 } ]"); err != nil {
		t.Errorf("ParseDML: %v", err)
	}
	if _, err := ParseExpr("a == 1"); err != nil {
		t.Errorf("ParseExpr: %v", err)
	}
}

// TestFacadeAliases confirms the re-exported type aliases resolve to the
// underlying AST/token types.
func TestFacadeAliases(t *testing.T) {
	var e Expr = &IdentExpr{Name: "x"}
	if e.Pos().Line != 0 {
		t.Errorf("unexpected pos: %v", e.Pos())
	}

	types := []TokenType{TokenNumber, TokenString}
	if types[0].String() != "NUMBER" {
		t.Errorf("TokenType alias: got %q", types[0].String())
	}

	var s Statement = &CheckpointStmt{}
	if s.Pos().Line != 0 {
		t.Errorf("unexpected pos: %v", s.Pos())
	}
}
