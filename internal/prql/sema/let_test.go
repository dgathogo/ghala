package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// lowerInEnv parses and lowers one statement against provider and env.
func lowerInEnv(t *testing.T, env *Env, provider SchemaProvider, query string) ir.Statement {
	t.Helper()
	stmt, err := parser.ParseStatement(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	out, err := LowerStatementEnv(stmt, provider, env)
	if err != nil {
		t.Fatalf("lower %q: %v", query, err)
	}
	return out
}

func TestLetScalarBinding(t *testing.T) {
	env := NewEnv()

	if _, ok := lowerInEnv(t, env, usersProvider(), "let min_id = 2").(*ir.LetStmt); !ok {
		t.Fatalf("let did not lower to *ir.LetStmt")
	}

	out := lowerInEnv(t, env, usersProvider(), "from users | filter id >= min_id")
	ps, ok := out.(*ir.PipelineStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.PipelineStmt", out)
	}
	f, ok := ps.Pipeline.Transforms[0].(*ir.Filter)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Filter", ps.Pipeline.Transforms[0])
	}
	b, ok := f.Predicate.(*ir.Binary)
	if !ok {
		t.Fatalf("predicate = %T, want *ir.Binary", f.Predicate)
	}
	lit, ok := b.Right.(*ir.Literal)
	if !ok || lit.Value != int64(2) || lit.Type != ir.TypeInt {
		t.Errorf("right bound = %#v, want int literal 2", b.Right)
	}
}

func TestLetScalarReferencesColumnName(t *testing.T) {
	// A visible column shadows a `let` of the same name: columns win.
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let name = 5")
	out := lowerInEnv(t, env, usersProvider(), "from users | filter name == \"ada\"")
	ps := out.(*ir.PipelineStmt)
	f := ps.Pipeline.Transforms[0].(*ir.Filter)
	b := f.Predicate.(*ir.Binary)
	if _, ok := b.Left.(*ir.ColumnRef); !ok {
		t.Errorf("left = %T, want the column, not the let binding", b.Left)
	}
}

func TestLetRelationalBinding(t *testing.T) {
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let adults = (from users | filter id > 1)")

	out := lowerInEnv(t, env, usersProvider(), "from adults | select { name }")
	ps, ok := out.(*ir.PipelineStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.PipelineStmt", out)
	}
	if ps.Pipeline.Subquery == nil {
		t.Fatalf("from adults did not inline the bound pipeline")
	}
	if ps.Pipeline.Subquery.Source != "users" {
		t.Errorf("inlined source = %q, want users", ps.Pipeline.Subquery.Source)
	}
	if len(ps.Pipeline.Columns) != 1 || ps.Pipeline.Columns[0].Name != "name" {
		t.Errorf("columns = %v, want [name]", ps.Pipeline.Columns)
	}
}

func TestLetUnknownReferenceFails(t *testing.T) {
	// Without a binding, a bare name that is not a column is still an error.
	env := NewEnv()
	stmt, err := parser.ParseStatement("from users | filter missing == 1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatementEnv(stmt, usersProvider(), env); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("err = %v, want ErrColumnNotFound", err)
	}
}

func TestLetScalarNestedBinding(t *testing.T) {
	// A binding value may reference an earlier binding.
	env := NewEnv()
	lowerInEnv(t, env, usersProvider(), "let base = 10")
	lowerInEnv(t, env, usersProvider(), "let limit = base")

	out := lowerInEnv(t, env, usersProvider(), "from users | filter id >= limit")
	ps := out.(*ir.PipelineStmt)
	f, ok := ps.Pipeline.Transforms[0].(*ir.Filter)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Filter", ps.Pipeline.Transforms[0])
	}
	b, ok := f.Predicate.(*ir.Binary)
	if !ok {
		t.Fatalf("predicate = %T, want *ir.Binary", f.Predicate)
	}
	if lit, ok := b.Right.(*ir.Literal); !ok || lit.Value != int64(10) {
		t.Errorf("right = %#v, want the chained binding's literal 10", b.Right)
	}
}
