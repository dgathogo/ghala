package exec

import (
	"testing"
)

// Plan stability (T5.5): introducing estimates introduces instability risk, so
// the planner must be deterministic — the same query against the same schema
// produces the same plan, whatever the estimate path. The tie-break in
// `cheapest` is fixed (nested, then hash, then index), and the plan cache
// re-plans only on a schema change (epoch), so a repeated query reuses its plan.

// planLabels returns every operator's label in the tree, depth-first, so a
// stability test compares the whole plan shape and its chosen costs, not just
// the root.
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
