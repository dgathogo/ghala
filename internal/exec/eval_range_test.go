package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// collectFirstColumn drains a plan and returns the first column of each row.
func collectFirstColumn(t *testing.T, plan Operator) []any {
	t.Helper()
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var out []any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		out = append(out, tup.Values[0])
	}
	return out
}

func TestEvalInArray(t *testing.T) {
	ctx := &EvalContext{}
	call := &prql.Call{Func: "std.in", Args: []prql.CallArg{
		{Value: &prql.Array{Items: []prql.Expr{
			&prql.Literal{Value: "IT", Type: prql.TypeText},
			&prql.Literal{Value: "HR", Type: prql.TypeText},
		}}},
		{Value: &prql.Literal{Value: "HR", Type: prql.TypeText}},
	}}

	v, err := Eval(call, ctx)
	if err != nil || v != true {
		t.Fatalf("in array hit: got %v, err %v", v, err)
	}

	call.Args[1] = prql.CallArg{Value: &prql.Literal{Value: "Sales", Type: prql.TypeText}}
	if v, err = Eval(call, ctx); err != nil || v != false {
		t.Fatalf("in array miss: got %v, err %v", v, err)
	}

	// A NULL value is never a member.
	call.Args[1] = prql.CallArg{Value: &prql.Literal{Value: nil, Type: prql.TypeNull}}
	if v, err = Eval(call, ctx); err != nil || v != false {
		t.Fatalf("in array null: got %v, err %v", v, err)
	}
}

func TestEvalInRange(t *testing.T) {
	ctx := &EvalContext{}
	rangeExpr := func(start, end any) *prql.Range {
		r := &prql.Range{}
		if start != nil {
			r.Start = &prql.Literal{Value: start, Type: prql.TypeInt}
		}
		if end != nil {
			r.End = &prql.Literal{Value: end, Type: prql.TypeInt}
		}
		return r
	}
	in := func(r *prql.Range, v int64) any {
		t.Helper()
		call := &prql.Call{Func: "std.in", Args: []prql.CallArg{
			{Value: r},
			{Value: &prql.Literal{Value: v, Type: prql.TypeInt}},
		}}
		got, err := Eval(call, ctx)
		if err != nil {
			t.Fatalf("in range %v: %v", v, err)
		}
		return got
	}

	closed := rangeExpr(int64(25), int64(40))
	if in(closed, 25) != true || in(closed, 40) != true {
		t.Error("closed range should include its bounds")
	}
	if in(closed, 24) != false || in(closed, 41) != false {
		t.Error("closed range should exclude values outside its bounds")
	}

	openEnd := rangeExpr(int64(18), nil)
	if in(openEnd, 100) != true || in(openEnd, 17) != false {
		t.Error("open-ended range should have no upper bound")
	}

	openStart := rangeExpr(nil, int64(10))
	if in(openStart, 10) != true || in(openStart, 11) != false {
		t.Error("open-start range should have no lower bound")
	}
}

func TestEvalInNullCollection(t *testing.T) {
	ctx := &EvalContext{}
	call := &prql.Call{Func: "std.in", Args: []prql.CallArg{
		{Value: &prql.Literal{Value: nil, Type: prql.TypeNull}},
		{Value: &prql.Literal{Value: int64(1), Type: prql.TypeInt}},
	}}
	v, err := Eval(call, ctx)
	if err != nil || v != false {
		t.Fatalf("in null collection: got %v, err %v", v, err)
	}
}

func TestEvalInRejectsNonCollection(t *testing.T) {
	ctx := &EvalContext{}
	call := &prql.Call{Func: "std.in", Args: []prql.CallArg{
		{Value: &prql.Literal{Value: int64(1), Type: prql.TypeInt}},
		{Value: &prql.Literal{Value: int64(1), Type: prql.TypeInt}},
	}}
	if _, err := Eval(call, ctx); err == nil {
		t.Error("expected an error for a non-collection argument")
	}
}

func TestEvalUnknownFunction(t *testing.T) {
	ctx := &EvalContext{}
	if _, err := Eval(&prql.Call{Func: "count"}, ctx); err == nil {
		t.Error("expected an error for an unknown function")
	}
}

func TestEvalRowRef(t *testing.T) {
	ctx := &EvalContext{Tuple: &Tuple{Values: []any{int64(1), "Alice", int64(30)}}}

	v, err := Eval(
		&prql.RowRef{Which: "this", Offset: 0, Names: []string{"id", "name", "age"}},
		ctx,
	)
	if err != nil {
		t.Fatalf("row ref: %v", err)
	}
	tv, ok := v.(*TupleValue)
	if !ok || len(tv.Fields) != 3 {
		t.Fatalf("expected a 3-field tuple, got %#v", v)
	}
	if tv.Fields[0].Name != "id" || tv.Fields[0].Value != int64(1) {
		t.Errorf("field 0 = %#v, want id=1", tv.Fields[0])
	}
	if tv.Fields[2].Name != "age" || tv.Fields[2].Value != int64(30) {
		t.Errorf("field 2 = %#v, want age=30", tv.Fields[2])
	}

	// `that` addresses the other relation's columns, which begin at Offset.
	v, err = Eval(&prql.RowRef{Which: "that", Offset: 2, Names: []string{"age"}}, ctx)
	if err != nil {
		t.Fatalf("that row ref: %v", err)
	}
	tv, ok = v.(*TupleValue)
	if !ok || len(tv.Fields) != 1 || tv.Fields[0].Value != int64(30) {
		t.Fatalf("that row ref = %#v, want age=30", v)
	}
}

func TestFilterInArray(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | filter (status | in ["active"]) | select { name } | sort { name }`,
		cat,
		nil,
		nil,
	)
	got := collectFirstColumn(t, plan)
	want := []any{"Alice", "Charlie", "Diana"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestFilterInRange(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | filter (age | in 25..40) | select { name } | sort { name }`,
		cat,
		nil,
		nil,
	)
	got := collectFirstColumn(t, plan)
	want := []any{"Alice", "Charlie", "Diana"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestFilterInOpenRange(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | filter (age | in 18..) | select { name } | sort { name }`,
		cat,
		nil,
		nil,
	)
	got := collectFirstColumn(t, plan)
	if len(got) != 3 {
		t.Fatalf("got %v, want 3 rows (Bob is 17)", got)
	}
}

func TestFilterInOpenStartRange(t *testing.T) {
	cat := newMockCatalog(t)
	// `in ..18` is `in (..18)`: an open-start range, so age <= 18.
	plan := mustPlan(
		t,
		`from users | filter (age | in ..18) | select { name } | sort { name }`,
		cat,
		nil,
		nil,
	)
	got := collectFirstColumn(t, plan)
	if len(got) != 1 || got[0] != "Bob" {
		t.Fatalf("got %v, want [Bob]", got)
	}
}

func TestFilterInStringRange(t *testing.T) {
	cat := newMockCatalog(t)
	// String bounds are adjacent (`"A".."C"`), so they form a range.
	plan := mustPlan(
		t,
		`from users | filter (name | in "A".."C") | select { name } | sort { name }`,
		cat,
		nil,
		nil,
	)
	got := collectFirstColumn(t, plan)
	want := []any{"Alice", "Bob"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestBareThisDerive(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | derive me = this | select { name }`, cat, nil, nil)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if tup.Values[0] != "Alice" {
		t.Errorf("name = %v, want Alice", tup.Values[0])
	}
}
