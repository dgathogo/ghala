package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

func newMultiColumnProvider(t *testing.T) *MockTableProvider {
	t.Helper()
	tbl := newTestTable(t,
		[]string{"playlist_id", "position"},
		[]table.ColumnMeta{
			{Name: "playlist_id", TypeID: encoding.TypeInt},
			{Name: "position", TypeID: encoding.TypeInt},
		},
	)
	var nextID uint32 = 2
	tree := index.NewTree(1, func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	meta := table.IndexMeta{Name: "idx_pl_pos", Columns: []string{"playlist_id", "position"}}
	tbl.RegisterIndex(meta, tree)
	rows := [][]any{
		{int64(1), int64(0)},
		{int64(1), int64(1)},
		{int64(2), int64(0)},
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	return &MockTableProvider{tables: map[string]*table.Table{"playlist_items": tbl}}
}

func TestPlanner_MultiColumnIndex_LeadingColumnPrefixProbe(t *testing.T) {
	provider := newMultiColumnProvider(t)
	plan := mustPlan(t, `from playlist_items | filter playlist_id == 1`, provider, nil, nil)

	scan := findIndexScan(plan)
	if scan == nil {
		t.Fatal("no index scan for a leading-column filter")
	}
	if scan.IndexName != "idx_pl_pos" {
		t.Fatalf("index = %q, want idx_pl_pos", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if !scan.compositePrefix {
		t.Fatal("leading-column probe must be a prefix scan")
	}
}

func TestPlanner_MultiColumnIndex_NonLeadingColumnScans(t *testing.T) {
	provider := newMultiColumnProvider(t)
	plan := mustPlan(t, `from playlist_items | filter position == 0`, provider, nil, nil)

	if scan := findIndexScan(plan); scan != nil {
		t.Fatalf("non-leading column pushed into index scan on %q", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
}

func newPushdownCatalog(tb testing.TB, nUsers, nOrders int) *MockTableProvider {
	tb.Helper()
	cat := newJoinBenchCatalog(tb, nUsers, nOrders)
	registerIndex(tb, cat.tables["users"], 0, "idx_users_id")
	registerIndex(tb, cat.tables["orders"], 1, "idx_orders_user")
	return cat
}

// TestPushdownFilterBelowJoin pins T5.6: a filter after a join that references
// only the outer side is pushed below the join, so the join's outer estimate is
// the filtered one and its strategy sharpens from the hash build to the index
// probe.
func TestPushdownFilterBelowJoin(t *testing.T) {
	cat := newPushdownCatalog(t, 4096, 2048)

	// Unfiltered: the outer is the full 4096-row users table, so the hash build
	// (2048+4096+4096) beats the index probe (4096*(log2 2048 + 1)).
	plain := mustPlan(t, `from users | join orders (id == orders.user_id)`, cat, nil, nil)
	if got := joinOperatorKind(plain); got != "hash" {
		t.Fatalf("unfiltered join chose %s, want hash", got)
	}

	// Filtered: the filter is pushed below the join, so the outer estimate is one
	// row and the index probe wins.
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | filter users.id == 4000`,
		cat, nil, nil,
	)
	if _, ok := plan.(*FilterOperator); ok {
		t.Fatal("the filter was not pushed below the join")
	}
	join, ok := plan.(*IndexJoinOperator)
	if !ok {
		t.Fatalf("filtered join is %T, want *IndexJoinOperator", plan)
	}
	if _, ok := join.Outer.(*FilterOperator); !ok {
		t.Errorf("the join's outer is %T, want *FilterOperator", join.Outer)
	}
}

// TestPushdownFilterBelowJoinResultsUnchanged pins T5.6's correctness gate: the
// pushed filter returns the same rows as the filter above the join.
func TestPushdownFilterBelowJoinResultsUnchanged(t *testing.T) {
	cat := newPushdownCatalog(t, 64, 128)
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | filter users.id == 5 | select { users.id, orders.price }`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	// users.id == 5 matches the orders whose user_id is 5 (128/64 = 2 of them).
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Values[0] != int64(5) {
			t.Errorf("row %v: users.id = %v, want 5", r.Values, r.Values[0])
		}
	}
}

func planLabels(op Operator) []string {
	var labels []string
	var walk func(Operator)
	walk = func(o Operator) {
		if o == nil {
			return
		}
		labels = append(labels, describeOperator(o))
		switch j := o.(type) {
		case *HashJoinOperator:
			walk(j.Outer)
			walk(j.Inner)
		case *NestedLoopJoinOperator:
			walk(j.Outer)
			walk(j.Inner)
		case *IndexJoinOperator:
			walk(j.Outer)
		case *AppendOperator:
			walk(j.Left)
			walk(j.Right)
		case *SetOpOperator:
			walk(j.Left)
			walk(j.Right)
		default:
			walk(firstChild(o))
		}
	}
	walk(op)
	return labels
}

// TestPlanStabilityRepeatedQueries pins T5.5's gate: repeated identical queries
// produce identical plans. Each query is built several times and the full plan
// label sequence must match every time.
func TestPlanStabilityRepeatedQueries(t *testing.T) {
	cat := newPushdownCatalog(t, 4096, 2048)
	queries := []string{
		`from users | join orders (id == orders.user_id)`,
		`from users | join orders (id == orders.user_id) | filter users.id == 4000`,
		`from users | join orders (id == orders.user_id) | filter users.id > 100`,
		`from users | join orders (id == orders.user_id) | join users (id == orders.user_id)`,
		`from orders | join users (user_id == users.id)`,
	}
	for _, q := range queries {
		want := planLabels(mustPlan(t, q, cat, nil, nil))
		for i := range 4 {
			got := planLabels(mustPlan(t, q, cat, nil, nil))
			if len(got) != len(want) {
				t.Fatalf("%q: run %d has %d operators, want %d", q, i, len(got), len(want))
			}
			for j := range got {
				if got[j] != want[j] {
					t.Errorf("%q: run %d operator %d = %q, want %q", q, i, j, got[j], want[j])
				}
			}
		}
	}
}
