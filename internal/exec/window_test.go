package exec

import (
	"context"
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: whole-relation window assignments. Aggregates broadcast to every
// row; row_number/first/last/lag/lead read the input in its current order.

func TestWindow_RowNumber(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | sort { id } | derive { rn = row_number }`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	for i, r := range rows {
		if r.Values[5] != int64(i+1) {
			t.Errorf("row %d rn = %v, want %d", i, r.Values[5], i+1)
		}
	}
}

func TestWindow_WholeRelationAggregateBroadcasts(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | derive { total = sum age, n = count, avg = average age }`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	for _, r := range rows {
		if r.Values[5] != int64(112) {
			t.Errorf("total = %v, want 112", r.Values[5])
		}
		if r.Values[6] != int64(4) {
			t.Errorf("count = %v, want 4", r.Values[6])
		}
		if r.Values[7] != float64(28) {
			t.Errorf("average = %v, want 28", r.Values[7])
		}
	}
}

func TestWindow_LagLeadFirstLast(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | sort { id } | derive { prev = lag age, nxt = lead age, f = first age, l = last age }`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	// ages in id order: 30, 17, 25, 40.
	wantPrev := []any{nil, int64(30), int64(17), int64(25)}
	wantNext := []any{int64(17), int64(25), int64(40), nil}
	for i, r := range rows {
		if r.Values[5] != wantPrev[i] {
			t.Errorf("row %d lag = %v, want %v", i, r.Values[5], wantPrev[i])
		}
		if r.Values[6] != wantNext[i] {
			t.Errorf("row %d lead = %v, want %v", i, r.Values[6], wantNext[i])
		}
		if r.Values[7] != int64(30) {
			t.Errorf("row %d first = %v, want 30", i, r.Values[7])
		}
		if r.Values[8] != int64(40) {
			t.Errorf("row %d last = %v, want 40", i, r.Values[8])
		}
	}
}

func TestWindow_MoreAggregates(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | derive { mn = min age, mx = max age, cd = count_distinct status, sd = stddev age }`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	for _, r := range rows {
		if r.Values[5] != int64(17) {
			t.Errorf("min = %v, want 17", r.Values[5])
		}
		if r.Values[6] != int64(40) {
			t.Errorf("max = %v, want 40", r.Values[6])
		}
		if r.Values[7] != int64(2) {
			t.Errorf("count_distinct status = %v, want 2", r.Values[7])
		}
		// Sample standard deviation of 30, 17, 25, 40.
		if want := math.Sqrt(278.0 / 3.0); math.Abs(r.Values[8].(float64)-want) > 1e-9 {
			t.Errorf("stddev = %v, want %v", r.Values[8], want)
		}
	}
}

func TestWindow_OperatorLifecycle(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	scan := NewTableScanOperator("users", tbl)
	op, err := NewWindowOperator(
		scan,
		nil,
		[]prql.Assignment{{Name: "rn", Value: &prql.Call{Func: "std.row_number"}}},
		nil,
		false,
		nil,
	)
	if err != nil {
		t.Fatalf("new window operator: %v", err)
	}
	if len(op.Schema()) != 6 {
		t.Fatalf("schema = %v, want the child's five columns plus rn", op.Schema())
	}
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestWindow_CompileErrors(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	col := &prql.ColumnRef{Index: 2, Name: "age"}
	rnWithArg := []prql.CallArg{{Value: col}}
	twoArgs := []prql.CallArg{{Value: col}, {Value: col}}
	cases := map[string][]prql.Assignment{
		"unsupported function": {{Name: "x", Value: &prql.Call{Func: "std.concat_array"}}},
		"row_number arity":     {{Name: "x", Value: &prql.Call{Func: "std.row_number", Args: rnWithArg}}},
		"count arity":          {{Name: "x", Value: &prql.Call{Func: "std.count", Args: twoArgs}}},
	}
	for name, assigns := range cases {
		t.Run(name, func(t *testing.T) {
			scan := NewTableScanOperator("users", tbl)
			if _, err := NewWindowOperator(scan, nil, assigns, nil, false, nil); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestWindow_EmptyInput(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from empty | derive { rn = row_number }`, cat, nil, nil)
	if rows := drainPlan(t, plan); len(rows) != 0 {
		t.Fatalf("got %d rows, want 0", len(rows))
	}
}

func TestWindow_UnknownFunctionRejected(t *testing.T) {
	cat := newMockCatalog(t)
	if _, err := resolveAndBuild(
		`from users | derive { r = concat_array id }`, cat, nil, nil,
	); err == nil {
		t.Error("expected an error for concat_array in derive position")
	}
}
