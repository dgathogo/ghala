package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the leading-prefix key-covered probe (T2.4 ii): when the
// probe is a leading prefix of a composite index and the inner scan's projection
// selects only index columns, the trailing index columns are read from the leaf
// key bytes, so no candidate decodes its base row.

// Contract: a leading-prefix probe whose projection selects a trailing index
// column reads it from the key and decodes no base row, returning the same rows
// as the nested loop.
func TestIndexJoin_KeyCoveredPrefixDecodesNoBaseRow(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	on := joinOnID(3)
	nestedInner := NewTableScanOperator("orders", orders)
	nestedInner.Project = []bool{true, true, false} // user_id, region; item projected out
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		nestedInner,
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)
	if len(want) == 0 {
		t.Fatal("fixture matched nothing; the test cannot detect a regression")
	}

	users2, orders2 := compositeJoinTables(t, true)
	inner := NewTableScanOperator("orders", orders2)
	inner.Project = []bool{true, true, false} // user_id (the prefix), region (the trailing key column)
	op := newIndexJoin(t, NewTableScanOperator("users", users2), inner, "orders", on, "inner")
	if op.exactKey {
		t.Fatal("a single key on the leading column must use a prefix probe")
	}
	if !op.keyCoveredPrefix {
		t.Fatal("a projection selecting only index columns must be key-covered")
	}
	if len(op.trailingCols) != 1 || op.trailingCols[0] != 1 {
		t.Fatalf("trailing columns = %v, want [1] (region)", op.trailingCols)
	}
	got := collectJoin(t, op)
	assertSameJoin(t, "key-covered-prefix", got, want)

	if c := op.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0 for a key-covered prefix projection", c.CandidatesDecoded)
	}
}

// Contract: a leading-prefix probe whose projection selects only the prefix
// columns decodes no base row either — the inner values are entirely the outer
// key values.
func TestIndexJoin_KeyCoveredPrefixOnlyDecodesNoBaseRow(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	on := joinOnID(3)
	nestedInner := NewTableScanOperator("orders", orders)
	nestedInner.Project = []bool{true, false, false} // user_id only
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		nestedInner,
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)
	if len(want) == 0 {
		t.Fatal("fixture matched nothing; the test cannot detect a regression")
	}

	users2, orders2 := compositeJoinTables(t, true)
	inner := NewTableScanOperator("orders", orders2)
	inner.Project = []bool{true, false, false}
	op := newIndexJoin(t, NewTableScanOperator("users", users2), inner, "orders", on, "inner")
	if !op.keyCoveredPrefix {
		t.Fatal("a projection selecting only the prefix column must be key-covered")
	}
	if len(op.trailingCols) != 0 {
		t.Fatalf("trailing columns = %v, want none", op.trailingCols)
	}
	got := collectJoin(t, op)
	assertSameJoin(t, "key-covered-prefix-only", got, want)

	if c := op.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0", c.CandidatesDecoded)
	}
}

// Contract: a leading-prefix probe whose projection selects a non-index inner
// column still decodes the base row, so the join is correct.
func TestIndexJoin_KeyCoveredPrefixNonIndexProjectionDecodes(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	inner := NewTableScanOperator("orders", orders)
	inner.Project = []bool{true, true, true} // item (a non-index column) selected
	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnID(3), "inner")
	if op.keyCoveredPrefix {
		t.Fatal("a projection selecting a non-index column must not be key-covered")
	}
	_ = collectJoin(t, op)
	if c := op.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want the base row decoded for a non-index projection")
	}
}

// Contract: a key-covered prefix projection over a workspace overlay still
// decodes, so a staged row's moved key is re-verified against the base row.
func TestIndexJoin_KeyCoveredPrefixOverlayStillDecodes(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("orders", orders)
	if _, _, _, err := view.InsertRows([][]any{{int64(1), "us", "staged"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	inner := NewTableScanOperator("orders", view)
	inner.Project = []bool{true, true, false}
	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnID(3), "inner")
	_ = collectJoin(t, op)
	if c := op.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want a decode over a workspace overlay")
	}
}

// Contract: the key-covered-prefix benchmark fixture routes to the index join's
// key-covered prefix path through the real planner, so the benchmark measures
// the key decode rather than an accidental base decode.
func TestKeyCoveredPrefixBenchFixture_UsesKeyCoveredPrefix(t *testing.T) {
	cat := newCompositeJoinBenchCatalog(t, 128, 2048)
	plan := mustPlan(t,
		`from users | join orders (id == orders.user_id) | select { id, orders.user_id, orders.region }`,
		cat, nil, nil)

	proj, ok := plan.(*ProjectOperator)
	if !ok {
		t.Fatalf("plan root = %T, want *ProjectOperator", plan)
	}
	join, ok := proj.Child.(*IndexJoinOperator)
	if !ok {
		t.Fatalf("benched join = %T, want *IndexJoinOperator", proj.Child)
	}
	if !join.keyCoveredPrefix {
		t.Fatal("benched join is not key-covered; the benchmark would measure a base decode")
	}
}
