package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func TestLowerSavepoint(t *testing.T) {
	stmt, err := parser.ParseStatement("savepoint s1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	admin, ok := out.(*ir.AdminStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.AdminStmt", out)
	}
	if admin.Kind != "savepoint" || admin.Name != "s1" {
		t.Errorf("admin = %#v, want kind=savepoint name=s1", admin)
	}
}

func TestLowerRollbackTo(t *testing.T) {
	stmt, err := parser.ParseStatement("rollback to s1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	admin, ok := out.(*ir.AdminStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.AdminStmt", out)
	}
	if admin.Kind != "rollback_to" || admin.Name != "s1" {
		t.Errorf("admin = %#v, want kind=rollback_to name=s1", admin)
	}
}

func TestLowerRollbackFull(t *testing.T) {
	stmt, err := parser.ParseStatement("rollback")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	admin, ok := out.(*ir.AdminStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.AdminStmt", out)
	}
	if admin.Kind != "rollback" || admin.Name != "" {
		t.Errorf("admin = %#v, want kind=rollback name empty", admin)
	}
}
