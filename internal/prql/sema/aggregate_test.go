package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: `aggregate { … }` lowers to an ir.Aggregate whose assignments are
// aggregate function calls, and `group { … } (aggregate { … })` lowers to an
// ir.Group carrying the named keys and the aggregate body. Only `count` is
// implemented in this slice; every other aggregate function and every
// non-aggregate group body is gated as ErrUnimplemented.

func TestResolveAggregateCount(t *testing.T) {
	for _, query := range []string{
		`from users | aggregate {n = count this}`,
		`from users | aggregate {n = count}`,
	} {
		p := resolve(t, query)
		if len(p.Transforms) != 1 {
			t.Fatalf("%q: got %d transforms, want 1", query, len(p.Transforms))
		}
		agg, ok := p.Transforms[0].(*ir.Aggregate)
		if !ok {
			t.Fatalf("%q: transform is %T, want *ir.Aggregate", query, p.Transforms[0])
		}
		if len(agg.Assignments) != 1 {
			t.Fatalf("%q: got %d assignments, want 1", query, len(agg.Assignments))
		}
		a := agg.Assignments[0]
		if a.Name != "n" {
			t.Errorf("%q: assignment name = %q, want %q", query, a.Name, "n")
		}
		call, ok := a.Value.(*ir.Call)
		if !ok {
			t.Fatalf("%q: value is %T, want *ir.Call", query, a.Value)
		}
		if call.Func != "std.count" {
			t.Errorf("%q: func = %q, want std.count", query, call.Func)
		}
		if call.Type != ir.TypeInt {
			t.Errorf("%q: type = %v, want int", query, call.Type)
		}
		if len(p.Columns) != 1 || p.Columns[0].Name != "n" {
			t.Errorf("%q: columns = %v, want [n]", query, p.Columns)
		}
	}
}

func TestResolveAggregateCountUnnamed(t *testing.T) {
	p := resolve(t, `from users | aggregate {count this}`)
	agg, ok := p.Transforms[0].(*ir.Aggregate)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Aggregate", p.Transforms[0])
	}
	if agg.Assignments[0].Name != "count" {
		t.Errorf("name = %q, want count", agg.Assignments[0].Name)
	}
}

func TestResolveGroupAggregate(t *testing.T) {
	p := resolve(t, `from users | group {id} (aggregate {n = count this})`)
	if len(p.Transforms) != 1 {
		t.Fatalf("got %d transforms, want 1", len(p.Transforms))
	}
	g, ok := p.Transforms[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Group", p.Transforms[0])
	}
	if len(g.Keys) != 1 || g.Keys[0].Name != "id" {
		t.Fatalf("keys = %v, want [id]", g.Keys)
	}
	agg, ok := g.Body.(*ir.Aggregate)
	if !ok {
		t.Fatalf("body is %T, want *ir.Aggregate", g.Body)
	}
	if len(agg.Assignments) != 1 || agg.Assignments[0].Name != "n" {
		t.Fatalf("assignments = %v, want [n]", agg.Assignments)
	}
	// The output schema is the key columns followed by the aggregate columns.
	if len(p.Columns) != 2 || p.Columns[0].Name != "id" || p.Columns[1].Name != "n" {
		t.Errorf("columns = %v, want [id n]", p.Columns)
	}
}

func TestResolveGroupAggregateMultiKey(t *testing.T) {
	p := resolve(t, `from users | group {id, name} (aggregate {n = count this})`)
	g, ok := p.Transforms[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Group", p.Transforms[0])
	}
	if len(g.Keys) != 2 || g.Keys[0].Name != "id" || g.Keys[1].Name != "name" {
		t.Fatalf("keys = %v, want [id name]", g.Keys)
	}
	if len(p.Columns) != 3 {
		t.Errorf("columns = %v, want 3", p.Columns)
	}
}

func TestResolveGroupAggregateAliasedKey(t *testing.T) {
	p := resolve(t, `from users | group {uid = id} (aggregate {n = count this})`)
	g, ok := p.Transforms[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Group", p.Transforms[0])
	}
	if g.Keys[0].Name != "uid" {
		t.Errorf("key name = %q, want uid", g.Keys[0].Name)
	}
	if p.Columns[0].Name != "uid" {
		t.Errorf("column name = %q, want uid", p.Columns[0].Name)
	}
}

func TestResolveAggregateFunctions(t *testing.T) {
	tests := []struct {
		query string
		fn    string
		typ   ir.Type
	}{
		{`from users | aggregate {v = sum id}`, "std.sum", ir.TypeInt},
		{`from users | aggregate {v = min id}`, "std.min", ir.TypeInt},
		{`from users | aggregate {v = max id}`, "std.max", ir.TypeInt},
		{`from users | aggregate {v = average id}`, "std.average", ir.TypeFloat},
		{`from users | aggregate {v = count_distinct id}`, "std.count_distinct", ir.TypeInt},
		{`from users | aggregate {v = stddev id}`, "std.stddev", ir.TypeFloat},
		{`from users | aggregate {v = min name}`, "std.min", ir.TypeText},
	}
	for _, tt := range tests {
		p := resolve(t, tt.query)
		agg, ok := p.Transforms[0].(*ir.Aggregate)
		if !ok {
			t.Fatalf("%q: transform is %T, want *ir.Aggregate", tt.query, p.Transforms[0])
		}
		call, ok := agg.Assignments[0].Value.(*ir.Call)
		if !ok {
			t.Fatalf("%q: value is %T, want *ir.Call", tt.query, agg.Assignments[0].Value)
		}
		if call.Func != tt.fn {
			t.Errorf("%q: func = %q, want %q", tt.query, call.Func, tt.fn)
		}
		if call.Type != tt.typ {
			t.Errorf("%q: type = %v, want %v", tt.query, call.Type, tt.typ)
		}
	}
}

func TestResolveGroupTake(t *testing.T) {
	p := resolve(t, `from users | group {name} (take 1)`)
	if len(p.Transforms) != 1 {
		t.Fatalf("got %d transforms, want 1", len(p.Transforms))
	}
	g, ok := p.Transforms[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Group", p.Transforms[0])
	}
	if len(g.Keys) != 1 || g.Keys[0].Name != "name" {
		t.Fatalf("keys = %v, want [name]", g.Keys)
	}
	tk, ok := g.Body.(*ir.Take)
	if !ok {
		t.Fatalf("body is %T, want *ir.Take", g.Body)
	}
	if tk.Start != nil || tk.End == nil {
		t.Fatalf("take bounds = start %v end %v, want an open start and an end", tk.Start, tk.End)
	}
	// `take` does not project: the output frame is the input frame.
	if len(p.Columns) != 3 {
		t.Errorf("columns = %v, want the three input columns", p.Columns)
	}
}

func TestResolveGroupTakeRange(t *testing.T) {
	p := resolve(t, `from users | group {name} (take 2..3)`)
	g, ok := p.Transforms[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform is %T, want *ir.Group", p.Transforms[0])
	}
	tk, ok := g.Body.(*ir.Take)
	if !ok {
		t.Fatalf("body is %T, want *ir.Take", g.Body)
	}
	if tk.Start == nil || tk.End == nil {
		t.Fatalf("take bounds = start %v end %v, want both set", tk.Start, tk.End)
	}
}

func TestResolveAggregateUnsupported(t *testing.T) {
	for _, query := range []string{
		`from users | aggregate {n = all id}`,
		`from users | aggregate {n = any id}`,
		`from users | aggregate {n = concat_array id}`,
		`from users | aggregate {n = id}`,
		`from users | group {id} (sort id)`,
		`from users | group {id} (filter id > 1)`,
		`from users | group {id} (aggregate {n = count this} | sort {n})`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		_, err = Resolve(stmt, usersProvider())
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("%q: err = %v, want ErrUnimplemented", query, err)
		}
	}
}
