package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: a composite index probe finds a row whose trailing indexed column is
// NULL. The row is indexed under its leading columns (a NULL component is a
// distinct sentinel, not an exclusion), so a leading-prefix probe returns it and
// the join matches the nested loop.

func nullTrailingTables(t *testing.T) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "region"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "us"}, {int64(2), "eu"}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "region"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), nil},
			{int64(1), "us"},
			{int64(2), nil},
		},
	)
	registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "region"}, "idx_orders_user_region")
	return users, orders
}

func TestIndexJoin_CompositeNullTrailingMatchesNestedLoop(t *testing.T) {
	users, orders := nullTrailingTables(t)
	on := joinOnID(2)
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)
	if len(want) != 3 {
		t.Fatalf("nested loop matched %d rows, want 3 (both NULL-region orders): %v", len(want), want)
	}

	users2, orders2 := nullTrailingTables(t)
	op := newIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	)
	if op.exactKey {
		t.Fatal("a single key on the leading column must use a prefix probe")
	}
	got := collectJoin(t, op)
	assertSameJoin(t, "composite-null-trailing", got, want)
}

// Contract: the index scan on a composite index's leading column also finds a row
// whose trailing indexed column is NULL.
func TestIndexScan_CompositeNullTrailingFindsRow(t *testing.T) {
	_, orders := nullTrailingTables(t)
	scan := NewIndexScanOperator(
		"orders", "idx_orders_user_region",
		&prql.ColumnRef{Index: 0, Name: "user_id", Type: prql.TypeInt},
		token.TokenEq, int64(1), orders,
	)
	rows := collectJoin(t, scan)
	if len(rows) != 2 {
		t.Fatalf("index scan matched %d rows, want 2 (including the NULL-region row): %v", len(rows), rows)
	}
}
