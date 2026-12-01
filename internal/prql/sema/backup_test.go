package sema

import (
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/parser"
)

func TestLowerBackupLiteral(t *testing.T) {
	stmt, err := parser.ParseStatement(`backup to "snap.ghala"`)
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
	if admin.Kind != "backup" || admin.Name != "snap.ghala" || admin.ParamIndex != 0 {
		t.Errorf("admin = %#v, want kind=backup name=snap.ghala param=0", admin)
	}
}

func TestLowerBackupParam(t *testing.T) {
	stmt, err := parser.ParseStatement(`backup to $1`)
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
	if admin.Kind != "backup" || admin.Name != "" || admin.ParamIndex != 1 {
		t.Errorf("admin = %#v, want kind=backup name empty param=1", admin)
	}
}
