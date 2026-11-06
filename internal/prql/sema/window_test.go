package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func TestDeriveWindowFunctions(t *testing.T) {
	stmt, err := parser.ParsePipeline(
		`from users | sort { id } | derive { rn = row_number, total = sum id, prev = lag name }`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := Resolve(stmt, usersProvider())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	win, ok := p.Transforms[1].(*ir.Window)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Window", p.Transforms[1])
	}
	if len(win.Assignments) != 3 {
		t.Fatalf("assignments = %d, want 3", len(win.Assignments))
	}
	// The window columns are appended to the input frame, typed.
	wantTypes := []ir.Type{ir.TypeInt, ir.TypeInt, ir.TypeText}
	for i, want := range wantTypes {
		got := p.Columns[len(p.Columns)-3+i]
		if got.Type != want {
			t.Errorf("column %q type = %s, want %s", got.Name, got.Type, want)
		}
	}
}

func TestDeriveWindowUnsupported(t *testing.T) {
	for _, q := range []string{
		`from users | derive { r = rank id }`,
		`from users | derive { r = all id }`,
		`from users | derive { r = row_number 5 }`,
	} {
		stmt, err := parser.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrUnimplemented) &&
			!errors.Is(err, ErrInvalidArgument) {
			t.Errorf("resolve %q: err = %v, want ErrUnimplemented/ErrInvalidArgument", q, err)
		}
	}
}
