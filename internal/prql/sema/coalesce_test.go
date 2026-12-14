package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

// Contract: coalesce(a, b, …) lowers to a left-associative chain of the `??`
// operator, which already short-circuits on null.

func TestResolveCoalesce(t *testing.T) {
	p := resolve(t, `from users | derive { x = coalesce name "anon" }`)
	d := p.Transforms[0].(*ir.Derive)
	bin, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok {
		t.Fatalf("value = %T, want *ir.Binary", d.Assignments[0].Value)
	}
	if bin.Op != token.TokenCoalesce {
		t.Fatalf("op = %v, want ??", bin.Op)
	}
	if bin.Type != ir.TypeText {
		t.Fatalf("type = %v, want text", bin.Type)
	}
}

func TestResolveCoalesceFolds(t *testing.T) {
	p := resolve(t, `from users | derive { x = coalesce name "a" "b" }`)
	d := p.Transforms[0].(*ir.Derive)
	outer, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok || outer.Op != token.TokenCoalesce {
		t.Fatalf("outer = %#v, want ??", d.Assignments[0].Value)
	}
	inner, ok := outer.Left.(*ir.Binary)
	if !ok || inner.Op != token.TokenCoalesce {
		t.Fatalf("inner = %#v, want ??", outer.Left)
	}
}

func TestResolveCoalesceArgCount(t *testing.T) {
	stmt, err := syntax.ParsePipeline(`from users | derive { x = coalesce name }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}
