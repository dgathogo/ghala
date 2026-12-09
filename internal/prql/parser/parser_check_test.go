package parser

import (
	"testing"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// Contract tests for a column-level `check <expr>` constraint: the predicate
// parses into an AST expression, its source text is captured verbatim, and an
// attribute after the predicate still parses.

func TestParseColumnCheck(t *testing.T) {
	stmt, err := ParseDDL(`create table t {
		age = int check (age >= 0 && age <= 150),
		name = text check (name != '')
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tbl, ok := stmt.(*ast.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.CreateTableStmt", stmt)
	}
	if tbl.Columns[0].Check == nil {
		t.Fatal("age has no check expression")
	}
	if got, want := tbl.Columns[0].CheckText, "age >= 0 && age <= 150"; got != want {
		t.Errorf("age check text = %q, want %q", got, want)
	}
	if got, want := tbl.Columns[1].CheckText, "name != ''"; got != want {
		t.Errorf("name check text = %q, want %q", got, want)
	}
}

func TestParseColumnMultipleChecks(t *testing.T) {
	stmt, err := ParseDDL(`create table t { age = int check (age >= 0) check (age <= 150) }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tbl := stmt.(*ast.CreateTableStmt)
	if got, want := tbl.Columns[0].CheckText, "(age >= 0) && (age <= 150)"; got != want {
		t.Errorf("combined check text = %q, want %q", got, want)
	}
	bin, ok := tbl.Columns[0].Check.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenAnd {
		t.Fatalf("combined check = %T, want an && BinaryExpr", tbl.Columns[0].Check)
	}
}

func TestParseColumnCheckFollowedByAttribute(t *testing.T) {
	stmt, err := ParseDDL(`create table t { age = int check (age >= 0) not_null }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tbl := stmt.(*ast.CreateTableStmt)
	if !tbl.Columns[0].NotNull {
		t.Error("not_null after check was not parsed")
	}
	if got, want := tbl.Columns[0].CheckText, "age >= 0"; got != want {
		t.Errorf("check text = %q, want %q", got, want)
	}
}

func TestParseColumnCheckErrors(t *testing.T) {
	for _, input := range []string{
		`create table t { age = int check }`,
		`create table t { age = int check age >= 0 }`,
		`create table t { age = int check (age >= ) }`,
	} {
		if _, err := ParseDDL(input); err == nil {
			t.Errorf("parse %q succeeded, want error", input)
		}
	}
}
