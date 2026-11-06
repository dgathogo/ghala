package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: a `case` expression lowers to an ir.Case whose branches are
// resolved in order, and an empty case is rejected.

func TestResolveCase(t *testing.T) {
	p := resolve(t, `from users | derive { x = case [id > 10 => "big", true => "small"] }`)
	d, ok := p.Transforms[0].(*ir.Derive)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
	}
	c, ok := d.Assignments[0].Value.(*ir.Case)
	if !ok {
		t.Fatalf("value = %T, want *ir.Case", d.Assignments[0].Value)
	}
	if len(c.Branches) != 2 {
		t.Fatalf("branches = %d, want 2", len(c.Branches))
	}
	if c.Type != ir.TypeText {
		t.Errorf("type = %v, want text", c.Type)
	}
}

func TestResolveCaseEmpty(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | derive { x = case [] }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Fatal("expected an error for an empty case")
	}
}
