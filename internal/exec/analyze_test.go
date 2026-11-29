package exec

import (
	"context"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// TestExplainAnalyzeReportsActualRows pins that `explain analyze` executes the
// pipeline and annotates each operator with its actual row count, so the plan
// shows where rows are produced and dropped.
func TestExplainAnalyzeReportsActualRows(t *testing.T) {
	cat := newMockCatalog(t)
	p := mustResolve(t, `from users | filter status != "inactive" | select { id, name }`, cat, nil)

	text, err := ExplainAnalyze(context.Background(), p, cat, nil)
	if err != nil {
		t.Fatalf("ExplainAnalyze: %v", err)
	}
	if !strings.Contains(text, "Physical Execution Plan (analyze)") {
		t.Errorf("missing analyze header:\n%s", text)
	}
	// The scan emits all 4 rows; the filter keeps the 3 active ones; the
	// projection emits 3. The scan also carries the planner's estimate.
	if !strings.Contains(text, "SeqScan(users)  (est=4 rows=4") {
		t.Errorf("scan row count missing:\n%s", text)
	}
	if !strings.Contains(text, "Filter  (est=4 rows=3") {
		t.Errorf("filter row count missing:\n%s", text)
	}
	if !strings.Contains(text, "Projection: id, name  (est=4 rows=3") {
		t.Errorf("projection row count missing:\n%s", text)
	}
	if !strings.Contains(text, "self=") {
		t.Errorf("missing self time:\n%s", text)
	}
	if !strings.Contains(text, "Total time:") {
		t.Errorf("missing total time:\n%s", text)
	}
}

// TestExplainAnalyzeRawPreFilter pins that raw-byte filter pushdown filters
// non-matching rows inside SeqScan before downstream operators see them.
func TestExplainAnalyzeRawPreFilter(t *testing.T) {
	cat := newMockCatalog(t)
	p := mustResolve(t, `from users | filter status == "active" | select { id, name }`, cat, nil)

	text, err := ExplainAnalyze(context.Background(), p, cat, nil)
	if err != nil {
		t.Fatalf("ExplainAnalyze: %v", err)
	}
	if !strings.Contains(text, "SeqScan(users)  (est=4 rows=3") {
		t.Errorf("pre-filtered scan row count missing:\n%s", text)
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
	// users(4) x orders(3) on id == user_id matches 3 rows; the hash join
	// reports its cost, estimate, and build/probe row counts.
	if !strings.Contains(text, "HashJoin (inner) on orders [cost=11]  (est=12 build=3 probe=4 rows=3") {
		t.Errorf("join row count missing:\n%s", text)
	}
}

// TestExplainAnalyze_JoinCounters pins that each join label carries its
// execution counters: the index join's probes and candidates, the nested loop's
// evaluated pairs, and the hash join's build and probe rows.
func TestExplainAnalyze_JoinCounters(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		cat   table.Provider
		query string
		want  []string
	}{
		{
			"index join",
			newIndexedJoinBenchCatalog(t, 128, 2048),
			`from users | take 16 | join orders (id == orders.user_id) | select { id, name, orders.price }`,
			[]string{"IndexJoin", "probes=", "candidates="},
		},
		{
			"nested loop",
			newMockCatalog(t),
			`from users | join orders (id < orders.user_id)`,
			[]string{"NestedLoopJoin", "pairs="},
		},
		{
			"hash join",
			newMockCatalog(t),
			`from users | join orders (id == orders.user_id)`,
			[]string{"HashJoin", "build=", "probe="},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := mustResolve(t, tc.query, tc.cat, nil)
			text, err := ExplainAnalyze(ctx, p, tc.cat, nil)
			if err != nil {
				t.Fatalf("ExplainAnalyze: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("analyze output missing %q:\n%s", want, text)
				}
			}
		})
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
	if got, want := describeOperator(op), "IndexJoin (inner) on orders.idx_orders_user [cost=11]"; got != want {
		t.Errorf("describeOperator = %q, want %q", got, want)
	}
}

// TestPlanShape_Regression pins the operator the planner chooses for each
// representative query shape, so a planner change that silently swaps a
// strategy (an index join for a hash join, a scan for a probe) is caught.
func TestPlanShape_Regression(t *testing.T) {
	cases := []struct {
		name  string
		cat   func(testing.TB) *MockTableProvider
		query string
		want  string
	}{
		{"seq scan", newMockCatalog, `from users`, "SeqScan(users)"},
		{
			"index scan", newMockCatalogWithIndexes,
			`from users | filter id == 2`, "IndexScan(users.idx_users_id on id)",
		},
		{
			"hash join", newMockCatalog,
			`from users | join orders (id == orders.user_id)`, "HashJoin (inner) on orders [cost=11]",
		},
		{
			"index join",
			func(tb testing.TB) *MockTableProvider { return newIndexedJoinBenchCatalog(tb, 128, 2048) },
			`from users | take 16 | join orders (id == orders.user_id)`,
			"IndexJoin (inner) on orders.idx_orders_user [cost=672]",
		},
		{
			"range index join",
			func(tb testing.TB) *MockTableProvider { return newIndexedJoinBenchCatalog(tb, 128, 2048) },
			`from users | join orders (id < orders.user_id)`,
			"IndexJoin (inner) on orders.idx_orders_user [range] [cost=1536]",
		},
		{
			"nested loop join", newMockCatalog,
			`from users | join orders (id < orders.user_id)`, "NestedLoopJoin (inner) on orders [cost=12]",
		},
		{
			"cross join", newMockCatalog,
			`from users | join orders true`, "CrossJoin (inner) on orders [cost=12]",
		},
		{
			"row count", newMockCatalog,
			`from users | aggregate { n = count }`, "RowCount(users)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(t, tc.query, tc.cat(t), nil, nil)
			if got := describeOperator(plan); got != tc.want {
				t.Errorf("plan shape for %q = %q, want %q", tc.query, got, tc.want)
			}
		})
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
		{`from users | join orders true`, "CrossJoin (inner) on orders [cost=12]"},
		{`from users | join side:left orders true`, "CrossJoin (left) on orders [cost=12]"},
		{`from users | join orders (id < orders.user_id)`, "NestedLoopJoin (inner) on orders [cost=12]"},
		{`from orders | join users (user_id == users.id)`, "HashJoin (inner) on users [build outer] [cost=10]"},
	}
	for _, tc := range cases {
		plan := mustPlan(t, tc.query, cat, nil, nil)
		if got := describeOperator(plan); got != tc.want {
			t.Errorf("describeOperator(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}
