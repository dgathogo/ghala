package sema

import (
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

func TestLowerAlterDropColumn(t *testing.T) {
	stmt, err := syntax.ParseStatement("alter table users drop column age")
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
