package sema

import (
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// Contract: the date.* scalar functions resolve with the right canonical name
// and result type, `date.diff` validates its string-literal unit, and the wrong
// argument count is rejected.

func TestResolveDateFunctions(t *testing.T) {
	cases := []struct {
		query string
		fn    string
		typ   ir.Type
	}{
		{`from users | derive { x = date.trunc "day" date.now }`, "std.date.trunc", ir.TypeTimestamp},
		{`from users | derive { x = date.diff "day" date.now date.now }`, "std.date.diff", ir.TypeInt},
		{`from users | derive { x = date.to_text "%Y" date.now }`, "std.date.to_text", ir.TypeText},
		{`from users | derive { x = prql.version }`, "std.prql.version", ir.TypeText},
	}
	for _, tc := range cases {
		p := resolve(t, tc.query)
		d, ok := p.Transforms[0].(*ir.Derive)
		if !ok {
			t.Fatalf("%q: transform = %T, want *ir.Derive", tc.query, p.Transforms[0])
		}
		call, ok := d.Assignments[0].Value.(*ir.Call)
		if !ok {
			t.Fatalf("%q: value = %T, want *ir.Call", tc.query, d.Assignments[0].Value)
		}
		if call.Func != tc.fn {
			t.Errorf("%q: func = %q, want %q", tc.query, call.Func, tc.fn)
		}
		if call.Type != tc.typ {
			t.Errorf("%q: type = %v, want %v", tc.query, call.Type, tc.typ)
		}
	}
}

func TestResolveDateDiffUnit(t *testing.T) {
	// The unit must be a quoted string literal matching date.trunc.
	p := resolve(t, `from users | derive { x = date.diff "day" date.now date.now }`)
	d := p.Transforms[0].(*ir.Derive)
	call := d.Assignments[0].Value.(*ir.Call)
	lit, ok := call.Args[0].Value.(*ir.Literal)
	if !ok {
		t.Fatalf("unit = %T, want *ir.Literal", call.Args[0].Value)
	}
	if lit.Value != "day" || lit.Type != ir.TypeText {
		t.Fatalf("unit = %v (%v), want day (text)", lit.Value, lit.Type)
	}
}

func TestResolveDateFunctionsArgCount(t *testing.T) {
	for _, query := range []string{
		`from users | derive { x = date.trunc "day" }`,
		`from users | derive { x = date.diff "day" date.now }`,
		`from users | derive { x = date.diff day date.now date.now }`,
		`from users | derive { x = date.to_text "%Y" date.now date.now }`,
		`from users | derive { x = prql.version date.now }`,
		`from users | derive { x = date.diff 1 date.now date.now }`,
	} {
		stmt, err := syntax.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("%q: expected an error", query)
		}
	}
}
