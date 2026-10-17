package sema

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: array, tuple, and function types are not column types. The
// rejection is a compile-time capability decision with a structured sentinel
// (ErrUnsupportedColumnType) whose message names the supported alternative —
// a json column for arrays, a declared composite type for tuples — so the
// script author can act on it. Valid named types (primitives, declared
// composites and enums) are never rejected.

func lowerDDL(t *testing.T, input string) error {
	t.Helper()
	stmt, err := parser.ParseDDL(input)
	if err != nil {
		t.Fatalf("parse %q: %v", input, err)
	}
	_, err = LowerStatement(stmt, declaredEnumProvider{})
	return err
}

func TestColumnTypes_ArrayRejected(t *testing.T) {
	err := lowerDDL(t, `create table t { id = int, tags = [text] }`)
	if !errors.Is(err, ErrUnsupportedColumnType) {
		t.Fatalf("array column err = %v, want ErrUnsupportedColumnType", err)
	}
	if !strings.Contains(err.Error(), "json") {
		t.Errorf("error %v does not name the json alternative", err)
	}
}

func TestColumnTypes_TupleRejected(t *testing.T) {
	err := lowerDDL(t, `create table t { id = int, pair = { a = int } }`)
	if !errors.Is(err, ErrUnsupportedColumnType) {
		t.Fatalf("tuple column err = %v, want ErrUnsupportedColumnType", err)
	}
	if !strings.Contains(err.Error(), "create type") {
		t.Errorf("error %v does not name the create-type alternative", err)
	}
}

func TestColumnTypes_FuncRejected(t *testing.T) {
	err := lowerDDL(t, `create table t { id = int, f = func int -> int }`)
	if !errors.Is(err, ErrUnsupportedColumnType) {
		t.Fatalf("func column err = %v, want ErrUnsupportedColumnType", err)
	}
}

func TestColumnTypes_CompositeFieldGated(t *testing.T) {
	// The tuple body IS the composite type body; the gate applies to each
	// field's type, not to the body itself.
	err := lowerDDL(t, `create type address { street = text, tags = [int] }`)
	if !errors.Is(err, ErrUnsupportedColumnType) {
		t.Fatalf("array composite field err = %v, want ErrUnsupportedColumnType", err)
	}

	err = lowerDDL(t, `create type address { street = text, inner = { x = int } }`)
	if !errors.Is(err, ErrUnsupportedColumnType) {
		t.Fatalf("tuple composite field err = %v, want ErrUnsupportedColumnType", err)
	}
}

// Named types — primitives and declared user types — lower unchanged.
func TestColumnTypes_NamedTypesAccepted(t *testing.T) {
	for _, input := range []string{
		`create table t { id = int, name = text, level = tier }`,
		`create type address { street = text, zip = int }`,
	} {
		if err := lowerDDL(t, input); err != nil {
			t.Errorf("%q: unexpected error %v", input, err)
		}
	}
}

// The gate fires on the offending column, not the whole statement: a valid
// table with one bad column reports the bad column's name.
func TestColumnTypes_ErrorNamesTheColumn(t *testing.T) {
	err := lowerDDL(t, `create table t { id = int, tags = [text] }`)
	if err == nil || !strings.Contains(err.Error(), "tags") {
		t.Errorf("error %v does not name the offending column", err)
	}
}
