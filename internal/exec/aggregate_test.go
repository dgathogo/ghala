package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// newAggProvider adds an empty table and a table with null group keys to the
// mock catalog.
func newAggProvider(tb testing.TB) *MockTableProvider {
	tb.Helper()
	return &MockTableProvider{
		tables: map[string]*table.Table{
			"empty": newSeededTable(tb,
				[]string{"id", "name"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "name", TypeID: encoding.TypeVarchar},
				},
				nil,
			),
			"nullable": newSeededTable(tb,
				[]string{"id", "tag"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "tag", TypeID: encoding.TypeVarchar},
				},
				[][]any{
					{int64(1), "a"},
					{int64(2), nil},
					{int64(3), "a"},
					{int64(4), nil},
					{int64(5), "b"},
				},
			),
		},
	}
}

func TestAggregateCountAll(t *testing.T) {
	cat := newMockCatalog(t)
	for _, query := range []string{
		`from users | aggregate {n = count this}`,
		`from users | aggregate {n = count}`,
		`from users | aggregate {n = count name}`,
	} {
		plan := mustPlan(t, query, cat, nil, nil)
		rows := drainPlan(t, plan)
		if len(rows) != 1 {
			t.Fatalf("%q: got %d rows, want 1", query, len(rows))
		}
		if rows[0].Values[0] != int64(4) {
			t.Errorf("%q: count = %v, want 4", query, rows[0].Values[0])
		}
	}
}

func TestAggregateGroupCount(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | group {status} (aggregate {n = count this})`, cat, nil, nil)
	rows := drainPlan(t, plan)
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Values[0].(string)] = r.Values[1].(int64)
	}
	want := map[string]int64{"active": 3, "inactive": 1}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %q count = %d, want %d", k, got[k], v)
		}
	}
}

func TestAggregateGroupMultiKey(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | group {status, location.city} (aggregate {n = count this})`,
		cat,
		nil,
		nil,
	)
	rows := drainPlan(t, plan)
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Values[0].(string)+"/"+r.Values[1].(string)] = r.Values[2].(int64)
	}
	want := map[string]int64{
		"active/New York":        2,
		"active/London":          1,
		"inactive/San Francisco": 1,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %q count = %d, want %d", k, got[k], v)
		}
	}
}

func TestAggregateEmptyInput(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from empty | aggregate {n = count this}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(0) {
		t.Fatalf("got %v, want one row with count 0", rows)
	}
}

func TestAggregateEmptyGroupedInput(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from empty | group {id} (aggregate {n = count this})`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 0 {
		t.Fatalf("got %v, want no rows", rows)
	}
}

func TestAggregateNullGroupKey(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from nullable | group {tag} (aggregate {n = count this})`, cat, nil, nil)
	rows := drainPlan(t, plan)
	got := map[any]int64{}
	for _, r := range rows {
		got[r.Values[0]] = r.Values[1].(int64)
	}
	want := map[any]int64{"a": 2, nil: 2, "b": 1}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %v count = %d, want %d", k, got[k], v)
		}
	}
}

func TestAggregateSchema(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | group {status} (aggregate {n = count this})`, cat, nil, nil)
	schema := plan.Schema()
	if len(schema) != 2 || schema[0] != "status" || schema[1] != "n" {
		t.Fatalf("schema = %v, want [status n]", schema)
	}
}

func TestAppendGroupKeyDistinguishesTypes(t *testing.T) {
	keys := []any{int64(1), "1", float64(1), true, nil, []byte("1")}
	seen := map[string]int{}
	for i, k := range keys {
		s := string(appendGroupKey(nil, k))
		if prev, ok := seen[s]; ok {
			t.Errorf("key %d (%v) collides with key %d", i, k, prev)
		}
		seen[s] = i
	}
}

func TestAppendGroupKeyStable(t *testing.T) {
	for _, v := range []any{int64(7), "x", 3.5, true, nil} {
		a := appendGroupKey(nil, v)
		b := appendGroupKey(nil, v)
		if string(a) != string(b) {
			t.Errorf("%v: unstable encoding", v)
		}
	}
}

func TestAppendGroupKeyComposite(t *testing.T) {
	rec := &composite.Record{
		TypeID: 1,
		Fields: map[catalog.FieldID]any{1: "a", 2: int64(3)},
	}
	a := appendGroupKey(nil, rec)
	b := appendGroupKey(nil, rec)
	if string(a) != string(b) {
		t.Errorf("composite encoding is unstable")
	}

	other := &composite.Record{TypeID: 1, Fields: map[catalog.FieldID]any{1: "a", 2: int64(4)}}
	c := appendGroupKey(nil, other)
	if string(a) == string(c) {
		t.Errorf("distinct composites encode identically")
	}

	n := appendGroupKey(nil, &composite.Record{TypeID: 1, Null: true})
	if string(n) == string(a) {
		t.Errorf("null composite collides with a non-null one")
	}
}
