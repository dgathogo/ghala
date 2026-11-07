package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
)

func TestParseSavepoint(t *testing.T) {
	stmt, err := ParseStatement("savepoint s1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sp, ok := stmt.(*ast.SavepointStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ast.SavepointStmt", stmt)
	}
	if sp.Name != "s1" {
		t.Errorf("name = %q, want s1", sp.Name)
	}
}

func TestParseRollbackTo(t *testing.T) {
	stmt, err := ParseStatement("rollback to s1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rb, ok := stmt.(*ast.RollbackStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ast.RollbackStmt", stmt)
	}
	if rb.To != "s1" {
		t.Errorf("to = %q, want s1", rb.To)
	}
}

func TestParseRollbackFull(t *testing.T) {
	stmt, err := ParseStatement("rollback")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rb, ok := stmt.(*ast.RollbackStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ast.RollbackStmt", stmt)
	}
	if rb.To != "" {
		t.Errorf("to = %q, want empty (full rollback)", rb.To)
	}
}
