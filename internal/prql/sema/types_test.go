package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// Contract tests for the type registry. It maps PRQL's `std.types` names plus
// the ZenithDB extensions to the front-end type, and is what resolves type names
// in type positions.

func TestLookupType(t *testing.T) {
	tests := []struct {
		name string
		want ir.Type
	}{
		{"int", ir.TypeInt},
		{"float", ir.TypeFloat},
		{"bool", ir.TypeBool},
		{"text", ir.TypeText},
		{"date", ir.TypeDate},
		{"time", ir.TypeTime},
		{"timestamp", ir.TypeTimestamp},
		{"array", ir.TypeArray},
		{"range", ir.TypeRange},
		{"uuid", ir.TypeUUID},
		{"json", ir.TypeJSON},
		{"blob", ir.TypeBlob},
		{"INT", ir.TypeInt}, // names are case-insensitive
	}
	for _, tt := range tests {
		got, ok := lookupType(tt.name)
		if !ok || got != tt.want {
			t.Errorf("lookupType(%q) = (%v, %v), want (%v, true)", tt.name, got, ok, tt.want)
		}
	}

	for _, name := range []string{"nope", "decimal", ""} {
		if got, ok := lookupType(name); ok {
			t.Errorf("lookupType(%q) = (%v, true), want unknown", name, got)
		}
	}
}

func TestResolveTypeName(t *testing.T) {
	// A named type resolves through the registry; a non-named type expression
	// (array, tuple, func) has no single front-end type.
	if got := resolveTypeName(&ast.NamedType{Name: "uuid"}); got != ir.TypeUUID {
		t.Errorf("resolveTypeName(uuid) = %v, want uuid", got)
	}
	if got := resolveTypeName(&ast.NamedType{Name: "Address"}); got != ir.TypeUnknown {
		t.Errorf("resolveTypeName(Address) = %v, want unknown (a declared type)", got)
	}
}

func TestLowerStatementResolvesExtensionTypes(t *testing.T) {
	out, ok := lower(t, `create table users { id = uuid, doc = json, at = time }`).(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTableStmt", out)
	}
	want := []ir.Type{ir.TypeUUID, ir.TypeJSON, ir.TypeTime}
	for i, w := range want {
		if out.Columns[i].Type != w {
			t.Errorf("column %d type = %v, want %v", i, out.Columns[i].Type, w)
		}
	}
}
