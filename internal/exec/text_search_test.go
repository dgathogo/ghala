package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for cross-column document search (`text.search "needle"`):
//
// - The predicate matches a row when ANY text column contains the needle,
//   case-insensitively (substring).
// - The planner resolves it through a text index covering all text columns, and
//   falls back to a scan otherwise.
// - A needle shorter than 3 bytes falls back to the scan.

func buildSearchTable(t *testing.T) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"id", "name", "genre"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "genre", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "Jazz FM", "news"},
			{int64(2), "Rock Radio", "smooth jazz"},
			{int64(3), "Talk Radio", "jazz and blues"},
		},
	)
	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "idx_text", Columns: []string{"name", "genre"}, IsText: true}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for _, row := range rows {
		keys, kerr := table.TextIndexKeysForRow(tbl, meta, row.Values, row.RowID)
		if kerr != nil {
			t.Fatalf("keys failed: %v", kerr)
		}
		for _, k := range keys {
			if err := tree.Insert(k, row.RowID); err != nil {
				t.Fatalf("Insert failed: %v", err)
			}
		}
	}
	tbl.RegisterIndex(meta, tree)
	return tbl
}

func textSearchIDs(t *testing.T, tbl *table.Table, indexName, needle string) map[int64]bool {
	t.Helper()
	op := NewTextSearchOperator("stations", indexName, needle, tbl)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()
	got := map[int64]bool{}
	for {
		tup, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		got[tup.Values[0].(int64)] = true
	}
	return got
}

func TestTextSearch_MatchesAnyColumn(t *testing.T) {
	tbl := buildSearchTable(t)
	cases := []struct {
		needle string
		want   []int64
	}{
		{"jazz", []int64{1, 2, 3}}, // name of 1; genre of 2 and 3
		{"radio", []int64{2, 3}},   // name
		{"smooth", []int64{2}},     // genre
		{"polka", nil},
		{"fm", []int64{1}}, // shorter than 3 bytes: scan fallback
	}
	for _, tc := range cases {
		t.Run(tc.needle, func(t *testing.T) {
			got := textSearchIDs(t, tbl, "idx_text", tc.needle)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for _, id := range tc.want {
				if !got[id] {
					t.Fatalf("missing %d in %v", id, got)
				}
			}
		})
	}
}

// With no index name the operator scans, returning the same rows.
func TestTextSearch_ScanFallbackWithoutIndex(t *testing.T) {
	tbl := buildSearchTable(t)
	got := textSearchIDs(t, tbl, "", "jazz")
	if len(got) != 3 {
		t.Fatalf("scan search = %v, want 3 rows", got)
	}
}

func TestPlanner_TextSearch(t *testing.T) {
	tbl := buildSearchTable(t)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	plan := mustPlan(t, `from stations | filter (text.search "jazz")`, provider, nil, nil)

	op := findTextSearch(plan)
	if op == nil {
		t.Fatal("no text search for a text.search predicate")
	}
	if op.IndexName != "idx_text" {
		t.Fatalf("IndexName = %q, want idx_text", op.IndexName)
	}
	if rows := drainPlan(t, plan); len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
}

// A text column no text index covers forces scan mode, but the results are the
// same.
func TestPlanner_TextSearchNoCoveringIndexScans(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "Jazz FM"}, {int64(2), "Rock"}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	plan := mustPlan(t, `from stations | filter (text.search "jazz")`, provider, nil, nil)

	op := findTextSearch(plan)
	if op == nil {
		t.Fatal("no text search for a text.search predicate")
	}
	if op.IndexName != "" {
		t.Fatalf("IndexName = %q, want empty (no covering index)", op.IndexName)
	}
	if rows := drainPlan(t, plan); len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
}

func TestEvalTextSearch(t *testing.T) {
	ctx := &EvalContext{Tuple: &Tuple{Values: []any{int64(1), "Jazz FM", "news"}}}
	call := func(needle any) *prql.Call {
		return &prql.Call{Func: "std.text.search", Args: []prql.CallArg{
			{Value: &prql.Literal{Value: needle, Type: prql.TypeText}},
		}}
	}
	if v, err := Eval(call("jazz"), ctx); err != nil || v != true {
		t.Fatalf("search jazz = %v, %v; want true", v, err)
	}
	if v, err := Eval(call("news"), ctx); err != nil || v != true {
		t.Fatalf("search news = %v, %v; want true", v, err)
	}
	if v, err := Eval(call("polka"), ctx); err != nil || v != false {
		t.Fatalf("search polka = %v, %v; want false", v, err)
	}
	// A NULL needle propagates NULL.
	if v, err := Eval(call(nil), ctx); err != nil || v != nil {
		t.Fatalf("search NULL = %v, %v; want NULL", v, err)
	}
}

func findTextSearch(op Operator) *TextSearchOperator {
	switch o := op.(type) {
	case *TextSearchOperator:
		return o
	case *ProjectOperator:
		return findTextSearch(o.Child)
	case *FilterOperator:
		return findTextSearch(o.Child)
	case *SortOperator:
		return findTextSearch(o.Child)
	case *LimitOperator:
		return findTextSearch(o.Child)
	}
	return nil
}
