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

// Contract tests for full-text (trigram) scans:
//
// - A `col ~ "needle"` predicate resolves through the text index, returning
//   exactly the rows a full scan would (case-insensitive substring).
// - A needle shorter than 3 bytes falls back to the scan.
// - The planner selects the text index for an indexable needle.

func buildTextTrigramTable(t *testing.T) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), "Jazz FM London"},
			{int64(2), "Classic Rock Radio"},
			{int64(3), "Smooth Jazz Cafe"},
			{int64(4), "Talk Radio"},
			{int64(5), nil},
		},
	)
	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "idx_name", Columns: []string{"name"}, IsText: true}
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

func textScanIDs(t *testing.T, tbl *table.Table, needle string) map[int64]bool {
	t.Helper()
	scan := NewTextScanOperator(
		"stations", "idx_name",
		&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
		needle, tbl,
	)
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

func TestTextScan_MatchesScan(t *testing.T) {
	tbl := buildTextTrigramTable(t)
	cases := []struct {
		needle string
		want   []int64
	}{
		{"jazz", []int64{1, 3}},
		{"radio", []int64{2, 4}},
		{"k radio", []int64{2, 4}},
		{"fm london", []int64{1}},
		{"zzz", nil},
		{"fm", []int64{1}}, // shorter than 3 bytes: scan fallback
	}
	for _, tc := range cases {
		t.Run(tc.needle, func(t *testing.T) {
			got := textScanIDs(t, tbl, tc.needle)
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

func TestPlanner_TextScan(t *testing.T) {
	tbl := buildTextTrigramTable(t)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	plan := mustPlan(t, `from stations | filter name ~ "jazz"`, provider, nil, nil)

	scan := findTextScan(plan)
	if scan == nil {
		t.Fatal("no text scan for a `~` predicate on an indexed column")
	}
	if scan.Needle != "jazz" {
		t.Fatalf("Needle = %q, want jazz", scan.Needle)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
}

// A needle shorter than 3 bytes cannot use the trigram index; the planner
// leaves the predicate to the filter's scan.
func TestPlanner_TextScanShortNeedleScans(t *testing.T) {
	tbl := buildTextTrigramTable(t)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	plan := mustPlan(t, `from stations | filter name ~ "fm"`, provider, nil, nil)

	if scan := findTextScan(plan); scan != nil {
		t.Fatalf("short needle pushed into a text scan on %q", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
}

func findTextScan(op Operator) *TextScanOperator {
	switch o := op.(type) {
	case *TextScanOperator:
		return o
	case *ProjectOperator:
		return findTextScan(o.Child)
	case *FilterOperator:
		return findTextScan(o.Child)
	case *SortOperator:
		return findTextScan(o.Child)
	case *LimitOperator:
		return findTextScan(o.Child)
	}
	return nil
}
