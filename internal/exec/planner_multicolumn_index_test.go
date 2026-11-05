package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: the planner resolves a predicate on the leading column of a
// multi-column index through a prefix scan, and does not use the index for a
// non-leading column.

func newMultiColumnProvider(t *testing.T) *MockTableProvider {
	t.Helper()
	tbl := newTestTable(t,
		[]string{"playlist_id", "position"},
		[]table.ColumnMeta{
			{Name: "playlist_id", TypeID: encoding.TypeInt},
			{Name: "position", TypeID: encoding.TypeInt},
		},
	)
	var nextID uint32 = 2
	tree := index.NewTree(1, func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	meta := table.IndexMeta{Name: "idx_pl_pos", Columns: []string{"playlist_id", "position"}}
	tbl.RegisterIndex(meta, tree)
	rows := [][]any{
		{int64(1), int64(0)},
		{int64(1), int64(1)},
		{int64(2), int64(0)},
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	return &MockTableProvider{tables: map[string]*table.Table{"playlist_items": tbl}}
}

func TestPlanner_MultiColumnIndex_LeadingColumnPrefixProbe(t *testing.T) {
	provider := newMultiColumnProvider(t)
	plan := mustPlan(t, `from playlist_items | filter playlist_id == 1`, provider, nil, nil)

	scan := findIndexScan(plan)
	if scan == nil {
		t.Fatal("no index scan for a leading-column filter")
	}
	if scan.IndexName != "idx_pl_pos" {
		t.Fatalf("index = %q, want idx_pl_pos", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if !scan.compositePrefix {
		t.Fatal("leading-column probe must be a prefix scan")
	}
}

func TestPlanner_MultiColumnIndex_NonLeadingColumnScans(t *testing.T) {
	provider := newMultiColumnProvider(t)
	plan := mustPlan(t, `from playlist_items | filter position == 0`, provider, nil, nil)

	if scan := findIndexScan(plan); scan != nil {
		t.Fatalf("non-leading column pushed into index scan on %q", scan.IndexName)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
}
