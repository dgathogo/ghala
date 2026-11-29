package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Predicate selectivity (T5.2): a filter's estimate is its child's bound reduced
// by the indexed conjuncts' selectivity — an equality on a unique index is one
// row, an equality on a non-unique index is rowCount/distinctKeys, a range on an
// indexed column is a fixed fraction — while an unindexed or unknown conjunct
// leaves the bound unchanged, so the estimate never exceeds the child's.

// filterFixture builds a one-column table of n rows whose key column takes
// distinct values (each repeated n/distinct times), optionally indexed. The
// second column v is never indexed, so an equality on it exercises the
// unindexed fallback.
func filterFixture(tb testing.TB, n, distinct int, indexKind string) *table.Table {
	tb.Helper()
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i % distinct), int64(i)}
	}
	tbl := newSeededTable(tb,
		[]string{"k", "v"},
		[]table.ColumnMeta{
			{Name: "k", TypeID: encoding.TypeInt},
			{Name: "v", TypeID: encoding.TypeInt},
		},
		rows,
	)
	switch indexKind {
	case "nonunique":
		registerIndex(tb, tbl, 0, "idx_k")
	case "unique":
		registerUniqueIndex(tb, tbl, 0, "idx_k")
	}
	return tbl
}

// registerUniqueIndex builds a tree-enforced unique single-column index over
// tbl's colIdx from its current rows.
func registerUniqueIndex(tb testing.TB, tbl *table.Table, colIdx int, name string) {
	tb.Helper()
	var nextID uint32 = 900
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
	tbl.RegisterIndex(table.IndexMeta{
		Name:     name,
		Columns:  []string{tbl.Schema()[colIdx]},
		IsUnique: true,
	}, tree)
}

// colRef is a bare column reference at frame index idx.
func colRef(idx int, name string) *prql.ColumnRef {
	return &prql.ColumnRef{Index: idx, Name: name, Type: prql.TypeInt}
}

// eqLit is `col == literal`.
func eqLit(idx int, name string, v any) prql.Expr {
	return &prql.Binary{Op: token.TokenEq, Left: colRef(idx, name), Right: &prql.Literal{Value: v}}
}

// ltLit is `col < literal`.
func ltLit(idx int, name string, v any) prql.Expr {
	return &prql.Binary{Op: token.TokenLt, Left: colRef(idx, name), Right: &prql.Literal{Value: v}}
}

// andExpr conjoins two predicates.
func andExpr(a, b prql.Expr) prql.Expr {
	return &prql.Binary{Op: token.TokenAnd, Left: a, Right: b}
}

// filterEstimate builds a filter over a scan of tbl and returns estimateRows.
func filterEstimate(tb testing.TB, tbl *table.Table, pred prql.Expr) (int, bool) {
	tb.Helper()
	op := NewFilterOperator(NewTableScanOperator("t", tbl), pred, nil)
	return estimateRows(op)
}

func TestEstimateFilterRows(t *testing.T) {
	cases := []struct {
		name     string
		n        int
		distinct int
		index    string
		pred     prql.Expr
		want     int
	}{
		{
			"equality on a unique index is one row",
			100, 100, "unique",
			eqLit(0, "k", int64(5)),
			1,
		},
		{
			"equality on a non-unique index divides by distinct keys",
			100, 10, "nonunique",
			eqLit(0, "k", int64(3)),
			10,
		},
		{
			"range on an indexed column uses exact range count",
			100, 10, "nonunique",
			ltLit(0, "k", int64(5)),
			50,
		},
		{
			"selective range on an indexed column uses exact range count",
			100, 10, "nonunique",
			&prql.Binary{Op: token.TokenGt, Left: colRef(0, "k"), Right: &prql.Literal{Value: int64(8)}},
			10,
		},
		{
			"parameterized range falls back to default fraction",
			100, 10, "nonunique",
			&prql.Binary{Op: token.TokenGt, Left: colRef(0, "k"), Right: &prql.Param{Index: 0}},
			34,
		},
		{
			"equality on an unindexed column keeps the bound",
			100, 10, "",
			eqLit(1, "v", int64(3)),
			100,
		},
		{
			"equality on an indexed column with no index keeps the bound",
			100, 10, "",
			eqLit(0, "k", int64(3)),
			100,
		},
		{
			"a conjunction multiplies the indexed selectivities",
			100, 10, "nonunique",
			andExpr(eqLit(0, "k", int64(3)), eqLit(1, "v", int64(7))),
			10, // the unindexed conjunct contributes 1
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl := filterFixture(t, tc.n, tc.distinct, tc.index)
			got, ok := filterEstimate(t, tbl, tc.pred)
			if !ok {
				t.Fatal("estimateRows reported no bound")
			}
			if got != tc.want {
				t.Errorf("estimateRows = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestEstimateFilterRowsNeverExceedsChild pins the safety property: a filter's
// estimate is never larger than its child's bound, whatever the predicate.
func TestEstimateFilterRowsNeverExceedsChild(t *testing.T) {
	tbl := filterFixture(t, 100, 10, "nonunique")
	childRows, _ := estimateRows(NewTableScanOperator("t", tbl))
	preds := []prql.Expr{
		eqLit(0, "k", int64(3)),
		ltLit(0, "k", int64(5)),
		eqLit(1, "v", int64(3)),
		andExpr(eqLit(0, "k", int64(3)), ltLit(0, "k", int64(5))),
	}
	for i, p := range preds {
		got, ok := filterEstimate(t, tbl, p)
		if !ok {
			t.Fatalf("pred %d: no bound", i)
		}
		if got > childRows {
			t.Errorf("pred %d: estimate %d exceeds child bound %d", i, got, childRows)
		}
	}
}

// TestEstimateJoinRowsDivisor pins the join cardinality estimate: when both
// sides' key columns are indexed, the product is divided by the larger distinct
// count; otherwise the product (the safe upper bound) stands.
func TestEstimateJoinRowsDivisor(t *testing.T) {
	// a.k is unique (1000 distinct), b.k has 100 distinct: the divisor is 1000,
	// so the estimate is 1000*100/1000 = 100.
	a := filterFixture(t, 1000, 1000, "nonunique")
	b := filterFixture(t, 100, 100, "nonunique")
	keys := []joinKey{{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt}}

	got, ok := estimateJoinRows(NewTableScanOperator("a", a), NewTableScanOperator("b", b), keys)
	if !ok {
		t.Fatal("estimateJoinRows reported no bound")
	}
	if got != 100 {
		t.Errorf("estimateJoinRows = %d, want 100", got)
	}

	// With no keys the product stands.
	got, ok = estimateJoinRows(NewTableScanOperator("a", a), NewTableScanOperator("b", b), nil)
	if !ok {
		t.Fatal("estimateJoinRows reported no bound")
	}
	if got != 100000 {
		t.Errorf("estimateJoinRows (no keys) = %d, want 100000", got)
	}

	// An unindexed key column leaves the product.
	unindexed := filterFixture(t, 100, 100, "")
	got, ok = estimateJoinRows(NewTableScanOperator("a", a), NewTableScanOperator("b", unindexed), keys)
	if !ok {
		t.Fatal("estimateJoinRows reported no bound")
	}
	if got != 100000 {
		t.Errorf("estimateJoinRows (unindexed inner) = %d, want 100000", got)
	}
}

// TestJoinStrategyLaterEdgeProbesIndex pins T5.3's gate: a 2-way join whose later
// edge should index-probe chooses the index join, because the first join's
// output estimate is sharpened by the distinct-key divisor rather than left as
// the full product.
func TestJoinStrategyLaterEdgeProbesIndex(t *testing.T) {
	// a.k unique (1000 distinct), b.k unique (100 distinct), c.j indexed (2000
	// rows). Join1 (a⋈b) estimates 1000*100/1000 = 100 rows; Join2 (Join1⋈c) then
	// prices the index probe at 100*(log2 2000 + 1) ≈ 1200, below the hash build
	// of 2000+100+100 = 2200.
	a := filterFixture(t, 1000, 1000, "nonunique")
	b := filterFixture(t, 100, 100, "nonunique")
	c := filterFixture(t, 2000, 2000, "nonunique")

	// Join1 frame is [a.k, a.v, b.k, b.v]: a.k == b.k is index 0 == index 2.
	on1 := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "k", Type: prql.TypeInt},
	}
	join1, err := buildJoinOperator(
		NewTableScanOperator("a", a), NewTableScanOperator("b", b), "b", on1, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join1: %v", err)
	}
	if got, _ := estimateRows(join1); got != 100 {
		t.Fatalf("join1 estimate = %d, want 100", got)
	}

	// Join2 frame is [a.k, a.v, b.k, b.v, c.k, c.v]: a.v == c.k is index 1 == 4.
	on2 := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 4, Name: "k", Type: prql.TypeInt},
	}
	join2, err := buildJoinOperator(
		join1, NewTableScanOperator("c", c), "c", on2, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join2: %v", err)
	}
	if got := joinOperatorKind(join2); got != "index" {
		t.Errorf("later edge chose %s, want index", got)
	}
}

// TestEstimateFilterRowsOverNonScan pins that a filter over a child with no
// table view (a values operator) keeps the child's bound.
func TestEstimateFilterRowsOverNonScan(t *testing.T) {
	values := NewValuesOperator(
		[]prql.Column{{Name: "k"}},
		[][]prql.Expr{
			{&prql.Literal{Value: int64(1)}},
			{&prql.Literal{Value: int64(2)}},
		},
		nil,
	)
	op := NewFilterOperator(values, eqLit(0, "k", int64(1)), nil)
	got, ok := estimateRows(op)
	if !ok {
		t.Fatal("estimateRows reported no bound")
	}
	if got != 2 {
		t.Errorf("estimateRows = %d, want 2 (the child's bound)", got)
	}
}

func TestEstimateIndexScanRows(t *testing.T) {
	t.Run("unique equality estimates 1", func(t *testing.T) {
		tbl := filterFixture(t, 100, 100, "unique")
		op := NewIndexScanOperator("t", "idx_k", colRef(0, "k"), token.TokenEq, int64(5), tbl)
		got, ok := estimateRows(op)
		if !ok || got != 1 {
			t.Fatalf("estimateRows(unique eq IndexScan) = (%d, %v), want (1, true)", got, ok)
		}
	})

	t.Run("non-unique equality divides by distinct keys", func(t *testing.T) {
		tbl := filterFixture(t, 100, 10, "nonunique")
		op := NewIndexScanOperator("t", "idx_k", colRef(0, "k"), token.TokenEq, int64(3), tbl)
		got, ok := estimateRows(op)
		if !ok || got != 10 {
			t.Fatalf("estimateRows(non-unique eq IndexScan) = (%d, %v), want (10, true)", got, ok)
		}
	})

	t.Run("range uses exact range count", func(t *testing.T) {
		tbl := filterFixture(t, 100, 10, "nonunique")
		op := NewIndexScanOperator("t", "idx_k", colRef(0, "k"), token.TokenGt, int64(3), tbl)
		got, ok := estimateRows(op)
		if !ok || got != 60 {
			t.Fatalf("estimateRows(range IndexScan) = (%d, %v), want (60, true)", got, ok)
		}
	})

	t.Run("grouped single-column aggregate bounds by distinct keys", func(t *testing.T) {
		tbl := filterFixture(t, 100, 10, "nonunique")
		agg, err := NewHashAggregateOperator(
			NewTableScanOperator("t", tbl),
			[]prql.Assignment{{Name: "k", Value: colRef(0, "k")}},
			[]prql.Assignment{{Name: "n", Value: &prql.Call{Func: "std.count"}}},
			nil,
		)
		if err != nil {
			t.Fatalf("NewHashAggregateOperator: %v", err)
		}
		got, ok := estimateRows(agg)
		if !ok || got != 10 {
			t.Fatalf("estimateRows(grouped aggregate) = (%d, %v), want (10, true)", got, ok)
		}
	})

	t.Run("range index join uses range estimate instead of hash equality divisor", func(t *testing.T) {
		a := filterFixture(t, 2, 2, "nonunique")
		b := filterFixture(t, 90, 10, "nonunique")
		ij, err := NewRangeIndexJoinOperator(
			NewTableScanOperator("a", a),
			NewTableScanOperator("b", b),
			"b", "idx_k",
			joinKey{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt},
			token.TokenLt, nil, "inner", nil,
		)
		if err != nil {
			t.Fatalf("NewRangeIndexJoinOperator: %v", err)
		}
		got, ok := estimateRows(ij)
		if !ok || got != 60 {
			t.Fatalf("estimateRows(range IndexJoin) = (%d, %v), want (60, true)", got, ok)
		}
	})
}

func TestEstimateFilterRows_Param(t *testing.T) {
	tbl := filterFixture(t, 100, 100, "unique")
	pred := &prql.Binary{
		Op:    token.TokenEq,
		Left:  colRef(0, "k"),
		Right: &prql.Param{Index: 0},
	}
	got, ok := filterEstimate(t, tbl, pred)
	if !ok || got != 1 {
		t.Fatalf("estimateRows(param eq on unique index) = (%d, %v), want (1, true)", got, ok)
	}
}

func TestEstimateJoinRows_ThroughJoinOuter(t *testing.T) {
	a := filterFixture(t, 100, 100, "nonunique")
	b := filterFixture(t, 100, 100, "nonunique")
	c := filterFixture(t, 100, 100, "nonunique")

	on1 := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "k", Type: prql.TypeInt},
	}
	join1, err := buildJoinOperator(
		NewTableScanOperator("a", a), NewTableScanOperator("b", b), "b", on1, "inner", nil,
	)
	if err != nil {
		t.Fatalf("join1: %v", err)
	}
	// Frame after join1 is [a.k, a.v, b.k, b.v]. Join c on b.k (idx 2) == c.k (idx 4).
	on2 := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 2, Name: "b.k", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 4, Name: "k", Type: prql.TypeInt},
	}
	join2, err := buildJoinOperator(join1, NewTableScanOperator("c", c), "c", on2, "inner", nil)
	if err != nil {
		t.Fatalf("join2: %v", err)
	}
	got, ok := estimateRows(join2)
	if !ok || got != 100 {
		t.Fatalf("estimateRows(3-way join) = (%d, %v), want (100, true)", got, ok)
	}
}

func TestEstimateRows_UnwrapsAnalyzeOperator(t *testing.T) {
	tbl := filterFixture(t, 100, 10, "nonunique")
	scan := NewTableScanOperator("t", tbl)
	wrapped := &analyzeOperator{child: scan, stat: &nodeStat{}}
	filter := NewFilterOperator(wrapped, eqLit(0, "k", int64(3)), nil)
	got, ok := estimateRows(filter)
	if !ok || got != 10 {
		t.Fatalf("estimateRows(filter over analyzeOperator) = (%d, %v), want (10, true)", got, ok)
	}
}
