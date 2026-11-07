package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// numericProvider is a two-integer table for late-binding arithmetic tests.
func numericProvider() fakeProvider {
	return fakeProvider{
		"nums": {
			{Name: "a", Type: ir.TypeInt},
			{Name: "b", Type: ir.TypeInt},
		},
	}
}

// deriveOf returns the single *ir.Derive transform of a lowered pipeline.
func deriveOf(t *testing.T, out ir.Statement) *ir.Derive {
	t.Helper()
	ps, ok := out.(*ir.PipelineStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.PipelineStmt", out)
	}
	for _, tr := range ps.Pipeline.Transforms {
		if d, ok := tr.(*ir.Derive); ok {
			return d
		}
	}
	t.Fatalf("no *ir.Derive transform in %#v", ps.Pipeline.Transforms)
	return nil
}

// TestUserFuncArrowInline confirms a `let f = x -> body` binding is inlined at
// the call site: the parameter is substituted with the argument expression.
func TestUserFuncArrowInline(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let inc = x -> x + 1")

	out := lowerInEnv(t, env, usersProvider(), "from users | derive { y = (inc id) }")
	d := deriveOf(t, out)
	if len(d.Assignments) != 1 || d.Assignments[0].Name != "y" {
		t.Fatalf("assignments = %#v, want one named y", d.Assignments)
	}
	b, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok {
		t.Fatalf("value = %T, want *ir.Binary", d.Assignments[0].Value)
	}
	if _, ok := b.Left.(*ir.ColumnRef); !ok {
		t.Errorf("left = %T, want *ir.ColumnRef (the argument)", b.Left)
	}
	if lit, ok := b.Right.(*ir.Literal); !ok || lit.Value != int64(1) {
		t.Errorf("right = %#v, want literal 1", b.Right)
	}
}

// TestUserFuncExplicitForm confirms the explicit `func` keyword form works.
func TestUserFuncExplicitForm(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let combine = func a b -> a + b")

	out := lowerInEnv(t, env, usersProvider(), "from users | derive { y = (combine id 1) }")
	d := deriveOf(t, out)
	b, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok {
		t.Fatalf("value = %T, want *ir.Binary", d.Assignments[0].Value)
	}
	if _, ok := b.Left.(*ir.ColumnRef); !ok {
		t.Errorf("left = %T, want *ir.ColumnRef", b.Left)
	}
	if lit, ok := b.Right.(*ir.Literal); !ok || lit.Value != int64(1) {
		t.Errorf("right = %#v, want literal 1", b.Right)
	}
}

// TestUserFuncLateBinding confirms a free identifier in the body resolves
// against the caller's columns (PRQL functions are macros, not closures).
func TestUserFuncLateBinding(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, numericProvider(), "let share = a -> a / b")

	out := lowerInEnv(t, env, numericProvider(), "from nums | derive { s = (share a) }")
	d := deriveOf(t, out)
	b, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok {
		t.Fatalf("value = %T, want *ir.Binary", d.Assignments[0].Value)
	}
	if ref, ok := b.Left.(*ir.ColumnRef); !ok || ref.Name != "a" {
		t.Errorf("left = %#v, want column a (the argument)", b.Left)
	}
	if ref, ok := b.Right.(*ir.ColumnRef); !ok || ref.Name != "b" {
		t.Errorf("right = %#v, want caller column b (late binding)", b.Right)
	}
}

// TestUserFuncParamShadowsColumn confirms a parameter shadows a caller column
// of the same name.
func TestUserFuncParamShadowsColumn(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let f = id -> id + 1")

	out := lowerInEnv(t, env, usersProvider(), "from users | derive { y = (f 5) }")
	d := deriveOf(t, out)
	b, ok := d.Assignments[0].Value.(*ir.Binary)
	if !ok {
		t.Fatalf("value = %T, want *ir.Binary", d.Assignments[0].Value)
	}
	if lit, ok := b.Left.(*ir.Literal); !ok || lit.Value != int64(5) {
		t.Errorf("left = %#v, want literal 5 (param shadows column id)", b.Left)
	}
}

// TestUserFuncLetMarker confirms a function binding lowers to an *ir.LetStmt
// flagged as a function, so the driver skips it like any other binding.
func TestUserFuncLetMarker(t *testing.T) {
	env := NewEnv()
	out := lowerInEnv(t, env, usersProvider(), "let inc = x -> x + 1")
	ls, ok := out.(*ir.LetStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.LetStmt", out)
	}
	if !ls.Func {
		t.Errorf("LetStmt.Func = false, want true")
	}
}

// TestUserFuncArityMismatch confirms calling with the wrong number of arguments
// is rejected.
func TestUserFuncArityMismatch(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let f = x -> x")

	stmt, err := parser.ParseStatement("from users | derive { y = (f id id) }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), env); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
}

// TestUserFuncNamedArgRejected confirms named arguments are not yet supported.
func TestUserFuncNamedArgRejected(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let f = x -> x")

	stmt, err := parser.ParseStatement("from users | derive { y = (f x:1) }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), env); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("err = %v, want ErrUnimplemented", err)
	}
}

// TestUserFuncDefaultParamRejected confirms parameter defaults are not yet
// supported.
func TestUserFuncDefaultParamRejected(t *testing.T) {
	env := NewEnv()
	stmt, err := parser.ParseStatement("let f = func x:1 -> x")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), env); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("err = %v, want ErrUnimplemented", err)
	}
}

// TestUserFuncRecursionRejected confirms a recursive definition is detected
// rather than looping during inlining.
func TestUserFuncRecursionRejected(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let f = x -> (f x)")

	stmt, err := parser.ParseStatement("from users | derive { y = (f id) }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), env); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
}

// TestUserFuncUnknownStillUnknown confirms an unbound name is still reported as
// an unknown function, not silently ignored.
func TestUserFuncUnknownStillUnknown(t *testing.T) {
	stmt, err := parser.ParseStatement("from users | derive { y = (nope id) }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), NewEnv()); !errors.Is(err, ErrUnknownFunction) {
		t.Errorf("err = %v, want ErrUnknownFunction", err)
	}
}
