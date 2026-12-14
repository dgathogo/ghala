package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/parser"
)

// Contract tests for a column-level CHECK constraint at lowering time: the
// predicate is resolved against the table's columns, must be boolean, and its
// source text is carried through to the IR.

func lowerCreateTableStmt(t *testing.T, query string) (*ir.CreateTableStmt, error) {
	t.Helper()
	stmt, err := parser.ParseStatement(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	out, err := LowerStatement(stmt, nil)
	if err != nil {
		return nil, err
	}
	ct, ok := out.(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("lowered to %T, want *ir.CreateTableStmt", out)
	}
	return ct, nil
}

func TestLowerCheckConstraint(t *testing.T) {
	ct, err := lowerCreateTableStmt(t, `create table t {
		age = int check (age >= 0 && age <= 150),
		name = text check (name != '')
	}`)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	if got, want := ct.Columns[0].CheckText, "age >= 0 && age <= 150"; got != want {
		t.Errorf("age check text = %q, want %q", got, want)
	}
	if got, want := ct.Columns[1].CheckText, `name != ""`; got != want {
		t.Errorf("name check text = %q, want %q", got, want)
	}
}

func TestLowerCheckConstraintReferencesOtherColumn(t *testing.T) {
	// A check declared on one column may reference another column of the table.
	if _, err := lowerCreateTableStmt(t, `create table t {
		lo = int,
		hi = int check (hi >= lo)
	}`); err != nil {
		t.Fatalf("lower: %v", err)
	}
}

func TestLowerCheckConstraintRejectsNonBoolean(t *testing.T) {
	_, err := lowerCreateTableStmt(t, `create table t { age = int check (age + 1) }`)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}

func TestLowerCheckConstraintRejectsUnknownColumn(t *testing.T) {
	_, err := lowerCreateTableStmt(t, `create table t { age = int check (missing > 0) }`)
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("err = %v, want ErrColumnNotFound", err)
	}
}

func TestLowerCheckConstraintRejectsVolatile(t *testing.T) {
	for _, query := range []string{
		`create table t { created_at = timestamp check (created_at <= date.now) }`,
		`create table t { age = int check ((sum age) > 0) }`,
		`create table t { age = int check (age > $1) }`,
	} {
		if _, err := lowerCreateTableStmt(t, query); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for %q, got %v", query, err)
		}
	}
}
