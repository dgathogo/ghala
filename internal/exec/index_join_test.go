package exec

import (
	"reflect"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// joinTables builds users(id,name)/orders(user_id,item), optionally indexing
// orders.user_id, so an equi-join on it can probe. Order 9 has no user and user 3
// has no order, so every side has an unmatched row.
func joinTables(t *testing.T, indexInner bool) (*table.Table, *table.Table) {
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
		[][]any{{int64(1), "book"}, {int64(1), "pen"}, {int64(2), "cup"}, {int64(9), "orphan"}},
	)
	if indexInner {
		registerIndex(t, orders, 0, "idx_orders_user")
	}
	return users, orders
}

// registerIndex builds a non-unique single-column index over tbl's colIdx from
// its current rows, the way a create-table/DDL path would.
func registerIndex(tb testing.TB, tbl *table.Table, colIdx int, name string) {
	tb.Helper()
	var nextID uint32 = 500
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	rows, err := table.ScanAll(tbl)
	if err != nil {
		tb.Fatalf("scan: %v", err)
	}
	meta := tbl.ColumnMeta()[colIdx]
	for _, row := range rows {
		key, ok, err := index.EncodeIndexKey(meta.KeyMeta(), row.Values[colIdx])
		if err != nil {
			tb.Fatalf("encode: %v", err)
		}
		if !ok {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			tb.Fatalf("insert: %v", err)
		}
	}
	tbl.RegisterIndex(table.IndexMeta{Name: name, Columns: []string{tbl.Schema()[colIdx]}}, tree)
}

// joinOnID is `id == orders.user_id` over a frame whose outer side is outerWidth
// columns wide.
func joinOnID(outerWidth int) prql.Expr {
	return &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: outerWidth, Name: "orders.user_id", Type: prql.TypeInt},
	}
}

// newIndexJoin builds an index join directly from an equi-join condition, using
// the same index matching the dispatcher uses.
func newIndexJoin(
	t *testing.T,
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	on prql.Expr,
	side string,
) *IndexJoinOperator {
	t.Helper()
	keys, residual, ok := equiJoinKeys(on, len(outer.Schema()), len(inner.Schema()))
	if !ok {
		t.Fatalf("condition is not an equi-join: %v", on)
	}
	indexName, probe, found := matchCompositeIndex(inner.table, keys)
	if !found {
		t.Fatalf("no index serves the join keys: %v", keys)
	}
	op, err := NewIndexJoinOperator(outer, inner, innerTable, indexName, probe, residual, side, nil)
	if err != nil {
		t.Fatalf("index join: %v", err)
	}
	return op
}

// TestIndexJoin_ReInitAfterClose pins the operator's re-Init contract: a plan is
// re-Init'd after Close on every execution (the plan cache does exactly this),
// so a second run must reproduce the first. Close must not leave a reusable
// buffer that the next Init does not restore.
func TestIndexJoin_ReInitAfterClose(t *testing.T) {
	users, orders := joinTables(t, true)
	on := joinOnID(2)
	op := newIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner",
	)

	first := collectJoin(t, op)
	second := collectJoin(t, op)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("second run = %v, want %v", second, first)
	}
}

// Contract: the index join returns the same rows as the nested-loop join for the
// sides it supports (inner and left), including the NULL-extended unmatched outer
// row of a left join.
func TestIndexJoin_MatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left"} {
		t.Run(side, func(t *testing.T) {
			users, orders := joinTables(t, true)
			on := joinOnID(2)
			nested, err := NewNestedLoopJoinOperator(
				NewTableScanOperator("users", users),
				NewTableScanOperator("orders", orders),
				"orders", on, side, nil,
			)
			if err != nil {
				t.Fatalf("nested join: %v", err)
			}
			want := collectJoin(t, nested)

			users2, orders2 := joinTables(t, true)
			op := newIndexJoin(t,
				NewTableScanOperator("users", users2),
				NewTableScanOperator("orders", orders2),
				"orders", on, side,
			)
			got := collectJoin(t, op)

			assertSameJoin(t, side, got, want)
		})
	}
}

// Contract: a NULL key never matches. The index omits NULL-keyed inner rows and
// a NULL outer key probes nothing.
func TestIndexJoin_NullKeysDoNotMatch(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "Alice"}, {nil, "Ghost"}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "book"}, {nil, "orphan"}},
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	op := newIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnID(2), "inner",
	)
	rows := collectJoin(t, op)
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][3] != "book" {
		t.Fatalf("expected only the 1/book pair, got %v", rows)
	}
}

// Contract: an equality on an indexed inner column is served by an index join
// when the inner is large enough relative to the outer.
func TestBuildJoinOperator_SelectsIndexJoin(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		orderRows(20),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnID(1), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*IndexJoinOperator); !ok {
		t.Fatalf("built %T, want *IndexJoinOperator", op)
	}
}

// Contract: with no index on the inner key the planner keeps the hash join.
func TestBuildJoinOperator_NoIndexStaysHash(t *testing.T) {
	users, orders := joinTables(t, false)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnID(2), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*HashJoinOperator); !ok {
		t.Fatalf("built %T, want *HashJoinOperator", op)
	}
}

// Contract: a right or full join needs the whole inner set, so it never uses the
// index join even when the inner key is indexed.
func TestBuildJoinOperator_RightStaysHash(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}},
	)
	orders := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		orderRows(20),
	)
	registerIndex(t, orders, 0, "idx_orders_user")

	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnID(1), "right", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*HashJoinOperator); !ok {
		t.Fatalf("built %T, want *HashJoinOperator", op)
	}
}

// orderRows builds n single-column rows cycling over a small key set.
func orderRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % 5)}
	}
	return rows
}

// Contract: the index join decodes only the projected inner columns, keeping the
// join key so it can re-verify every candidate the index over-returns.
func TestIndexJoin_ProjectionDecodesOnlySelectedColumns(t *testing.T) {
	users, orders := joinTables(t, true)
	inner := NewTableScanOperator("orders", orders)
	inner.Project = []bool{true, false} // user_id (the key) selected, item projected out

	op := newIndexJoin(t, NewTableScanOperator("users", users), inner, "orders", joinOnID(2), "inner")
	rows := collectJoin(t, op)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %v", len(rows), rows)
	}
	for _, r := range rows {
		if r[2] == nil {
			t.Fatalf("join key column was projected out: %v", r)
		}
		if r[3] != nil {
			t.Fatalf("unselected inner column decoded: %v", r)
		}
	}
}

// Contract: the index-join benchmark fixture routes to the index join through the
// real planner, so BenchmarkIndexJoinInner measures the probe path rather than an
// accidental hash build.
func TestIndexJoinBenchFixture_UsesIndexJoin(t *testing.T) {
	cat := newIndexedJoinBenchCatalog(t, 128, 2048)
	plan := mustPlan(t,
		`from users | take 16 | join orders (id == orders.user_id) | select { id, name, orders.price }`,
		cat, nil, nil)

	proj, ok := plan.(*ProjectOperator)
	if !ok {
		t.Fatalf("plan root = %T, want *ProjectOperator", plan)
	}
	if _, ok := proj.Child.(*IndexJoinOperator); !ok {
		t.Fatalf("benched join = %T, want *IndexJoinOperator", proj.Child)
	}
}

// Contract: estimateRows gives an exact count for a leaf scan and a values
// relation, bounds a `take`, and passes a filter's child count through as an
// upper bound.
func TestEstimateRows(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}, {int64(2)}, {int64(3)}},
	)

	if n, ok := estimateRows(NewTableScanOperator("t", tbl)); !ok || n != 3 {
		t.Errorf("scan = (%d, %v), want (3, true)", n, ok)
	}

	lim := NewLimitOperator(NewTableScanOperator("t", tbl), 2, 0)
	if n, ok := estimateRows(lim); !ok || n != 2 {
		t.Errorf("limit = (%d, %v), want (2, true)", n, ok)
	}

	pred := &prql.Literal{Value: true, Type: prql.TypeBool}
	filter := NewFilterOperator(NewTableScanOperator("t", tbl), pred, nil)
	if n, ok := estimateRows(filter); !ok || n != 3 {
		t.Errorf("filter = (%d, %v), want (3, true) upper bound", n, ok)
	}

	values := NewValuesOperator(
		[]prql.Column{{Name: "a"}},
		[][]prql.Expr{
			{&prql.Literal{Value: int64(1), Type: prql.TypeInt}},
			{&prql.Literal{Value: int64(2), Type: prql.TypeInt}},
		},
		nil,
	)
	if n, ok := estimateRows(values); !ok || n != 2 {
		t.Errorf("values = (%d, %v), want (2, true)", n, ok)
	}

	if _, ok := estimateRows(nil); ok {
		t.Error("estimateRows(nil) ok = true, want false")
	}
}
