package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the trailing-range probe (T2.5): an equality on a composite
// index's leading columns plus a range on the next column narrows the probe to the
// range instead of returning every row for the equality prefix and filtering the
// range in the residual, so a selective range decodes only its matches.

// trailingRangeJoinTables builds users(id, min_price)/orders(user_id, price) with a
// composite index on orders {user_id, price}. User 3's orders all fall below its
// min_price, user 9 and the NULL user have no match, and the NULL user_id order is
// excluded from the index, so the range filters a mix of matches and non-matches.
func trailingRangeJoinTables(t *testing.T) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "min_price"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "min_price", TypeID: encoding.TypeDouble},
		},
		[][]any{
			{int64(1), 2.0},
			{int64(2), 5.0},
			{int64(3), 1.0},
			{nil, 1.0},
		},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "price"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "price", TypeID: encoding.TypeDouble},
		},
		[][]any{
			{int64(1), 1.0},
			{int64(1), 3.0},
			{int64(1), 4.0},
			{int64(2), 5.0},
			{int64(2), 6.0},
			{int64(3), 0.0},
			{int64(9), 1.0},
			{nil, 7.0},
		},
	)
	registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "price"}, "idx_orders_user_price")
	return users, orders
}

// trailingRangeOn is `id == orders.user_id && orders.price OP min_price` over a
// frame whose outer side is outerWidth columns wide. op compares the inner price
// with the outer min_price.
func trailingRangeOn(outerWidth int, op token.Type) prql.Expr {
	return &prql.Binary{
		Op: token.TokenAnd,
		Left: &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: outerWidth, Name: "orders.user_id", Type: prql.TypeInt},
		},
		Right: &prql.Binary{
			Op:    op,
			Left:  &prql.ColumnRef{Index: outerWidth + 1, Name: "orders.price", Type: prql.TypeFloat},
			Right: &prql.ColumnRef{Index: 1, Name: "min_price", Type: prql.TypeFloat},
		},
	}
}

// Contract: an equality-plus-range over a composite index narrows the probe to the
// range's matches and returns the same rows as the nested loop, for every range
// operator and both supported sides.
func TestIndexJoin_TrailingRangeMatchesNestedLoop(t *testing.T) {
	ops := []token.Type{token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte}
	for _, op := range ops {
		for _, side := range []string{"inner", "left"} {
			t.Run(op.String()+"/"+side, func(t *testing.T) {
				users, orders := trailingRangeJoinTables(t)
				on := trailingRangeOn(2, op)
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

				users2, orders2 := trailingRangeJoinTables(t)
				ij := newIndexJoin(t,
					NewTableScanOperator("users", users2),
					NewTableScanOperator("orders", orders2),
					"orders", on, side,
				)
				if ij.tailKey == nil {
					t.Fatal("expected the probe to narrow with the trailing range")
				}
				got := collectJoin(t, ij)
				assertSameJoin(t, "trailing-range/"+op.String()+"/"+side, got, want)
			})
		}
	}
}

// Contract: the narrowed probe decodes only the range's matches — a selective
// range over a leading-prefix probe would otherwise decode every row for the
// equality prefix.
func TestIndexJoin_TrailingRangeNarrowsProbe(t *testing.T) {
	users, orders := trailingRangeJoinTables(t)
	on := trailingRangeOn(2, token.TokenGt) // orders.price > min_price
	ij := newIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner",
	)
	if ij.tailKey == nil {
		t.Fatal("expected the probe to narrow with the trailing range")
	}
	got := collectJoin(t, ij)
	// user 1: price > 2.0 -> 3.0, 4.0; user 2: price > 5.0 -> 6.0; user 3: none.
	if len(got) != 3 {
		t.Fatalf("matched %d rows, want 3: %v", len(got), got)
	}
	if c := ij.Counters(); c.CandidatesDecoded != 3 {
		t.Errorf("candidates decoded = %d, want 3 (only the range's matches)", c.CandidatesDecoded)
	}
}

// Contract: a range on a column that is not the index's next column stays in the
// residual; the probe is not narrowed by it and the rows are unchanged.
func TestIndexJoin_NonTrailingRangeStaysResidual(t *testing.T) {
	// `orders.price < min_price` is a range on the trailing column, but the
	// equality is on user_id only, so the tail narrows; a range on user_id itself
	// (the leading column) cannot, since the equality already pins it.
	on := &prql.Binary{
		Op: token.TokenAnd,
		Left: &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		},
		Right: &prql.Binary{
			Op:    token.TokenLt,
			Left:  &prql.ColumnRef{Index: 1, Name: "min_price", Type: prql.TypeFloat},
			Right: &prql.ColumnRef{Index: 3, Name: "orders.price", Type: prql.TypeFloat},
		},
	}
	users, orders := trailingRangeJoinTables(t)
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

	users2, orders2 := trailingRangeJoinTables(t)
	got := collectJoin(t, newIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	))
	assertSameJoin(t, "trailing-range-mirrored", got, want)
}

// Contract: the dispatcher routes an equality-plus-range over a composite index to
// the index join with a narrowed trailing-range probe.
func TestBuildJoinOperator_SelectsTrailingRangeIndexJoin(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id", "min_price"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "min_price", TypeID: encoding.TypeDouble},
		},
		[][]any{{int64(1), 2.0}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "price"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "price", TypeID: encoding.TypeDouble},
		},
		trailingRangeOrderRows(40),
	)
	registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "price"}, "idx_orders_user_price")

	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", trailingRangeOn(2, token.TokenGt), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	ij, ok := op.(*IndexJoinOperator)
	if !ok {
		t.Fatalf("built %T, want *IndexJoinOperator", op)
	}
	if ij.tailKey == nil {
		t.Fatal("index join did not narrow the probe with the trailing range")
	}
}

// trailingRangeOrderRows builds n rows over a small key set with distinct prices,
// so a range probe returns a mix of matches and non-matches.
func trailingRangeOrderRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i%3 + 1), float64(i)}
	}
	return rows
}

// Contract (R1.3): a trailing-range probe on a 3+-column composite index
// (user_id, price, seq) must match the nested loop for every range operator,
// including `orders.price <= min_price` (tailOp == TokenGte) where leaf keys
// carry trailing components beyond (user_id, price).
func TestIndexJoin_TrailingRangeThreeColumnComposite(t *testing.T) {
	makeTables := func() (*table.Table, *table.Table) {
		users := newSeededTable(t,
			[]string{"id", "min_price"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "min_price", TypeID: encoding.TypeDouble},
			},
			[][]any{
				{int64(1), 2.0},
				{int64(2), 5.0},
				{int64(3), 1.0},
				{nil, 1.0},
			},
		)
		orders := newSeededTable(t,
			[]string{"user_id", "price", "seq"},
			[]table.ColumnMeta{
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "price", TypeID: encoding.TypeDouble},
				{Name: "seq", TypeID: encoding.TypeInt},
			},
			[][]any{
				{int64(1), 1.0, int64(10)},
				{int64(1), 2.0, int64(20)},
				{int64(1), 3.0, int64(30)},
				{int64(2), 5.0, int64(40)},
				{int64(2), 5.0, int64(41)},
				{int64(2), 6.0, int64(50)},
				{int64(3), 0.0, int64(60)},
				{int64(9), 1.0, int64(70)},
				{nil, 7.0, int64(80)},
			},
		)
		registerCompositeIndex(
			t, orders, []int{0, 1, 2}, []string{"user_id", "price", "seq"}, "idx_orders_user_price_seq",
		)
		return users, orders
	}

	ops := []token.Type{token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte}
	for _, op := range ops {
		for _, side := range []string{"inner", "left"} {
			t.Run(op.String()+"/"+side, func(t *testing.T) {
				users, orders := makeTables()
				on := trailingRangeOn(2, op)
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
					t.Fatal("fixture matched nothing")
				}

				users2, orders2 := makeTables()
				ij := newIndexJoin(t,
					NewTableScanOperator("users", users2),
					NewTableScanOperator("orders", orders2),
					"orders", on, side,
				)
				if ij.tailKey == nil {
					t.Fatal("expected the probe to narrow with the trailing range")
				}
				got := collectJoin(t, ij)
				assertSameJoin(t, "3col-trailing-range/"+op.String()+"/"+side, got, want)
			})
		}
	}
}
