package sema

import (
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// typeRegistry maps a PRQL type name to the front-end type. It mirrors the
// stdlib registry's shape: a name → value table built once, covering PRQL's
// `std.types` names plus the ZenithDB extensions. Declared composite and enum
// types are not here — they live in the catalog, so an unknown name resolves to
// ir.TypeUnknown rather than failing.
var typeRegistry = buildTypeRegistry()

func buildTypeRegistry() map[string]ir.Type {
	m := make(map[string]ir.Type, 16)
	add := func(t ir.Type, names ...string) {
		for _, n := range names {
			m[n] = t
		}
	}

	// PRQL's std.types primitives.
	add(ir.TypeInt, "int")
	add(ir.TypeFloat, "float")
	add(ir.TypeBool, "bool")
	add(ir.TypeText, "text")
	add(ir.TypeDate, "date")
	add(ir.TypeTime, "time")
	add(ir.TypeTimestamp, "timestamp")

	// PRQL's composite type constructors. `func`, `relation`, and `transform`
	// have no single front-end value type.
	add(ir.TypeArray, "array")
	add(ir.TypeRange, "range")
	add(ir.TypeUnknown, "func", "relation", "transform")

	// ZenithDB extensions. `jsonb` is the storage encoding of `json`, not a
	// separate front-end name.
	add(ir.TypeUUID, "uuid")
	add(ir.TypeJSON, "json")
	add(ir.TypeBlob, "blob")

	return m
}

// lookupType resolves a type name against the registry. It reports false for an
// unknown name.
func lookupType(name string) (ir.Type, bool) {
	t, ok := typeRegistry[strings.ToLower(name)]
	return t, ok
}

// resolveTypeName maps a type expression to the front-end type. A named type
// resolves through the registry; any other type expression (array, tuple, func)
// has no single front-end type.
func resolveTypeName(typ ast.TypeExpr) ir.Type {
	named, ok := typ.(*ast.NamedType)
	if !ok {
		return ir.TypeUnknown
	}
	if t, ok := lookupType(named.Name); ok {
		return t
	}
	return ir.TypeUnknown
}

// typeNameOf returns the declared name of a named type expression, or the empty
// string for any other type expression. It is carried across the seam so the
// backend can resolve user-defined types by identity without re-parsing.
func typeNameOf(typ ast.TypeExpr) string {
	if named, ok := typ.(*ast.NamedType); ok {
		return named.Name
	}
	return ""
}
