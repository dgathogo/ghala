package exec

import (
	"context"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// idsOf collects the first column (id) of each drained row, so assertions are
// independent of the other columns' values.
func idsOf(t *testing.T, plan Operator) []int64 {
	t.Helper()
	rows := drainPlan(t, plan)
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.Values[0].(int64)
	}
	return ids
}

func TestGroupTake_FirstPerGroup(t *testing.T) {
	cat := newMockCatalog(t)
	// One row per status, keeping the full input frame (all five columns).
	plan := mustPlan(t, `from users | group {status} (take 1)`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	for _, r := range rows {
		if len(r.Values) != 5 {
			t.Fatalf("row width = %d, want 5 (the input frame)", len(r.Values))
		}
	}
	// Groups are emitted in first-seen order: active (Alice), inactive (Bob).
	if rows[0].Values[0] != int64(1) || rows[1].Values[0] != int64(2) {
		t.Errorf("ids = %v, %v; want 1, 2", rows[0].Values[0], rows[1].Values[0])
	}
}

func TestGroupTake_DistinctProjection(t *testing.T) {
	cat := newMockCatalog(t)
	// The canonical `SELECT DISTINCT status`: project then dedup.
	plan := mustPlan(t, `from users | select {status} | group {status} (take 1)`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 distinct statuses", len(rows))
	}
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.Values[0].(string)] = true
	}
	if !seen["active"] || !seen["inactive"] {
		t.Errorf("distinct statuses = %v, want active and inactive", seen)
	}
}

func TestGroupTake_DistinctAllColumns(t *testing.T) {
	cat := newMockCatalog(t)
	// Dedup over every column: all four users are distinct.
	plan := mustPlan(
		t,
		`from users | group {id, name, age, status, location.city} (take 1)`,
		cat,
		nil,
		nil,
	)
	if ids := idsOf(t, plan); len(ids) != 4 {
		t.Fatalf("got %d rows, want 4", len(ids))
	}
}

func TestGroupTake_FirstNPerGroup(t *testing.T) {
	cat := newMockCatalog(t)
	// active = Alice, Charlie, Diana; inactive = Bob. Keep the first two of each.
	plan := mustPlan(t, `from users | group {status} (take 2)`, cat, nil, nil)
	ids := idsOf(t, plan)
	want := []int64{1, 3, 2}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}
}

func TestGroupTake_OffsetWindow(t *testing.T) {
	cat := newMockCatalog(t)
	// take 2..3 = offset 1, limit 2: active keeps Charlie, Diana; inactive keeps
	// nothing (only one row, skipped by the offset).
	plan := mustPlan(t, `from users | group {status} (take 2..3)`, cat, nil, nil)
	ids := idsOf(t, plan)
	want := []int64{3, 4}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}
}

func TestGroupTake_EmptyInput(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from empty | group {id} (take 1)`, cat, nil, nil)
	if rows := drainPlan(t, plan); len(rows) != 0 {
		t.Fatalf("got %d rows, want 0", len(rows))
	}
}

func TestGroupTake_ZeroLimit(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | group {status} (take 0)`, cat, nil, nil)
	if rows := drainPlan(t, plan); len(rows) != 0 {
		t.Fatalf("got %d rows, want 0", len(rows))
	}
}

func TestGroupTake_UnboundedKeepsAll(t *testing.T) {
	cat := newMockCatalog(t)
	// A range with only a start is unbounded above: every row is retained.
	plan := mustPlan(t, `from users | group {status} (take 1..)`, cat, nil, nil)
	if ids := idsOf(t, plan); len(ids) != 4 {
		t.Fatalf("got %d rows, want 4", len(ids))
	}
}

func TestGroupTake_OperatorLifecycle(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	scan := NewTableScanOperator("users", tbl)
	op := NewGroupTakeOperator(
		scan,
		[]prql.Assignment{{Name: "status", Value: &prql.ColumnRef{Index: 3, Name: "status"}}},
		1,
		0,
		nil,
	)
	if len(op.Schema()) != 5 {
		t.Fatalf("schema = %v, want the child's five columns", op.Schema())
	}
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
