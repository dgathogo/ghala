package exec

import (
	"context"
	"strings"
	"testing"
)

// TestExplainAnalyzeReportsActualRows pins that `explain analyze` executes the
// pipeline and annotates each operator with its actual row count, so the plan
// shows where rows are produced and dropped.
func TestExplainAnalyzeReportsActualRows(t *testing.T) {
	cat := newMockCatalog(t)
	p := mustResolve(t, `from users | filter status == "active" | select { id, name }`, cat, nil)

	text, err := ExplainAnalyze(context.Background(), p, cat, nil)
	if err != nil {
		t.Fatalf("ExplainAnalyze: %v", err)
	}
	if !strings.Contains(text, "Physical Execution Plan (analyze)") {
		t.Errorf("missing analyze header:\n%s", text)
	}
	// The scan emits all 4 rows; the filter keeps the 3 active ones; the
	// projection emits 3.
	if !strings.Contains(text, "SeqScan(users)  (rows=4") {
		t.Errorf("scan row count missing:\n%s", text)
	}
	if !strings.Contains(text, "Filter  (rows=3") {
		t.Errorf("filter row count missing:\n%s", text)
	}
	if !strings.Contains(text, "Projection: id, name  (rows=3") {
		t.Errorf("projection row count missing:\n%s", text)
	}
	if !strings.Contains(text, "self=") {
		t.Errorf("missing self time:\n%s", text)
	}
	if !strings.Contains(text, "Total time:") {
		t.Errorf("missing total time:\n%s", text)
	}
}

// TestExplainAnalyzeJoinShowsBothSides pins that the analyze tree renders every
// child of a join, not just the outer spine the cost-only renderer walks.
func TestExplainAnalyzeJoinShowsBothSides(t *testing.T) {
	cat := newMockCatalog(t)
	p := mustResolve(t, `from users | join orders (id == orders.user_id)`, cat, nil)

	text, err := ExplainAnalyze(context.Background(), p, cat, nil)
	if err != nil {
		t.Fatalf("ExplainAnalyze: %v", err)
	}
	if !strings.Contains(text, "HashJoin") {
		t.Errorf("missing join node:\n%s", text)
	}
	if !strings.Contains(text, "SeqScan(users)") {
		t.Errorf("missing outer scan:\n%s", text)
	}
	if !strings.Contains(text, "SeqScan(orders)") {
		t.Errorf("missing inner scan:\n%s", text)
	}
	// users(4) x orders(3) on id == user_id matches 3 rows.
	if !strings.Contains(text, "HashJoin (inner) on orders  (rows=3") {
		t.Errorf("join row count missing:\n%s", text)
	}
}

// TestExplainAnalyzeNilPipeline pins the nil guard.
func TestExplainAnalyzeNilPipeline(t *testing.T) {
	if _, err := ExplainAnalyze(context.Background(), nil, nil, nil); err == nil {
		t.Fatal("ExplainAnalyze(nil) = nil error, want an error")
	}
}

// TestDescribeOperatorLabels_IndexJoin pins the index join label, which the shared
// label table renders from the operator's inner table and probed index name.
func TestDescribeOperatorLabels_IndexJoin(t *testing.T) {
	users, orders := joinTables(t, true)
	op := newIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnID(2), "inner",
	)
	if got, want := describeOperator(op), "IndexJoin (inner) on orders.idx_orders_user"; got != want {
		t.Errorf("describeOperator = %q, want %q", got, want)
	}
}

// TestDescribeOperatorLabels pins the shared label table so the cost-only and
// analyze renderers cannot drift apart.
func TestDescribeOperatorLabels(t *testing.T) {
	cat := newMockCatalog(t)
	cases := []struct {
		query string
		want  string
	}{
		{`from users`, "SeqScan(users)"},
		{`from users | filter age > 18`, "Filter"},
		{`from users | select { id }`, "Projection: id"},
		{`from users | sort { id }`, "Sort"},
		{`from users | take 2`, "Limit (2, offset 0)"},
		{`from users | aggregate { n = count }`, "RowCount(users)"},
		{`from users | join orders true`, "CrossJoin (inner) on orders"},
		{`from users | join side:left orders true`, "CrossJoin (left) on orders"},
		{`from users | join orders (id < orders.user_id)`, "NestedLoopJoin (inner) on orders"},
		{`from orders | join users (user_id == users.id)`, "HashJoin (inner) on users [build outer]"},
	}
	for _, tc := range cases {
		plan := mustPlan(t, tc.query, cat, nil, nil)
		if got := describeOperator(plan); got != tc.want {
			t.Errorf("describeOperator(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}
