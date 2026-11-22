package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for computed equi-keys (T2.3): an equality whose side is an
// expression rather than a bare column hashes on the evaluated expression, so an
// expression equi-join no longer evaluates outer*inner pairs.

// exprJoinTables builds users(id, name)/orders(user_id, item) for a computed
// equi-key: the outer key is `id + 1`, the inner key is orders.user_id.
func exprJoinTables(t *testing.T) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "Alice"}, {int64(2), "Bob"}, {int64(3), "Cara"}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(2), "book"}, {int64(3), "pen"}, {int64(9), "orphan"}},
	)
	return users, orders
}

// exprOnIDPlus1 is `id + 1 == orders.user_id` over a frame whose outer side is
// outerWidth columns wide.
func exprOnIDPlus1(outerWidth int) prql.Expr {
	return &prql.Binary{
		Op: token.TokenEq,
		Left: &prql.Binary{
			Op:    token.TokenPlus,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.Literal{Value: int64(1), Type: prql.TypeInt},
			Type:  prql.TypeInt,
		},
		Right: &prql.ColumnRef{Index: outerWidth, Name: "orders.user_id", Type: prql.TypeInt},
	}
}

// Contract: an expression equi-join hashes on the evaluated expression and
// returns the same rows as the nested loop, for every side.
func TestHashJoin_ComputedKeyMatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left", "right", "full"} {
		t.Run(side, func(t *testing.T) {
			users, orders := exprJoinTables(t)
			on := exprOnIDPlus1(2)
			nested, err := NewNestedLoopJoinOperator(
				NewTableScanOperator("users", users),
				NewTableScanOperator("orders", orders),
				"orders", on, side, nil,
			)
			if err != nil {
				t.Fatalf("nested join: %v", err)
			}
			want := collectJoin(t, nested)
			if len(want) == 0 {
				t.Fatal("fixture matched nothing; the test cannot detect a regression")
			}

			users2, orders2 := exprJoinTables(t)
			got, err := buildJoinOperator(
				NewTableScanOperator("users", users2),
				NewTableScanOperator("orders", orders2),
				"orders", on, side, nil,
			)
			if err != nil {
				t.Fatalf("build join: %v", err)
			}
			if _, ok := got.(*HashJoinOperator); !ok {
				t.Fatalf("built %T, want *HashJoinOperator", got)
			}
			assertSameJoin(t, "computed/"+side, collectJoin(t, got), want)
		})
	}
}

// Contract: the expression may name the inner side on either side of the
// comparison; the rows are unchanged.
func TestHashJoin_ComputedKeyMirrored(t *testing.T) {
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		Right: exprOnIDPlus1(2).(*prql.Binary).Left,
	}
	users, orders := exprJoinTables(t)
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)
	if len(want) == 0 {
		t.Fatal("fixture matched nothing; the test cannot detect a regression")
	}

	users2, orders2 := exprJoinTables(t)
	got, err := buildJoinOperator(
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := got.(*HashJoinOperator); !ok {
		t.Fatalf("built %T, want *HashJoinOperator", got)
	}
	assertSameJoin(t, "computed-mirrored", collectJoin(t, got), want)
}

// Contract: an expression key that evaluates to NULL never matches, matching the
// nested loop. `std.text.lower` yields NULL for a NULL operand, so the NULL
// propagates into the key.
func TestHashJoin_ComputedKeyNullDoesNotMatch(t *testing.T) {
	users := newSeededTable(t,
		[]string{"name"},
		[]table.ColumnMeta{{Name: "name", TypeID: encoding.TypeVarchar}},
		[][]any{{"Alice"}, {nil}},
	)
	orders := newSeededTable(t,
		[]string{"item"},
		[]table.ColumnMeta{{Name: "item", TypeID: encoding.TypeVarchar}},
		[][]any{{"alice"}, {"bob"}},
	)
	on := &prql.Binary{
		Op: token.TokenEq,
		Left: &prql.Call{
			Func: "std.text.lower",
			Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 0, Name: "name", Type: prql.TypeText}}},
			Type: prql.TypeText,
		},
		Right: &prql.ColumnRef{Index: 1, Name: "orders.item", Type: prql.TypeText},
	}
	got, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := got.(*HashJoinOperator); !ok {
		t.Fatalf("built %T, want *HashJoinOperator", got)
	}
	rows := collectJoin(t, got)
	if len(rows) != 1 || rows[0][0] != "Alice" || rows[0][1] != "alice" {
		t.Fatalf("expected only the (Alice, alice) pair, got %v", rows)
	}
}

// Contract: an expression key is not served by the index join, whose probe
// encodes a bare column value.
func TestBuildJoinOperator_ComputedKeyNotIndexJoin(t *testing.T) {
	users, orders := exprJoinTables(t)
	registerIndex(t, orders, 0, "idx_orders_user")
	got, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", exprOnIDPlus1(2), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := got.(*IndexJoinOperator); ok {
		t.Fatal("an expression key must not use the index join")
	}
}

// Contract: the resolver produces an expression key from a query, and the plan
// hashes instead of scanning.
func TestHashJoin_ComputedKeyEndToEnd(t *testing.T) {
	cat := newMockCatalog(t)
	query := `from users | join orders (id + 1 == orders.user_id)`
	plan := mustPlan(t, query, cat, nil, nil)
	if _, ok := plan.(*HashJoinOperator); !ok {
		t.Fatalf("plan = %T, want *HashJoinOperator", plan)
	}
}
