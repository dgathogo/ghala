package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the index-only probe (T2.4): when every projected inner
// column is already in the index key, the probe serves it without decoding the
// base row.

// Contract: an exact composite-key probe whose projection selects only key
// columns fills the inner values from the outer key values and decodes no base
// row, returning the same rows as the nested loop.
func TestIndexJoin_KeyCoveredProjectionDecodesNoBaseRow(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	on := joinOnIDRegion(3)
	nestedInner := NewTableScanOperator("orders", orders)
	nestedInner.Project = []bool{true, true, false}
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
	inner.Project = []bool{true, true, false} // user_id, region (the key); item projected out
	op := newIndexJoin(t, NewTableScanOperator("users", users2), inner, "orders", on, "inner")
	if !op.exactKey {
		t.Fatal("composite keys covering the index must use an exact probe")
	}
	got := collectJoin(t, op)
	assertSameJoin(t, "key-covered", got, want)

	if c := op.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0 for a key-covered projection", c.CandidatesDecoded)
	}
}

// Contract: a projection that selects a non-key inner column still decodes the
// base row, so the join is correct.
func TestIndexJoin_NonKeyProjectionStillDecodes(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	inner := NewTableScanOperator("orders", orders)
	inner.Project = []bool{true, true, true} // item (a non-key column) selected
	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnIDRegion(3), "inner")
	_ = collectJoin(t, op)
	if c := op.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want the base row decoded for a non-key projection")
	}
}

// Contract: a key-covered projection over a workspace overlay still decodes, so a
// staged row's moved key is re-verified against the base row.
func TestIndexJoin_KeyCoveredOverlayStillDecodes(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("orders", orders)
	if _, _, _, err := view.InsertRows([][]any{{int64(1), "us", "staged"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	inner := NewTableScanOperator("orders", view)
	inner.Project = []bool{true, true, false}
	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnIDRegion(3), "inner")
	_ = collectJoin(t, op)
	if c := op.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want a decode over a workspace overlay")
	}
}

// Contract: a single-column key-covered projection fills the key from the outer
// value and decodes no base row.
func TestIndexJoin_SingleColumnKeyCovered(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}, {int64(2)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		orderRows2(40),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	inner := NewTableScanOperator("orders", orders)
	inner.Project = []bool{true, false} // user_id (the key); item projected out
	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnID(1), "inner")
	got := collectJoin(t, op)
	if len(got) == 0 {
		t.Fatal("fixture matched nothing; the test cannot detect a regression")
	}
	if c := op.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0 for a key-covered projection", c.CandidatesDecoded)
	}
}

// orderRows2 builds n two-column rows cycling over a small key set.
func orderRows2(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % 5), "item"}
	}
	return rows
}
