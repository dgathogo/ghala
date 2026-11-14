package exec

import (
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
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

// newCountDistinctCatalog builds a table with a primary key, a unique index, a
// non-unique column, and a nullable unique column, for the count_distinct fast
// path tests.
func newCountDistinctCatalog(tb testing.TB) *MockTableProvider {
	tb.Helper()
	users := newSeededTable(tb,
		[]string{"id", "email", "status", "nickname", "age"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar},
			{Name: "status", TypeID: encoding.TypeVarchar},
			{Name: "nickname", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "age", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(1), "a@x", "active", "al", int64(30)},
			{int64(2), "b@x", "inactive", "bob", int64(17)},
			{int64(3), "c@x", "active", "chuck", int64(25)},
			{int64(4), "d@x", "active", nil, int64(40)},
		},
	)
	users.RegisterIndex(
		table.IndexMeta{Name: "idx_users_email", Columns: []string{"email"}, IsUnique: true},
		nil,
	)
	users.RegisterIndex(
		table.IndexMeta{Name: "idx_users_nickname", Columns: []string{"nickname"}, IsUnique: true},
		nil,
	)
	// pairs has a composite primary key: neither column is unique on its own.
	pairs := newSeededTable(tb,
		[]string{"a", "b"},
		[]table.ColumnMeta{
			{Name: "a", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "b", TypeID: encoding.TypeInt, IsPrimary: true},
		},
		[][]any{
			{int64(1), int64(1)},
			{int64(1), int64(2)},
			{int64(2), int64(1)},
		},
	)
	return &MockTableProvider{tables: map[string]*table.Table{"users": users, "pairs": pairs}}
}

// TestCountDistinctFastPath pins the `count_distinct` fast path: over a unique,
// non-null column it is the row count, answered without scanning; over a
// non-unique or nullable column it keeps the hash aggregate.
func TestCountDistinctFastPath(t *testing.T) {
	cat := newCountDistinctCatalog(t)

	cases := []struct {
		name     string
		query    string
		wantFast bool
		want     int64 // the single count column's value; -1 to skip
	}{
		{
			name:     "primary key",
			query:    `from users | aggregate { n = count_distinct id }`,
			wantFast: true,
			want:     4,
		},
		{
			name:     "unique index",
			query:    `from users | aggregate { n = count_distinct email }`,
			wantFast: true,
			want:     4,
		},
		{
			name:     "non-unique column keeps the hash aggregate",
			query:    `from users | aggregate { n = count_distinct status }`,
			wantFast: false,
			want:     2,
		},
		{
			name:     "nullable unique column keeps the hash aggregate",
			query:    `from users | aggregate { n = count_distinct nickname }`,
			wantFast: false,
			want:     3,
		},
		{
			name:     "filtered count_distinct keeps the hash aggregate",
			query:    `from users | filter age > 18 | aggregate { n = count_distinct id }`,
			wantFast: false,
			want:     3,
		},
		{
			name:     "count_distinct with another aggregate keeps the hash aggregate",
			query:    `from users | aggregate { n = count_distinct id, s = sum age }`,
			wantFast: false,
			want:     -1,
		},
		{
			name:     "composite primary-key column keeps the hash aggregate",
			query:    `from pairs | aggregate { n = count_distinct a }`,
			wantFast: false,
			want:     2,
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
			if len(rows) != 1 {
				t.Fatalf("rows = %d, want 1: %v", len(rows), rows)
			}
			if tc.want >= 0 && rows[0].Values[0] != tc.want {
				t.Errorf("count = %v, want %d", rows[0].Values[0], tc.want)
			}
		})
	}
}

// TestCountDistinctFastPath_WorkspaceView pins that the fast path reads the
// merged live-row count of a workspace view, so a transaction's staged insert is
// counted without materializing a row.
func TestCountDistinctFastPath_WorkspaceView(t *testing.T) {
	cat := newCountDistinctCatalog(t)
	tbl := cat.tables["users"]
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("users", tbl)
	if _, _, _, err := view.InsertRows(
		[][]any{{int64(5), "e@x", "active", "eve", int64(22)}}, nil,
	); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	plan := mustPlan(
		t, `from users | aggregate { n = count_distinct id }`,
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
