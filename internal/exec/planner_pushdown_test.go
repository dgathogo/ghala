package exec

import (
	"testing"
)

// newPushdownCatalog builds a users/orders pair with users.id and orders.user_id
// indexed, large enough that the unfiltered equi-join hashes (building the large
// inner) while a selective outer filter makes the index probe cheapest.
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
