package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Contract tests for custom type DDL parsing and null-check expressions:
//   - create type field attributes (not_null) and case-folding
//   - drop type and drop enum statements with case-folding
//   - create table rejection of dotted column names
//   - is null and is not null expressions with proper precedence

func TestParseCreateTypeFieldAttributes(t *testing.T) {
	stmt, err := ParseDDL(`
create type Address [
  Street: string,
  City: string not_null,
  Zip: int64
]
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

	if len(createType.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(createType.Fields))
	}

	expected := []ast.TypeField{
		{Name: "street", Type: "string", NotNull: false},
		{Name: "city", Type: "string", NotNull: true},
		{Name: "zip", Type: "int64", NotNull: false},
	}

	for i, want := range expected {
		got := createType.Fields[i]
		if got.Name != want.Name || got.Type != want.Type || got.NotNull != want.NotNull {
			t.Errorf("field %d: got %+v, want %+v", i, got, want)
		}
	}
}

func TestParseCreateTypeRejectsUnsupportedAttributes(t *testing.T) {
	// Composite fields only support not_null, not primary_key or unique
	_, err := ParseDDL(`create type Point [ x: int64 primary_key, y: int64 ]`)
	if err == nil {
		t.Fatal("expected error parsing primary_key on composite type field")
	}

	_, err = ParseDDL(`create type Point [ x: int64 unique, y: int64 ]`)
	if err == nil {
		t.Fatal("expected error parsing unique on composite type field")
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
create table users [
  id: int64 primary_key,
  location.zip: int64
]
`)
	if err == nil {
		t.Fatal("expected error when column name contains a dot")
	}
}

func TestParseIsNullExpressions(t *testing.T) {
	tests := []struct {
		input   string
		isNot   bool
		ident   string
		dotted  bool
		dotPart string
	}{
		{input: "x is null", isNot: false, ident: "x"},
		{input: "x is not null", isNot: true, ident: "x"},
		{input: "location.zip is null", isNot: false, ident: "location", dotted: true, dotPart: "zip"},
		{input: "location.zip is not null", isNot: true, ident: "location", dotted: true, dotPart: "zip"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			expr, err := ParseExpr(tc.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			isNull, ok := expr.(*ast.IsNullExpr)
			if !ok {
				t.Fatalf("expected *ast.IsNullExpr, got %T", expr)
			}

			if isNull.Not != tc.isNot {
				t.Errorf("expected Not=%v, got %v", tc.isNot, isNull.Not)
			}

			if tc.dotted {
				fa, ok := isNull.Expr.(*ast.FieldAccessExpr)
				if !ok {
					t.Fatalf("expected *ast.FieldAccessExpr, got %T", isNull.Expr)
				}
				if fa.Field != tc.dotPart {
					t.Errorf("expected field %q, got %q", tc.dotPart, fa.Field)
				}
			} else {
				id, ok := isNull.Expr.(*ast.IdentExpr)
				if !ok {
					t.Fatalf("expected *ast.IdentExpr, got %T", isNull.Expr)
				}
				if id.Name != tc.ident {
					t.Errorf("expected ident %q, got %q", tc.ident, id.Name)
				}
			}
		})
	}
}

func TestParseIsNullPrecedence(t *testing.T) {
	// a == 1 and b is null -> (a == 1) and (b is null)
	expr, err := ParseExpr("a == 1 and b is null")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenAnd {
		t.Fatalf("expected top-level and, got %T (%v)", expr, bin)
	}
	if _, ok := bin.Left.(*ast.BinaryExpr); !ok {
		t.Errorf("expected left to be ast.BinaryExpr, got %T", bin.Left)
	}
	if _, ok := bin.Right.(*ast.IsNullExpr); !ok {
		t.Errorf("expected right to be ast.IsNullExpr, got %T", bin.Right)
	}

	// not (x is null) -> ast.UnaryExpr(not, ast.IsNullExpr(x))
	expr, err = ParseExpr("not (x is null)")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok || unary.Op != token.TokenNot {
		t.Fatalf("expected top-level not, got %T", expr)
	}
	if _, ok := unary.Expr.(*ast.IsNullExpr); !ok {
		t.Errorf("expected operand to be ast.IsNullExpr, got %T", unary.Expr)
	}

	// not x is null -> (not x) is null (unary not binds tighter than infix is null)
	expr, err = ParseExpr("not x is null")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	isNull, ok := expr.(*ast.IsNullExpr)
	if !ok {
		t.Fatalf("expected ast.IsNullExpr, got %T", expr)
	}
	if _, ok := isNull.Expr.(*ast.UnaryExpr); !ok {
		t.Errorf("expected inner expression to be ast.UnaryExpr, got %T", isNull.Expr)
	}
}

func TestParseIsNullSyntaxErrors(t *testing.T) {
	// 'is' followed by something other than 'null' or 'not null' must fail
	badExprs := []string{
		"x is",
		"x is 5",
		"x is not",
		"x is not 5",
	}

	for _, input := range badExprs {
		t.Run(input, func(t *testing.T) {
			_, err := ParseExpr(input)
			if err == nil {
				t.Fatalf("expected parse error for %q", input)
			}
		})
	}
}
