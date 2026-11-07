package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func TestLowerAlterDropColumn(t *testing.T) {
	stmt, err := parser.ParseStatement("alter table users drop column age")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	at, ok := out.(*ir.AlterTableStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.AlterTableStmt", out)
	}
	if at.Drop != "age" {
		t.Errorf("drop = %q, want age", at.Drop)
	}
}
