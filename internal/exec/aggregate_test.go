package exec

import (
	"bytes"
	"math"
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

func TestAggregateFunctions(t *testing.T) {
	cat := newMockCatalog(t)
	// users ages: 30, 17, 25, 40 -> sum 112, min 17, max 40, average 28.
	plan := mustPlan(
		t,
		`from users | aggregate {s = sum age, lo = min age, hi = max age, avg = average age}`,
		cat,
		nil,
		nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	v := rows[0].Values
	if v[0] != int64(112) {
		t.Errorf("sum = %v, want 112", v[0])
	}
	if v[1] != int64(17) {
		t.Errorf("min = %v, want 17", v[1])
	}
	if v[2] != int64(40) {
		t.Errorf("max = %v, want 40", v[2])
	}
	if v[3] != 28.0 {
		t.Errorf("average = %v, want 28", v[3])
	}
}

func TestAggregateSumFloat(t *testing.T) {
	cat := newMockCatalog(t)
	// orders prices: 25.5, 10.0, 50.0 -> 85.5
	plan := mustPlan(t, `from orders | aggregate {s = sum price}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != 85.5 {
		t.Fatalf("got %v, want sum 85.5", rows)
	}
}

func TestAggregateMinMaxText(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | aggregate {lo = min name, hi = max name}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != "Alice" || rows[0].Values[1] != "Diana" {
		t.Fatalf("got %v, want [Alice Diana]", rows)
	}
}

func TestAggregateGroupSum(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | group {status} (aggregate {s = sum age})`, cat, nil, nil)
	rows := drainPlan(t, plan)
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Values[0].(string)] = r.Values[1].(int64)
	}
	// active: 30+25+40=95; inactive: 17.
	want := map[string]int64{"active": 95, "inactive": 17}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %q sum = %d, want %d", k, got[k], v)
		}
	}
}

func TestAggregateEmptyFunctions(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(
		t,
		`from empty | aggregate {s = sum id, lo = min id, hi = max id, avg = average id}`,
		cat,
		nil,
		nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	for i, v := range rows[0].Values {
		if v != nil {
			t.Errorf("column %d = %v, want NULL", i, v)
		}
	}
}

func TestAggregateNullHandling(t *testing.T) {
	cat := newAggProvider(t)
	// nullable: ids 1..5, tags a, null, a, null, b.
	plan := mustPlan(t, `from nullable | aggregate {s = sum id, c = count tag}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if rows[0].Values[0] != int64(15) {
		t.Errorf("sum = %v, want 15", rows[0].Values[0])
	}
	if rows[0].Values[1] != int64(3) {
		t.Errorf("count = %v, want 3", rows[0].Values[1])
	}
}

func TestAggregateCountDistinct(t *testing.T) {
	cat := newMockCatalog(t)
	// users statuses: active, inactive, active, active -> 2 distinct.
	plan := mustPlan(t, `from users | aggregate {d = count_distinct status}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(2) {
		t.Fatalf("got %v, want 2", rows)
	}
}

func TestAggregateCountDistinctNulls(t *testing.T) {
	cat := newAggProvider(t)
	// nullable tags: a, null, a, null, b -> 2 distinct non-null.
	plan := mustPlan(t, `from nullable | aggregate {d = count_distinct tag}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(2) {
		t.Fatalf("got %v, want 2", rows)
	}
}

func TestAggregateStddev(t *testing.T) {
	cat := newMockCatalog(t)
	// users ages 30, 17, 25, 40: mean 28, sample variance 278/3.
	plan := mustPlan(t, `from users | aggregate {sd = stddev age}`, cat, nil, nil)
	rows := drainPlan(t, plan)
	got, ok := rows[0].Values[0].(float64)
	if !ok {
		t.Fatalf("stddev = %v (%T), want float64", rows[0].Values[0], rows[0].Values[0])
	}
	want := math.Sqrt(278.0 / 3.0)
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("stddev = %v, want %v", got, want)
	}
}

func TestAggregateStddevNeedsTwoValues(t *testing.T) {
	cat := newAggProvider(t)
	plan := mustPlan(t, `from nullable | group {tag} (aggregate {sd = stddev id})`, cat, nil, nil)
	rows := drainPlan(t, plan)
	got := map[any]any{}
	for _, r := range rows {
		got[r.Values[0]] = r.Values[1]
	}
	// tag "b" has a single row -> NULL; "a" has ids 1 and 3 -> sqrt(2).
	if got["b"] != nil {
		t.Errorf("single-value group stddev = %v, want NULL", got["b"])
	}
	if sd, ok := got["a"].(float64); !ok || math.Abs(sd-math.Sqrt(2)) > 1e-9 {
		t.Errorf("group a stddev = %v, want %v", got["a"], math.Sqrt(2))
	}
}

func TestAggregateOutputOrdering(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | group {status} (aggregate {n = count this}) | sort {n}`,
		cat,
		nil,
		nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	// inactive (1) sorts before active (3).
	if rows[0].Values[1] != int64(1) || rows[1].Values[1] != int64(3) {
		t.Errorf("got %v, want ascending counts [1 3]", rows)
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

// Contract: group keys distinguish different types (an int 1 and a text "1" never
// collide) but collapse numeric values that compare equal (an int 1 and a float
// 1.0 share a key), matching CompareValues.
func TestAppendGroupKeyDistinguishesTypes(t *testing.T) {
	distinct := []any{int64(1), "1", true, nil, []byte("1")}
	seen := map[string]int{}
	for i, k := range distinct {
		s := string(appendGroupKey(nil, k))
		if prev, ok := seen[s]; ok {
			t.Errorf("key %d (%v) collides with key %d", i, k, prev)
		}
		seen[s] = i
	}
	if !bytes.Equal(appendGroupKey(nil, int64(1)), appendGroupKey(nil, float64(1))) {
		t.Error("int 1 and float 1.0 must share a group key")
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
