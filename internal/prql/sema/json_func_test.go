package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func TestResolveJSONFunctions(t *testing.T) {
	queries := []string{
		`from users | derive { x = json.get "$.a" name }`,
		`from users | derive { x = (name | json.get "$.a") }`,
	}
	for _, q := range queries {
		p := resolve(t, q)
		d, ok := p.Transforms[0].(*ir.Derive)
		if !ok {
			t.Fatalf("%q: transform = %T, want *ir.Derive", q, p.Transforms[0])
		}
		call, ok := d.Assignments[0].Value.(*ir.Call)
		if !ok {
			t.Fatalf("%q: value = %T, want *ir.Call", q, d.Assignments[0].Value)
		}
		if call.Func != "std.json.get" {
			t.Errorf("%q: func = %q, want std.json.get", q, call.Func)
		}
		if call.Type != ir.TypeUnknown {
			t.Errorf("%q: type = %v, want TypeUnknown", q, call.Type)
		}
	}
}

func TestResolveJSONFunctionsArgCount(t *testing.T) {
	for _, q := range []string{
		`from users | derive { x = json.get "$.a" }`,
		`from users | derive { x = json.get "$.a" name "extra" }`,
	} {
		stmt, err := parser.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q: err = %v, want ErrInvalidArgument", q, err)
		}
	}
}
