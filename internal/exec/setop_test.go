package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: `append` (union all), `remove` (except all), and `intersect`
// (intersect all) combine two relations with matching schemas.

func newSetOpProvider(tb testing.TB) *MockTableProvider {
	tb.Helper()
	cols := []table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "name", TypeID: encoding.TypeVarchar},
	}
	return &MockTableProvider{
		tables: map[string]*table.Table{
			"a": newSeededTable(tb, []string{"id", "name"}, cols, [][]any{
				{int64(1), "x"},
				{int64(2), "y"},
				{int64(2), "y"},
			}),
			"b": newSeededTable(tb, []string{"id", "name"}, cols, [][]any{
				{int64(2), "y"},
				{int64(3), "z"},
			}),
			// c has the same columns in the opposite order.
			"c": newSeededTable(tb,
				[]string{"name", "id"},
				[]table.ColumnMeta{
					{Name: "name", TypeID: encoding.TypeVarchar},
					{Name: "id", TypeID: encoding.TypeInt},
				},
				[][]any{{"w", int64(4)}},
			),
			// d has an extra column.
			"d": newSeededTable(tb,
				[]string{"id", "name", "extra"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "name", TypeID: encoding.TypeVarchar},
					{Name: "extra", TypeID: encoding.TypeInt},
				},
				[][]any{{int64(5), "v", int64(9)}},
			),
		},
	}
}

func TestAppend(t *testing.T) {
	cat := newSetOpProvider(t)
	rows := drainPlan(t, mustPlan(t, `from a | append b`, cat, nil, nil))
	if len(rows) != 5 {
		t.Fatalf("got %d rows, want 5 (3 + 2)", len(rows))
	}
}

func TestRemove(t *testing.T) {
	cat := newSetOpProvider(t)
	// a = (1,x),(2,y),(2,y); b = (2,y),(3,z). EXCEPT ALL cancels one (2,y).
	rows := drainPlan(t, mustPlan(t, `from a | remove b`, cat, nil, nil))
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].Values[0] != int64(1) || rows[1].Values[0] != int64(2) {
		t.Fatalf("rows = %v, %v; want (1,x) and (2,y)", rows[0].Values, rows[1].Values)
	}
}

func TestIntersect(t *testing.T) {
	cat := newSetOpProvider(t)
	// INTERSECT ALL keeps one (2,y) — the multiset minimum.
	rows := drainPlan(t, mustPlan(t, `from a | intersect b`, cat, nil, nil))
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].Values[0] != int64(2) || rows[0].Values[1] != "y" {
		t.Fatalf("row = %v, want (2, y)", rows[0].Values)
	}
}

func TestAppendByNameReorders(t *testing.T) {
	cat := newSetOpProvider(t)
	// c is (name, id); by:name aligns it to a's (id, name).
	rows := drainPlan(t, mustPlan(t, `from a | append by:name c`, cat, nil, nil))
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	last := rows[3].Values
	if last[0] != int64(4) || last[1] != "w" {
		t.Fatalf("last row = %v, want (4, w)", last)
	}
}

func TestAppendByNameFillsMissing(t *testing.T) {
	cat := newSetOpProvider(t)
	// d has an extra column; a's rows get NULL for it.
	rows := drainPlan(t, mustPlan(t, `from a | append by:name d`, cat, nil, nil))
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	if len(rows[0].Values) != 3 {
		t.Fatalf("row width = %d, want 3", len(rows[0].Values))
	}
	if rows[0].Values[2] != nil {
		t.Fatalf("a's extra column = %v, want NULL", rows[0].Values[2])
	}
	if rows[3].Values[2] != int64(9) {
		t.Fatalf("d's extra column = %v, want 9", rows[3].Values[2])
	}
}

func TestSetOpColumnCountMismatch(t *testing.T) {
	cat := newSetOpProvider(t)
	// d has three columns; a has two.
	if _, err := resolveAndBuild(`from a | append d`, cat, nil, nil); err == nil {
		t.Fatal("expected an error for a column-count mismatch")
	}
	if _, err := resolveAndBuild(`from a | remove d`, cat, nil, nil); err == nil {
		t.Fatal("expected an error for a column-count mismatch")
	}
}
