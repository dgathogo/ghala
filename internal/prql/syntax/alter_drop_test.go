package syntax

import (
	"testing"
)

func TestParseAlterDropColumn(t *testing.T) {
	stmt, err := ParseStatement("alter table users drop column age")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	at, ok := stmt.(*AlterTableStmt)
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
