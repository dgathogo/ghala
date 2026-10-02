package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
)

// Contract tests for `type` / `enum` declarations. A bare `type` / `enum` is a
// pure PRQL declaration; `create type` / `create enum` is the ZenithDB DDL verb
// that persists to the catalog. The body follows PRQL: `{ … }` with `=`
// separators, and enum members carry explicit integer values.

func TestParseBareTypeDeclaration(t *testing.T) {
	stmt, err := ParseStatement("type Address = { street = text, zip = int }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	typ, ok := stmt.(*ast.CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTypeStmt, got %T", stmt)
	}
	if typ.Name != "address" {
		t.Errorf("name = %q, want %q", typ.Name, "address")
	}
	if typ.Create {
		t.Error("a bare type declaration must not be marked create")
	}
	if len(typ.Fields) != 2 || typ.Fields[0].Name != "street" || typ.Fields[0].Type != "text" {
		t.Fatalf("fields = %#v, want street = text and zip = int", typ.Fields)
	}
	if typ.Fields[1].Name != "zip" || typ.Fields[1].Type != "int" {
		t.Fatalf("field 1 = %#v, want zip = int", typ.Fields[1])
	}
	if _, ok := typ.Type.(*ast.TupleType); !ok {
		t.Errorf("type = %T, want *ast.TupleType", typ.Type)
	}
}

func TestParseCreateTypeDeclaration(t *testing.T) {
	stmt, err := ParseDDL("create type Address { street = text, zip = int }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	typ, ok := stmt.(*ast.CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTypeStmt, got %T", stmt)
	}
	if typ.Name != "address" || !typ.Create {
		t.Fatalf("got %#v, want a create type declaration named address", typ)
	}
	if len(typ.Fields) != 2 || typ.Fields[0].Type != "text" || typ.Fields[1].Type != "int" {
		t.Fatalf("fields = %#v, want street = text and zip = int", typ.Fields)
	}
}

func TestParseTypeAlias(t *testing.T) {
	// A bare `type` may alias any type expression, not just a tuple.
	stmt, err := ParseStatement("type array_of_int = [int]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	typ := stmt.(*ast.CreateTypeStmt)
	arr, ok := typ.Type.(*ast.ArrayType)
	if !ok {
		t.Fatalf("type = %T, want *ast.ArrayType", typ.Type)
	}
	if elem, ok := arr.Elem.(*ast.NamedType); !ok || elem.Name != "int" {
		t.Fatalf("elem = %#v, want named int", arr.Elem)
	}
	if typ.Fields != nil {
		t.Errorf("fields = %#v, want none for a non-tuple alias", typ.Fields)
	}
}

func TestParseBareEnumDeclaration(t *testing.T) {
	stmt, err := ParseStatement("enum UserRole { admin = 0, member = 1, guest = 2 }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	enum, ok := stmt.(*ast.CreateEnumStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateEnumStmt, got %T", stmt)
	}
	if enum.Name != "userrole" {
		t.Errorf("name = %q, want %q", enum.Name, "userrole")
	}
	if enum.Create {
		t.Error("a bare enum declaration must not be marked create")
	}
	want := []ast.EnumMember{{Name: "admin", Value: 0}, {Name: "member", Value: 1}, {Name: "guest", Value: 2}}
	if len(enum.Members) != len(want) {
		t.Fatalf("members = %#v, want %#v", enum.Members, want)
	}
	for i, w := range want {
		if enum.Members[i] != w {
			t.Errorf("member %d = %#v, want %#v", i, enum.Members[i], w)
		}
	}
	if len(enum.Values) != 3 || enum.Values[0] != "admin" || enum.Values[2] != "guest" {
		t.Errorf("values = %#v, want the member names in order", enum.Values)
	}
}

func TestParseCreateEnumDeclaration(t *testing.T) {
	stmt, err := ParseDDL("create enum UserRole { admin = 0, member = 1 }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	enum, ok := stmt.(*ast.CreateEnumStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateEnumStmt, got %T", stmt)
	}
	if enum.Name != "userrole" || !enum.Create {
		t.Fatalf("got %#v, want a create enum declaration named userrole", enum)
	}
	if len(enum.Members) != 2 || enum.Members[1].Name != "member" || enum.Members[1].Value != 1 {
		t.Fatalf("members = %#v, want admin = 0 and member = 1", enum.Members)
	}
}

func TestParseTypeDeclErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
		ddl   bool
	}{
		{"bare type missing equals", "type Address { street = text }", false},
		{"bare type missing name", "type = { a = int }", false},
		{"bare type missing body", "type Address =", false},
		{"create type missing body", "create type Address", true},
		{"create type unclosed body", "create type Address { street = text", true},
		{"bare enum missing body", "enum UserRole", false},
		{"enum member missing value", "enum UserRole { admin }", false},
		{"enum member non-integer value", "enum UserRole { admin = text }", false},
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
