package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: a cross-type equi-join (float == int) must not be served by the index
// join. Its probe encodes the outer value with the inner column's key type, which
// cannot represent a float as an int key, so the probe would find no candidates
// and silently drop rows that CompareValues' numeric coercion matches. The
// dispatcher must fall back to a strategy that agrees with the nested loop.
func TestBuildJoinOperator_CrossTypeKeyStaysHash(t *testing.T) {
	users := newSeededTable(t,
		[]string{"score"},
		[]table.ColumnMeta{{Name: "score", TypeID: encoding.TypeDouble}},
		[][]any{{float64(1)}, {float64(2)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		orderRows(40),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "score", Type: prql.TypeFloat},
		Right: &prql.ColumnRef{Index: 1, Name: "orders.user_id", Type: prql.TypeInt},
	}
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*IndexJoinOperator); ok {
		t.Fatalf("built %T for a cross-type key; the index probe cannot encode a float as an int", op)
	}
}

// Contract: the cross-type join returns the same rows as the nested loop, which
// coerces int and integral-float values to equal.
func TestCrossTypeJoin_MatchesNestedLoop(t *testing.T) {
	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := newSeededTable(t,
			[]string{"score"},
			[]table.ColumnMeta{{Name: "score", TypeID: encoding.TypeDouble}},
			[][]any{{float64(1)}, {float64(2)}, {float64(9)}},
		)
		orders := newSeededTable(t,
			[]string{"user_id"},
			[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
			orderRows(40),
		)
		registerIndex(t, orders, 0, "idx_orders_user")
		on := &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "score", Type: prql.TypeFloat},
			Right: &prql.ColumnRef{Index: 1, Name: "orders.user_id", Type: prql.TypeInt},
		}
		return users, orders, on
	}

	users, orders, on := fixture()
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

	users2, orders2, on2 := fixture()
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on2, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	got := collectJoin(t, op)

	assertSameJoin(t, "cross-type", got, want)
}

// Contract: the constructor rejects a cross-type key, so no caller can build an
// index join whose probe would mis-encode the outer value.
func TestNewIndexJoinOperator_RejectsCrossTypeKey(t *testing.T) {
	users := newSeededTable(t,
		[]string{"score"},
		[]table.ColumnMeta{{Name: "score", TypeID: encoding.TypeDouble}},
		[][]any{{float64(1)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		orderRows(40),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	keys := []joinKey{{outerIdx: 0, innerIdx: 0, outerType: prql.TypeFloat, innerType: prql.TypeInt}}
	_, err := NewIndexJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", "idx_orders_user", keys, nil, "inner", nil,
	)
	if err == nil {
		t.Fatal("constructor accepted a cross-type key")
	}
}
