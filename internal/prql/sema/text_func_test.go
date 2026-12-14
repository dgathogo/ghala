package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// Contract: the text.* scalar functions lower to ir.Call with the right result
// type, and reject a wrong argument count.

func TestResolveTextFunctions(t *testing.T) {
	cases := []struct {
		query string
		fn    string
		typ   ir.Type
	}{
		{`from users | derive { x = text.lower name }`, "std.text.lower", ir.TypeText},
		{`from users | derive { x = text.upper name }`, "std.text.upper", ir.TypeText},
		{`from users | derive { x = text.length name }`, "std.text.length", ir.TypeInt},
		{`from users | derive { x = text.ltrim name }`, "std.text.ltrim", ir.TypeText},
		{`from users | derive { x = text.rtrim name }`, "std.text.rtrim", ir.TypeText},
		{`from users | derive { x = text.trim name }`, "std.text.trim", ir.TypeText},
		{`from users | derive { x = text.contains "a" name }`, "std.text.contains", ir.TypeBool},
		{`from users | derive { x = text.starts_with "a" name }`, "std.text.starts_with", ir.TypeBool},
		{`from users | derive { x = text.ends_with "a" name }`, "std.text.ends_with", ir.TypeBool},
		{`from users | derive { x = text.replace "a" "b" name }`, "std.text.replace", ir.TypeText},
		{`from users | derive { x = text.extract 1 2 name }`, "std.text.extract", ir.TypeText},
	}
	for _, tc := range cases {
		t.Run(tc.fn, func(t *testing.T) {
			p := resolve(t, tc.query)
			d, ok := p.Transforms[0].(*ir.Derive)
			if !ok {
				t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
			}
			call, ok := d.Assignments[0].Value.(*ir.Call)
			if !ok {
				t.Fatalf("value = %T, want *ir.Call", d.Assignments[0].Value)
			}
			if call.Func != tc.fn {
				t.Errorf("func = %q, want %q", call.Func, tc.fn)
			}
			if call.Type != tc.typ {
				t.Errorf("type = %v, want %v", call.Type, tc.typ)
			}
		})
	}
}

func TestResolveTextFunctionsArgCount(t *testing.T) {
	for _, tc := range []struct {
		query   string
		wantErr error
	}{
		{`from users | derive { x = text.lower name name }`, ErrInvalidArgument},
		{`from users | derive { x = text.length name name }`, ErrInvalidArgument},
		{`from users | derive { x = text.trim name name }`, ErrInvalidArgument},
		{`from users | derive { x = text.contains "a" }`, ErrInvalidArgument},
		{`from users | derive { x = text.starts_with "a" name "b" }`, ErrInvalidArgument},
		{`from users | derive { x = text.replace "a" name }`, ErrInvalidArgument},
		{`from users | derive { x = text.extract 1 name }`, ErrInvalidArgument},
		{`from users | derive { x = text.search "a" }`, ErrUnknownFunction},
	} {
		stmt, err := syntax.ParsePipeline(tc.query)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, tc.wantErr) {
			t.Errorf("%q: err = %v, want %v", tc.query, err, tc.wantErr)
		}
	}
}
