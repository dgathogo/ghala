package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the composite (multi-column) index nested-loop join: a
// conjunction of cross-side equalities whose inner columns are the leading
// columns of one inner index probes that index once per outer row, returning the
// same rows as the nested-loop join for inner and left sides.

// compositeJoinTables builds users(id, region, name)/orders(user_id, region,
// item), optionally indexing orders on {user_id, region} the way a composite
// primary key or create-index does. Order 9 has no user and user 3 has no order,
// so both sides have an unmatched row; user 1 has a second order under a
// different region, so a leading-column-only probe over-returns across regions.
func compositeJoinTables(t *testing.T, indexInner bool) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "region", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "us", "Alice"},
			{int64(2), "eu", "Bob"},
			{int64(3), "us", "Cara"},
		},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "region", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "us", "book"},
			{int64(1), "us", "pen"},
			{int64(1), "eu", "cup"},
			{int64(2), "eu", "mug"},
			{int64(9), "us", "orphan"},
		},
	)
	if indexInner {
		registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "region"}, "idx_orders_user_region")
	}
	return users, orders
}

// registerCompositeIndex builds a multi-column index over tbl's colIdxs from its
// current rows, using the same composite encoding the create-index path uses.
func registerCompositeIndex(
	tb testing.TB,
	tbl *table.Table,
	colIdxs []int,
	cols []string,
	name string,
) {
	tb.Helper()
	var nextID uint32 = 700
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	rows, err := table.ScanAll(tbl)
	if err != nil {
		tb.Fatalf("scan: %v", err)
	}
	metas := make([]index.KeyMeta, len(colIdxs))
	for i, ci := range colIdxs {
		metas[i] = tbl.ColumnMeta()[ci].KeyMeta()
	}
	for _, row := range rows {
		vals := make([]any, len(colIdxs))
		for i, ci := range colIdxs {
			vals[i] = row.Values[ci]
		}
		key, _, err := index.EncodeCompositeIndexKey(metas, vals)
		if err != nil {
			tb.Fatalf("encode: %v", err)
		}
		if key == nil {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			tb.Fatalf("insert: %v", err)
		}
	}
	tbl.RegisterIndex(table.IndexMeta{Name: name, Columns: cols}, tree)
}

// joinOnIDRegion is `id == orders.user_id && region == orders.region` over a
// frame whose outer side is outerWidth columns wide.
func joinOnIDRegion(outerWidth int) prql.Expr {
	eq := func(outerIdx int, outerName string, typ prql.Type, innerName string) prql.Expr {
		return &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: outerIdx, Name: outerName, Type: typ},
			Right: &prql.ColumnRef{Index: outerWidth + outerIdx, Name: innerName, Type: typ},
		}
	}
	return &prql.Binary{
		Op:    token.TokenAnd,
		Left:  eq(0, "id", prql.TypeInt, "orders.user_id"),
		Right: eq(1, "region", prql.TypeText, "orders.region"),
	}
}

// Contract: a multi-column equi-join is served by probing the composite index,
// returning the same rows as the nested-loop join for inner and left sides.
func TestIndexJoin_CompositeKeyMatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left"} {
		t.Run(side, func(t *testing.T) {
			users, orders := compositeJoinTables(t, true)
			on := joinOnIDRegion(3)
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

			users2, orders2 := compositeJoinTables(t, true)
			op := newIndexJoin(t,
				NewTableScanOperator("users", users2),
				NewTableScanOperator("orders", orders2),
				"orders", on, side,
			)
			if !op.exactKey {
				t.Fatal("composite keys covering the index must use an exact probe")
			}
			got := collectJoin(t, op)

			assertSameJoin(t, "composite/"+side, got, want)
		})
	}
}

// Contract: an equality on only the leading column of a composite index probes
// the leading prefix and still returns the same rows as the nested loop, across
// the over-returned second column.
func TestIndexJoin_CompositePrefixMatchesNestedLoop(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	on := joinOnID(3)
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)
	if len(want) != 4 {
		t.Fatalf("nested loop matched %d rows, want 4 (user 1 has three orders): %v", len(want), want)
	}

	users2, orders2 := compositeJoinTables(t, true)
	op := newIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	)
	if op.exactKey {
		t.Fatal("a single key on the leading column must use a prefix probe, not an exact one")
	}
	got := collectJoin(t, op)

	assertSameJoin(t, "composite-prefix", got, want)
}

// Contract: the dispatcher routes a multi-column equi-join with a matching
// composite index to the index join when the inner dwarfs the outer.
func TestBuildJoinOperator_SelectsCompositeIndexJoin(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id", "region"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "us"}},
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

	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnIDRegion(2), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*IndexJoinOperator); !ok {
		t.Fatalf("built %T, want *IndexJoinOperator", op)
	}
}

// Contract: the key columns may appear in any order in the condition; the probe
// still services an index whose leading columns are those keys in index order.
func TestIndexJoin_CompositeReorderedKeysMatchNestedLoop(t *testing.T) {
	eq := func(outerIdx int, outerName string, typ prql.Type, innerName string) prql.Expr {
		return &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: outerIdx, Name: outerName, Type: typ},
			Right: &prql.ColumnRef{Index: 3 + outerIdx, Name: innerName, Type: typ},
		}
	}
	// The condition lists region before id, the reverse of the index order.
	on := &prql.Binary{
		Op:    token.TokenAnd,
		Left:  eq(1, "region", prql.TypeText, "orders.region"),
		Right: eq(0, "id", prql.TypeInt, "orders.user_id"),
	}

	users, orders := compositeJoinTables(t, true)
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

	users2, orders2 := compositeJoinTables(t, true)
	op := newIndexJoin(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on, "inner",
	)
	if !op.exactKey {
		t.Fatal("reordered keys must still match the composite index exactly")
	}
	if op.keys[0].innerIdx != 0 || op.keys[1].innerIdx != 1 {
		t.Fatalf("probe keys not reordered to index order: %v", op.keys)
	}
	got := collectJoin(t, op)

	assertSameJoin(t, "composite-reordered", got, want)
}

// Contract: a NULL in any key column never matches, matching the nested loop.
func TestIndexJoin_CompositeNullKeyDoesNotMatch(t *testing.T) {
	users := newSeededTable(t,
		[]string{"id", "region"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "us"}, {int64(2), nil}},
	)
	orders := newSeededTable(t,
		[]string{"user_id", "region"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "us"}, {int64(2), "eu"}, {nil, "us"}},
	)
	registerCompositeIndex(t, orders, []int{0, 1}, []string{"user_id", "region"}, "idx_orders_user_region")

	op := newIndexJoin(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnIDRegion(2), "inner",
	)
	rows := collectJoin(t, op)
	// Only (1, us) matches: user 2 has a NULL region and order (nil, us) has a
	// NULL user_id, so neither is in the index nor matches.
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != "us" {
		t.Fatalf("expected only the (1, us) pair, got %v", rows)
	}
}

// Contract: with no composite index on the inner key columns the dispatcher keeps
// the hash join.
func TestBuildJoinOperator_CompositeNoIndexStaysHash(t *testing.T) {
	users, orders := compositeJoinTables(t, false)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", joinOnIDRegion(3), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*HashJoinOperator); !ok {
		t.Fatalf("built %T, want *HashJoinOperator", op)
	}
}

// Contract: when the inner scan's projection drops a key column the index join is
// not chosen, because a candidate could not be re-verified.
func TestIndexJoinCandidate_ProjectionDropsKeyFallsBack(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	inner := NewTableScanOperator("orders", orders)
	inner.Project = []bool{true, false, true} // region (a key column) dropped

	keys, _, ok := equiJoinKeys(joinOnIDRegion(3), 3, 3)
	if !ok {
		t.Fatal("fixture condition is not an equi-join")
	}
	if _, ok := indexJoinCandidate(NewTableScanOperator("users", users), inner, keys, "inner"); ok {
		t.Fatal("candidate accepted a projection that omits a key column")
	}
}

// regionalOrderRows builds n rows over a small (user_id, region) key set.
func regionalOrderRows(n int) [][]any {
	regions := []string{"us", "eu"}
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % 5), regions[i%len(regions)]}
	}
	return rows
}

// Contract: the constructor rejects an index whose leading columns are not the
// probe keys, so a mismatched plan cannot silently probe the wrong index.
func TestNewIndexJoinOperator_RejectsMismatchedIndex(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	keys, _, ok := equiJoinKeys(joinOnIDRegion(3), 3, 3)
	if !ok {
		t.Fatal("fixture condition is not an equi-join")
	}
	// The index leads with user_id, but these keys are ordered region-first.
	swapped := []joinKey{keys[1], keys[0]}
	_, err := NewIndexJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", "idx_orders_user_region", swapped, nil, "inner", nil,
	)
	if err == nil {
		t.Fatal("constructor accepted keys that do not match the index's leading columns")
	}
}

// Contract: the constructor rejects an unknown index name.
func TestNewIndexJoinOperator_RejectsUnknownIndex(t *testing.T) {
	users, orders := compositeJoinTables(t, true)
	keys, _, ok := equiJoinKeys(joinOnIDRegion(3), 3, 3)
	if !ok {
		t.Fatal("fixture condition is not an equi-join")
	}
	_, err := NewIndexJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", "idx_missing", keys, nil, "inner", nil,
	)
	if err == nil {
		t.Fatal("constructor accepted an unknown index name")
	}
}
