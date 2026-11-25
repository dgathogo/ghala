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
			"range on an indexed column is a fixed fraction",
			100, 10, "nonunique",
			ltLit(0, "k", int64(5)),
			34, // ceil(100/3)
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
