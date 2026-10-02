package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Contract tests for custom type DDL parsing and null-check expressions:
//   - create type bodies follow PRQL (`{ … }`, `=` separators) and case-fold names
//   - drop type and drop enum statements with case-folding
//   - create table rejection of dotted column names
//   - is null and is not null expressions with proper precedence

func TestParseCreateTypeBody(t *testing.T) {
	stmt, err := ParseDDL(`
create type Address {
  Street = string,
  City = string,
  Zip = int64
}
`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	createType, ok := stmt.(*ast.CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTypeStmt, got %T", stmt)
	}

	if createType.Name != "address" {
		t.Errorf("expected type name 'address', got %q", createType.Name)
	}

	tup, ok := createType.Type.(*ast.TupleType)
	if !ok {
		t.Fatalf("type = %T, want *ast.TupleType", createType.Type)
	}
	if len(tup.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(tup.Fields))
	}

	expected := []ast.TypeField{
		{Name: "street", Type: &ast.NamedType{Name: "string"}},
		{Name: "city", Type: &ast.NamedType{Name: "string"}},
		{Name: "zip", Type: &ast.NamedType{Name: "int64"}},
	}

	for i, want := range expected {
		got := tup.Fields[i]
		if got.Name != want.Name || got.Type.String() != want.Type.String() {
			t.Errorf("field %d: got %+v, want %+v", i, got, want)
		}
	}
}

func TestParseDropTypeAndEnum(t *testing.T) {
	// drop type
	stmt, err := ParseDDL(`drop type Address`)
	if err != nil {
		t.Fatalf("unexpected error parsing drop type: %v", err)
	}
	dropType, ok := stmt.(*ast.DropTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.DropTypeStmt, got %T", stmt)
	}
	if dropType.Name != "address" {
		t.Errorf("expected folded name 'address', got %q", dropType.Name)
	}

	// drop enum
	stmt, err = ParseDDL(`drop enum UserRole`)
	if err != nil {
		t.Fatalf("unexpected error parsing drop enum: %v", err)
	}
	dropEnum, ok := stmt.(*ast.DropEnumStmt)
	if !ok {
		t.Fatalf("expected *ast.DropEnumStmt, got %T", stmt)
	}
	if dropEnum.Name != "userrole" {
		t.Errorf("expected folded name 'userrole', got %q", dropEnum.Name)
	}
}

func TestParseCreateTableRejectsDottedColumnNames(t *testing.T) {
	// Dotted column names in table definitions must be rejected because flattening
	// is internal; logical columns cannot use dotted names.
	_, err := ParseDDL(`
create table users {
  id = int64 primary_key,
  location.zip = int64
}
`)
	if err == nil {
		t.Fatal("expected error when column name contains a dot")
	}
}

func TestParseNullComparison(t *testing.T) {
	// PRQL expresses nullness with `== null` / `!= null`.
	tests := []struct {
		input string
		op    token.Type
	}{
		{"x == null", token.TokenEq},
		{"x != null", token.TokenNeq},
		{"location.zip == null", token.TokenEq},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			expr, err := ParseExpr(tc.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			bin, ok := expr.(*ast.BinaryExpr)
			if !ok || bin.Op != tc.op {
				t.Fatalf("expected a %v binary, got %T", tc.op, expr)
			}
			lit, ok := bin.Right.(*ast.LiteralExpr)
			if !ok || lit.Value != "null" {
				t.Fatalf("expected a null literal on the right, got %T", bin.Right)
			}
		})
	}
}

func TestParseIsNullRejected(t *testing.T) {
	// `is null` is not PRQL; `is` is an ordinary identifier, so this parses as
	// a function application and fails at resolution rather than as a null test.
	expr, err := ParseExpr("x is null")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := expr.(*ast.CallExpr); !ok {
		t.Fatalf("expected `x is null` to parse as a call, got %T", expr)
	}
}
