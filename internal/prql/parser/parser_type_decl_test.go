package parser

import (
	"testing"

	"ghala.dev/internal/prql/ast"
)

// Contract tests for `create type` / `create enum` declarations in PRQL v1.0.

func TestParseCreateTypeDeclaration(t *testing.T) {
	stmt, err := ParseDDL("create type Address = { street = text, zip = int }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	typ, ok := stmt.(*ast.CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTypeStmt, got %T", stmt)
	}
	if typ.Name != "address" {
		t.Fatalf("got %#v, want a create type declaration named address", typ)
	}
	tup, ok := typ.Type.(*ast.TupleType)
	if !ok {
		t.Fatalf("type = %T, want *ast.TupleType", typ.Type)
	}
	if len(tup.Fields) != 2 || tup.Fields[0].Type.String() != "text" ||
		tup.Fields[1].Type.String() != "int" {
		t.Fatalf("fields = %#v, want street = text and zip = int", tup.Fields)
	}
}

func TestParseCreateEnumDeclaration(t *testing.T) {
	stmt, err := ParseDDL("create enum UserRole { admin = 0, member = 1, neg = -1 }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	enum, ok := stmt.(*ast.CreateEnumStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateEnumStmt, got %T", stmt)
	}
	if enum.Name != "userrole" {
		t.Fatalf("got %#v, want a create enum declaration named userrole", enum)
	}
	if len(enum.Members) != 3 || enum.Members[1].Name != "member" || enum.Members[1].Value != 1 ||
		enum.Members[2].Value != -1 {
		t.Fatalf("members = %#v, want admin = 0, member = 1, neg = -1", enum.Members)
	}
}

func TestParseTypeDeclErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
		ddl   bool
	}{
		{"bare type rejected", "type Address = { street = text }", false},
		{"bare enum rejected", "enum UserRole { admin = 0 }", false},
		{"create type missing equals", "create type Address { street = text }", true},
		{"create type missing body", "create type Address =", true},
		{"create type non-struct body", "create type Address = int", true},
		{"create type unnamed field", "create type Address = { text }", true},
		{"create type unclosed body", "create type Address = { street = text", true},
		{"enum member missing value", "create enum UserRole { admin }", true},
		{"enum member non-integer value", "create enum UserRole { admin = text }", true},
		{"create enum unclosed body", "create enum UserRole { admin = 0", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			if tt.ddl {
				_, err = ParseDDL(tt.input)
			} else {
				_, err = ParseStatement(tt.input)
			}
			if err == nil {
				t.Fatalf("expected error for %q", tt.input)
			}
		})
	}
}
