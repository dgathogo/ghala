package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: the math.* scalar functions resolve with the right canonical name
// and result type, and reject the wrong argument count.

func TestResolveMathFunctions(t *testing.T) {
	tests := []struct {
		query string
		fn    string
		typ   ir.Type
	}{
		{`from users | derive { x = math.abs id }`, "std.math.abs", ir.TypeInt},
		{`from users | derive { x = math.floor id }`, "std.math.floor", ir.TypeInt},
		{`from users | derive { x = math.ceil id }`, "std.math.ceil", ir.TypeInt},
		{`from users | derive { x = math.pi }`, "std.math.pi", ir.TypeFloat},
		{`from users | derive { x = math.sqrt id }`, "std.math.sqrt", ir.TypeFloat},
		{`from users | derive { x = math.pow 2 id }`, "std.math.pow", ir.TypeFloat},
		{`from users | derive { x = math.round 2 id }`, "std.math.round", ir.TypeFloat},
		{`from users | derive { x = math.log 2 id }`, "std.math.log", ir.TypeFloat},
	}
	for _, tt := range tests {
		p := resolve(t, tt.query)
		d, ok := p.Transforms[0].(*ir.Derive)
		if !ok {
			t.Fatalf("%q: transform = %T, want *ir.Derive", tt.query, p.Transforms[0])
		}
		call, ok := d.Assignments[0].Value.(*ir.Call)
		if !ok {
			t.Fatalf("%q: value = %T, want *ir.Call", tt.query, d.Assignments[0].Value)
		}
		if call.Func != tt.fn {
			t.Errorf("%q: func = %q, want %q", tt.query, call.Func, tt.fn)
		}
		if call.Type != tt.typ {
			t.Errorf("%q: type = %v, want %v", tt.query, call.Type, tt.typ)
		}
	}
}

func TestResolveMathArity(t *testing.T) {
	for _, query := range []string{
		`from users | derive { x = math.sqrt id id }`,
		`from users | derive { x = math.pow id }`,
		`from users | derive { x = math.pi id }`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("%q: expected an arity error", query)
		}
	}
}
