package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func TestLowerBackupLiteral(t *testing.T) {
	stmt, err := parser.ParseStatement(`backup to "snap.zdb"`)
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
	if admin.Kind != "backup" || admin.Name != "snap.zdb" || admin.ParamIndex != 0 {
		t.Errorf("admin = %#v, want kind=backup name=snap.zdb param=0", admin)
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
