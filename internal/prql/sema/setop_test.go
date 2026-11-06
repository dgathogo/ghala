package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: `append`, `remove`, and `intersect` lower to an ir.SetOp carrying
// the right-hand pipeline, and a column-count mismatch is rejected.

func TestResolveSetOps(t *testing.T) {
	cases := []struct {
		query  string
		kind   string
		byName bool
	}{
		{`from users | append users`, "append", false},
		{`from users | append by:name users`, "append", true},
		{`from users | remove users`, "remove", false},
		{`from users | intersect users`, "intersect", false},
	}
	for _, tc := range cases {
		p := resolve(t, tc.query)
		s, ok := p.Transforms[0].(*ir.SetOp)
		if !ok {
			t.Fatalf("%q: transform = %T, want *ir.SetOp", tc.query, p.Transforms[0])
		}
		if s.Kind != tc.kind {
			t.Errorf("%q: kind = %q, want %q", tc.query, s.Kind, tc.kind)
		}
		if s.ByName != tc.byName {
			t.Errorf("%q: by_name = %t, want %t", tc.query, s.ByName, tc.byName)
		}
		if s.Relation == nil {
			t.Errorf("%q: relation is nil", tc.query)
		}
	}
}

func TestResolveSetOpColumnMismatch(t *testing.T) {
	// users has three columns, profiles two.
	for _, query := range []string{
		`from users | append profiles`,
		`from users | remove profiles`,
		`from users | intersect profiles`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("%q: expected a column-count error", query)
		}
	}
}
