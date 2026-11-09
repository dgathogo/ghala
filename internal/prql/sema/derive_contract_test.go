package sema

// Contract tests for the derive let-binding contract:
//
//   - Sequential visibility: each assignment resolves against the frame as
//     extended by the assignments before it, so a later assignment can
//     reference an earlier one by name.
//   - Shadowing = replace in place: an assignment whose name matches an
//     earlier binding or a frame column re-binds it at its existing
//     position; the frame never holds two same-named columns, and the
//     column order only ever grows at the end.
//   - Bare shorthand `derive { id }` is identity re-binding: the assignment
//     is named after the referenced column.
//   - An unnamed argument with no inferable name errors loudly; a nameless
//     column never reaches the frame.

import (
	"errors"
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func resolveDerivePipeline(t *testing.T, query string) *ir.Pipeline {
	t.Helper()
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	p, err := Resolve(stmt, usersProvider())
	if err != nil {
		t.Fatalf("resolve %q: %v", query, err)
	}
	return p
}

// lastSelect returns the pipeline's final Select transform.
func lastSelect(t *testing.T, p *ir.Pipeline) *ir.Select {
	t.Helper()
	for _, v := range slices.Backward(p.Transforms) {
		if sel, ok := v.(*ir.Select); ok {
			return sel
		}
	}
	t.Fatal("pipeline has no select transform")
	return nil
}

func TestDerive_SequentialVisibility(t *testing.T) {
	// users frame: id(0), name(1), location(2); derive appends a(3), b(4).
	p := resolveDerivePipeline(t, `from users | derive { a = id, b = a + 1 } | select { b }`)

	sel := lastSelect(t, p)
	if len(sel.Fields) != 1 {
		t.Fatalf("select fields = %d, want 1", len(sel.Fields))
	}
	ref, ok := sel.Fields[0].(*ir.ColumnRef)
	if !ok {
		t.Fatalf("select field = %T, want ColumnRef", sel.Fields[0])
	}
	if ref.Index != 4 || ref.Name != "b" {
		t.Fatalf("select of b = ColumnRef{index:%d, name:%q}, want {4 b}", ref.Index, ref.Name)
	}
}

func TestDerive_ShadowingReplacesInPlace(t *testing.T) {
	// Re-binding id must not create a second id column: the frame keeps its
	// width and order, so the downstream select sees id at index 0 and name
	// at index 1.
	p := resolveDerivePipeline(t, `from users | derive { id = id + 1 } | select { id, name }`)

	sel := lastSelect(t, p)
	if len(sel.Fields) != 2 {
		t.Fatalf("select fields = %d, want 2", len(sel.Fields))
	}
	idRef, ok := sel.Fields[0].(*ir.ColumnRef)
	if !ok || idRef.Index != 0 || idRef.Name != "id" {
		t.Fatalf("select field 0 = %#v, want ColumnRef{0, id} (re-bound in place)", sel.Fields[0])
	}
	nameRef, ok := sel.Fields[1].(*ir.ColumnRef)
	if !ok || nameRef.Index != 1 || nameRef.Name != "name" {
		t.Fatalf("select field 1 = %#v, want ColumnRef{1, name} (order unchanged)", sel.Fields[1])
	}
}

func TestDerive_BareShorthandIsIdentityRebinding(t *testing.T) {
	p := resolveDerivePipeline(t, `from users | derive { id } | select { id }`)

	derive, ok := p.Transforms[0].(*ir.Derive)
	if !ok {
		t.Fatalf("transform 0 = %T, want Derive", p.Transforms[0])
	}
	if len(derive.Assignments) != 1 {
		t.Fatalf("assignments = %d, want 1", len(derive.Assignments))
	}
	if got := derive.Assignments[0].Name; got != "id" {
		t.Fatalf("bare shorthand assignment name = %q, want %q (identity re-binding)", got, "id")
	}
}

func TestDerive_UnnamedArgWithoutInferableNameErrors(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | derive (id + 1)`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unnamed derive argument with no inferable name = %v, want ErrInvalidArgument", err)
	}

	// A bare column as an unnamed argument infers its name.
	p := resolveDerivePipeline(t, `from users | derive (id)`)
	derive, ok := p.Transforms[0].(*ir.Derive)
	if !ok {
		t.Fatalf("transform 0 = %T, want Derive", p.Transforms[0])
	}
	if got := derive.Assignments[0].Name; got != "id" {
		t.Fatalf("unnamed bare-column assignment name = %q, want %q", got, "id")
	}
}

func TestDerive_DuplicateAssignmentLaterWins(t *testing.T) {
	// Two bindings of the same name in one derive: the later binding wins,
	// and the frame holds one x column typed by the winning value.
	p := resolveDerivePipeline(t, `from users | derive { x = id, x = name } | select { x }`)

	sel := lastSelect(t, p)
	ref, ok := sel.Fields[0].(*ir.ColumnRef)
	if !ok {
		t.Fatalf("select field = %T, want ColumnRef", sel.Fields[0])
	}
	if ref.Type != ir.TypeText {
		t.Fatalf("x type = %v, want text (the later binding's value decides)", ref.Type)
	}
}
