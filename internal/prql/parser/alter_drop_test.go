package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
)

func TestParseAlterDropColumn(t *testing.T) {
	stmt, err := ParseStatement("alter table users drop column age")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	at, ok := stmt.(*ast.AlterTableStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ast.AlterTableStmt", stmt)
	}
	if at.Drop != "age" {
		t.Errorf("drop = %q, want age", at.Drop)
	}
	if at.Add != nil {
		t.Errorf("add = %#v, want nil", at.Add)
	}
}
