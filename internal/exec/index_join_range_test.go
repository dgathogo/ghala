package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the range index nested-loop join (T2.1): a single cross-side
// range predicate whose inner column is the leading column of an inner index
// probes that index once per outer row, returning the same rows as the
// nested-loop join for inner and left sides.

// rangeJoinTables builds users(id, name)/orders(user_id, item), optionally
// indexing orders.user_id. The inner is large relative to the outer so the
// index-join guard admits the range probe; the outer carries a NULL key so the
// NULL contract is exercised.
func rangeJoinTables(t *testing.T, indexInner bool) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(2), "Bob"}, {nil, "Ghost"}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		rangeOrderRows(40),
	)
	if indexInner {
		registerIndex(t, orders, 0, "idx_orders_user")
	}
	return users, orders
}

// rangeOrderRows builds n rows over a small key set, so a range probe returns a
// mix of matches and non-matches.
func rangeOrderRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % 7), "item"}
	}
	return rows
}

// rangeOrderRows1 builds n single-column rows over a small key set.
func rangeOrderRows1(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % 7)}
	}
	return rows
}

// rangeOnID is `id OP orders.user_id` over a frame whose outer side is
// outerWidth columns wide.
func rangeOnID(outerWidth int, op token.Type) prql.Expr {
	return &prql.Binary{
		Op:    op,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: outerWidth, Name: "orders.user_id", Type: prql.TypeInt},
	}
}

// newRangeIndexJoin builds a range index join directly from a range condition,
// using the same index matching the dispatcher uses.
func newRangeIndexJoin(
	t *testing.T,
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	on prql.Expr,
	side string,
) *IndexJoinOperator {
	t.Helper()
	key, op, residual, ok := rangeJoinKey(on, len(outer.Schema()), len(inner.Schema()))
	if !ok {
		t.Fatalf("condition is not a single range join: %v", on)
	}
	indexName, probe, found := matchCompositeIndex(inner.table, []joinKey{key})
	if !found {
		t.Fatalf("no index serves the range key: %v", key)
	}
	op2, err := NewRangeIndexJoinOperator(outer, inner, innerTable, indexName, probe[0], op, residual, side, nil)
	if err != nil {
		t.Fatalf("range index join: %v", err)
	}
	return op2
}

// Contract: an equality on an indexed inner column is served by an index join
// when the inner is large enough relative to the outer.
func TestBuildJoinOperator_SelectsRangeIndexJoin(t *testing.T) {
	users, orders := rangeJoinTables(t, true)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", rangeOnID(2, token.TokenLt), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	ij, ok := op.(*IndexJoinOperator)
	if !ok {
		t.Fatalf("built %T, want *IndexJoinOperator", op)
	}
	if ij.rangeKey == nil || ij.rangeOp != token.TokenLt {
		t.Fatalf("built an index join without a range key: %+v", ij)
	}
}

// Contract: the range index join returns the same rows as the nested-loop join
// for the sides it supports (inner and left), for every range operator and both
// operand orders.
func TestRangeIndexJoin_MatchesNestedLoop(t *testing.T) {
	ops := []token.Type{token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte}
	for _, op := range ops {
		for _, side := range []string{"inner", "left"} {
			t.Run(op.String()+"/"+side, func(t *testing.T) {
				users, orders := rangeJoinTables(t, true)
				on := rangeOnID(2, op)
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

				users2, orders2 := rangeJoinTables(t, true)
				got := collectJoin(t, newRangeIndexJoin(t,
					NewTableScanOperator("users", users2),
					NewTableScanOperator("orders", orders2),
					"orders", on, side,
				))
				assertSameJoin(t, "range/"+op.String()+"/"+side, got, want)
			})
		}
	}
}

// Contract: the range predicate may name the inner column on either side of the
// comparison; the probe mirrors the operator so the rows are unchanged.
func TestRangeIndexJoin_MirroredOperand(t *testing.T) {
	// orders.user_id > id is the mirror of id < orders.user_id.
	on := &prql.Binary{
		Op:    token.TokenGt,
		Left:  &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
	}
	users, orders := rangeJoinTables(t, true)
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

	users2, orders2 := rangeJoinTables(t, true)
	got := collectJoin(t, newRangeIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	))
	assertSameJoin(t, "range-mirrored", got, want)
}

// Contract: a range join with no index on the inner key keeps the nested loop.
func TestBuildJoinOperator_RangeNoIndexStaysNestedLoop(t *testing.T) {
	users, orders := rangeJoinTables(t, false)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", rangeOnID(2, token.TokenLt), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*NestedLoopJoinOperator); !ok {
		t.Fatalf("built %T, want *NestedLoopJoinOperator", op)
	}
}

// Contract: the range join is guarded like the equi index join — an outer that is
// not small relative to the inner keeps the nested loop, so a range probe never
// scans the inner per outer row.
func TestBuildJoinOperator_RangeOuterTooLargeStaysNestedLoop(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}, {int64(2)}, {int64(3)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		rangeOrderRows1(20),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", rangeOnID(1, token.TokenLt), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*NestedLoopJoinOperator); !ok {
		t.Fatalf("built %T, want *NestedLoopJoinOperator", op)
	}
}

// Contract: a right or full join needs the whole inner set, so it never uses the
// range index join even when the inner key is indexed.
func TestBuildJoinOperator_RangeRightStaysNestedLoop(t *testing.T) {
	users, orders := rangeJoinTables(t, true)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", rangeOnID(2, token.TokenLt), "right", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*NestedLoopJoinOperator); !ok {
		t.Fatalf("built %T, want *NestedLoopJoinOperator", op)
	}
}

// Contract: a range join over a composite index's leading column probes the
// escaped prefix range and returns the same rows as the nested loop.
func TestRangeIndexJoin_CompositeLeadingColumn(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(2)}, {int64(4)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "region"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		regionalOrderRows(40),
	)
	registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "region"}, "idx_orders_user_region")

	on := rangeOnID(1, token.TokenLt)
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

	users2 := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(2)}, {int64(4)}},
	)
	orders2 := newSeededTable(t,
		[]string{"user_id", "region"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		regionalOrderRows(40),
	)
	registerCompositeIndex(t, orders2, []int{0, 1}, []string{"user_id", "region"}, "idx_orders_user_region")

	got := collectJoin(t, newRangeIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	))
	assertSameJoin(t, "range-composite", got, want)
}

// Contract: a range predicate combined with a same-side residual conjunct still
// returns the same rows as the nested loop, the residual filtering candidates.
func TestRangeIndexJoin_ResidualConjunct(t *testing.T) {
	users, orders := rangeJoinTables(t, true)
	on := &prql.Binary{
		Op:   token.TokenAnd,
		Left: rangeOnID(2, token.TokenLt),
		Right: &prql.Binary{
			Op:    token.TokenGt,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.Literal{Value: int64(1), Type: prql.TypeInt},
		},
	}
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

	users2, orders2 := rangeJoinTables(t, true)
	got := collectJoin(t, newRangeIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	))
	assertSameJoin(t, "range-residual", got, want)
}

// Contract: the range join reports one probe per outer row and decodes only the
// candidates the range selects, so its pairs-evaluated count is zero.
func TestRangeIndexJoin_Counters(t *testing.T) {
	users, orders := rangeJoinTables(t, true)
	op := newRangeIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", rangeOnID(2, token.TokenLt), "inner",
	)
	_ = collectJoin(t, op)
	c := op.Counters()
	if c.PairsEvaluated != 0 {
		t.Errorf("pairs evaluated = %d, want 0 (the range join does not evaluate pairs)", c.PairsEvaluated)
	}
	if c.IndexProbes == 0 {
		t.Errorf("index probes = %d, want one per outer row", c.IndexProbes)
	}
	if c.CandidatesDecoded == 0 {
		t.Errorf("candidates decoded = %d, want the range's matches", c.CandidatesDecoded)
	}
}

// Contract: the constructor rejects a range operator that is not a comparison.
func TestNewRangeIndexJoinOperator_RejectsNonRange(t *testing.T) {
	users, orders := rangeJoinTables(t, true)
	key := joinKey{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt}
	_, err := NewRangeIndexJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", "idx_orders_user", key, token.TokenEq, nil, "inner", nil,
	)
	if err == nil {
		t.Fatal("constructor accepted an equality operator as a range")
	}
}
