package exec

import (
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// TestCountFastPath pins the ungrouped `count` fast path: a count of every row
// over a bare table scan is answered from the view's live-row count, without
// materializing a row, while any other aggregate keeps the hash aggregate.
func TestCountFastPath(t *testing.T) {
	cat := newMockCatalog(t)

	cases := []struct {
		name      string
		query     string
		wantFast  bool
		wantRows  int
		wantCount int64 // the single count column's value; -1 to skip
	}{
		{
			name:      "ungrouped count",
			query:     `from users | aggregate { n = count }`,
			wantFast:  true,
			wantRows:  1,
			wantCount: 4,
		},
		{
			name:      "count this",
			query:     `from users | aggregate { n = count this }`,
			wantFast:  true,
			wantRows:  1,
			wantCount: 4,
		},
		{
			name:      "two counts",
			query:     `from users | aggregate { a = count, b = count }`,
			wantFast:  true,
			wantRows:  1,
			wantCount: -1,
		},
		{
			name:      "count of an expression is not the row count",
			query:     `from users | aggregate { n = count name }`,
			wantFast:  false,
			wantRows:  1,
			wantCount: 4,
		},
		{
			name:      "filtered count keeps the hash aggregate",
			query:     `from users | filter age > 18 | aggregate { n = count }`,
			wantFast:  false,
			wantRows:  1,
			wantCount: 3,
		},
		{
			name:      "grouped count keeps the hash aggregate",
			query:     `from users | group {status} (aggregate { n = count })`,
			wantFast:  false,
			wantRows:  2,
			wantCount: -1,
		},
		{
			name:      "count with another aggregate keeps the hash aggregate",
			query:     `from users | aggregate { n = count, s = sum age }`,
			wantFast:  false,
			wantRows:  1,
			wantCount: -1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(t, tc.query, cat, nil, nil)
			_, fast := plan.(*RowCountOperator)
			if fast != tc.wantFast {
				t.Errorf("fast path = %v, want %v (plan %T)", fast, tc.wantFast, plan)
			}

			rows := drainPlan(t, plan)
			if len(rows) != tc.wantRows {
				t.Fatalf("rows = %d, want %d: %v", len(rows), tc.wantRows, rows)
			}
			if tc.wantCount >= 0 && rows[0].Values[0] != tc.wantCount {
				t.Errorf("count = %v, want %d", rows[0].Values[0], tc.wantCount)
			}
		})
	}
}

// fixedProvider serves one view under any table name.
type fixedProvider struct {
	view table.View
	base *table.Table
}

func (p fixedProvider) GetTable(string) (table.View, error) { return p.view, nil }

func (p fixedProvider) GetPhysical(string) (*table.Table, error) { return p.base, nil }

// TestCountFastPath_WorkspaceView pins that the fast path reads the merged
// live-row count of a workspace view, so a transaction's staged inserts are
// counted without materializing a row.
func TestCountFastPath_WorkspaceView(t *testing.T) {
	cat := newMockCatalog(t)
	tbl := cat.tables["users"]
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("users", tbl)
	if _, _, _, err := view.InsertRows(
		[][]any{{int64(9), "Eve", int64(20), "active", "Paris"}}, nil,
	); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	plan := mustPlan(
		t, `from users | aggregate { n = count }`,
		fixedProvider{view: view, base: tbl}, nil, nil,
	)
	if _, ok := plan.(*RowCountOperator); !ok {
		t.Fatalf("plan = %T, want *RowCountOperator", plan)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(5) {
		t.Fatalf("rows = %v, want one row with count 5", rows)
	}
}

// TestCountFastPath_Explain pins that the plan text names the row-count fast
// path, so `explain` does not report a scan the plan does not perform.
func TestCountFastPath_Explain(t *testing.T) {
	cat := newMockCatalog(t)
	text, err := ExplainPlan(mustResolve(t, `from users | aggregate { n = count }`, cat, nil), cat, nil)
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	if !strings.Contains(text, "RowCount(users)") {
		t.Errorf("explain text = %q, want it to name RowCount(users)", text)
	}
}
