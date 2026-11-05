package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for text prefix scans through a single-column text index:
//
// - text.starts_with(col, prefix) resolves through the index by encoding a
//   byte-prefix range, returning exactly the rows a full scan would.
// - The planner selects the index for such a predicate.

func buildTextIndexedTable(t *testing.T) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "jazz fm"},
			{int64(2), "jazz"},
			{int64(3), "jazzy"},
			{int64(4), "blues"},
			{int64(5), nil},
		},
	)
	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "idx_name", Columns: []string{"name"}}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for _, row := range rows {
		key, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, row.Values)
		if kerr != nil {
			t.Fatalf("encode failed: %v", kerr)
		}
		if !ok {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			t.Fatalf("Insert failed: %v", err)
		}
	}
	tbl.RegisterIndex(meta, tree)
	return tbl
}

func textPrefixProbe(t *testing.T, tbl *table.Table, prefix string) map[int64]bool {
	t.Helper()
	scan := NewIndexScanOperator(
		"users", "idx_name",
		&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
		token.TokenEq, nil, tbl,
	)
	scan.TextPrefix = &prefix
	if err := scan.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = scan.Close() }()
	got := map[int64]bool{}
	for {
		tup, err := scan.Next(context.Background())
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

func TestIndexScan_TextPrefix(t *testing.T) {
	tbl := buildTextIndexedTable(t)
	cases := []struct {
		prefix string
		want   []int64
	}{
		{"jazz", []int64{1, 2, 3}},
		{"jazzy", []int64{3}},
		{"j", []int64{1, 2, 3}},
		{"blues", []int64{4}},
		{"bluesy", nil},
		{"zzz", nil},
	}
	for _, tc := range cases {
		t.Run(tc.prefix, func(t *testing.T) {
			got := textPrefixProbe(t, tbl, tc.prefix)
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

func TestPlanner_TextPrefixScan(t *testing.T) {
	tbl := buildTextIndexedTable(t)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}
	plan := mustPlan(t, `from users | filter (text.starts_with name "jazz")`, provider, nil, nil)

	scan := findIndexScan(plan)
	if scan == nil {
		t.Fatal("no index scan for a text.starts_with predicate")
	}
	if scan.TextPrefix == nil || *scan.TextPrefix != "jazz" {
		t.Fatalf("TextPrefix = %v, want jazz", scan.TextPrefix)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
}

// A text.starts_with predicate on a column with no index stays a scan.
func TestPlanner_TextPrefixNonIndexedScans(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "nickname"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "nickname", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "jazz"},
			{int64(2), "blues"},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}
	plan := mustPlan(t, `from users | filter (text.starts_with nickname "jazz")`, provider, nil, nil)

	if scan := findIndexScan(plan); scan != nil {
		t.Fatalf("non-indexed column pushed into index scan on %q", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
}
