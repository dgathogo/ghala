package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Tests pipeline to Volcano execution operators:
// from -> TableScan, filter -> Filter, select/derive -> Project, sort -> Sort, take -> Limit

// MockTableProvider provides sample in-memory data for planner and operator tests.
type MockTableProvider struct {
	tables map[string]*table.Table
}

func newMockCatalog(tb testing.TB) *MockTableProvider {
	tb.Helper()
	return &MockTableProvider{
		tables: map[string]*table.Table{
			"users": newSeededTable(tb,
				[]string{"id", "name", "age", "status", "location.city"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "name", TypeID: encoding.TypeVarchar},
					{Name: "age", TypeID: encoding.TypeInt},
					{Name: "status", TypeID: encoding.TypeVarchar},
					{Name: "location.city", TypeID: encoding.TypeVarchar},
				},
				[][]any{
					{int64(1), "Alice", int64(30), "active", "New York"},
					{int64(2), "Bob", int64(17), "inactive", "San Francisco"},
					{int64(3), "Charlie", int64(25), "active", "London"},
					{int64(4), "Diana", int64(40), "active", "New York"},
				},
			),
			"orders": newSeededTable(tb,
				[]string{"id", "user_id", "price", "quantity"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "user_id", TypeID: encoding.TypeInt},
					{Name: "price", TypeID: encoding.TypeDouble},
					{Name: "quantity", TypeID: encoding.TypeInt},
				},
				[][]any{
					{int64(101), int64(1), 25.5, int64(2)},
					{int64(102), int64(2), 10.0, int64(5)},
					{int64(103), int64(3), 50.0, int64(1)},
				},
			),
		},
	}
}

func (m *MockTableProvider) GetTable(name string) (table.View, error) {
	t, ok := m.tables[name]
	if !ok {
		return nil, errors.New("table not found: " + name)
	}
	return t, nil
}

// GetPhysical exposes the concrete table for the sanctioned DDL escape hatch.
func (m *MockTableProvider) GetPhysical(name string) (*table.Table, error) {
	t, ok := m.tables[name]
	if !ok {
		return nil, errors.New("table not found: " + name)
	}
	return t, nil
}

func TestBuildPlanTableScan(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, "from users", cat, nil, nil)

	scan, ok := plan.(*TableScanOperator)
	if !ok {
		t.Fatalf("expected *TableScanOperator, got %T", plan)
	}
	if len(scan.Schema()) != 5 {
		t.Errorf("schema len mismatch: %v", scan.Schema())
	}
}

func TestBuildPlanFilterAndProject(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | filter status == "active" | select { id, name }`,
		cat,
		nil,
		nil,
	)

	// Root should be ProjectOperator
	proj, ok := plan.(*ProjectOperator)
	if !ok {
		t.Fatalf("expected *ProjectOperator, got %T", plan)
	}
	if len(proj.Schema()) != 2 || proj.Schema()[0] != "id" || proj.Schema()[1] != "name" {
		t.Errorf("project schema mismatch: %v", proj.Schema())
	}

	// Child of Project should be FilterOperator
	filter, ok := proj.Child.(*FilterOperator)
	if !ok {
		t.Fatalf("expected child *FilterOperator, got %T", proj.Child)
	}

	// Child of Filter should be TableScanOperator
	if _, ok := filter.Child.(*TableScanOperator); !ok {
		t.Fatalf("expected child of filter *TableScanOperator, got %T", filter.Child)
	}
}

func TestSelectAliasAndExclude(t *testing.T) {
	cat := newMockCatalog(t)

	// Aliasing: `who = name`.
	aliasPlan := mustPlan(t, `from users | select { who = name, id } | sort { id }`, cat, nil, nil)
	if got := aliasPlan.Schema(); len(got) != 2 || got[0] != "who" || got[1] != "id" {
		t.Errorf("alias schema = %v, want [who id]", got)
	}

	ctx := context.Background()
	if err := aliasPlan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = aliasPlan.Close() }()
	first, err := aliasPlan.Next(ctx)
	if err != nil {
		t.Fatalf("next error: %v", err)
	}
	if first.Values[0] != "Alice" || first.Values[1] != int64(1) {
		t.Errorf("aliased row = %v, want [Alice 1]", first.Values)
	}

	// Exclusion: drop age, status, and the composite location.city.
	exclPlan := mustPlan(t, `from users | select !{age, status, location.city}`, cat, nil, nil)
	if got := exclPlan.Schema(); len(got) != 2 || got[0] != "id" || got[1] != "name" {
		t.Errorf("exclude schema = %v, want [id name]", got)
	}
}

func TestNamedParameter(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | filter id == $id | select { name }`,
		cat,
		nil,
		[]any{int64(2)},
	)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next error: %v", err)
	}
	if tup.Values[0] != "Bob" {
		t.Errorf("name = %v, want Bob", tup.Values[0])
	}
}

func TestNumericParameterIsPositional(t *testing.T) {
	cat := newMockCatalog(t)
	// $2 is the second argument, not the first.
	plan := mustPlan(
		t,
		`from users | filter id == $2 | select { name }`,
		cat,
		nil,
		[]any{int64(0), int64(2)},
	)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next error: %v", err)
	}
	if tup.Values[0] != "Bob" {
		t.Errorf("name = %v, want Bob", tup.Values[0])
	}
}

func TestSubquery(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from (from users | filter status == "active") | select { id, name } | sort { id }`,
		cat,
		nil,
		nil,
	)
	if got := plan.Schema(); len(got) != 2 || got[0] != "id" || got[1] != "name" {
		t.Errorf("schema = %v, want [id name]", got)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()
	var ids []any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		ids = append(ids, tup.Values[0])
	}
	if len(ids) != 3 || ids[0] != int64(1) || ids[1] != int64(3) || ids[2] != int64(4) {
		t.Errorf("ids = %v, want [1 3 4]", ids)
	}
}

func TestRelationLiteral(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from [{a = 1, b = false}, {a = 2, b = true}, {a = 3, b = true}] | filter b == true | select { a } | sort { a }`,
		cat,
		nil,
		nil,
	)
	if got := plan.Schema(); len(got) != 1 || got[0] != "a" {
		t.Errorf("schema = %v, want [a]", got)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()
	var got []any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		got = append(got, tup.Values[0])
	}
	if len(got) != 2 || got[0] != int64(2) || got[1] != int64(3) {
		t.Errorf("rows = %v, want [2 3]", got)
	}
}

func TestFromAlias(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from u = users | select { u.id, u.name } | sort { id }`, cat, nil, nil)
	if got := plan.Schema(); len(got) != 2 || got[0] != "id" || got[1] != "name" {
		t.Errorf("alias schema = %v, want [id name]", got)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()
	first, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next error: %v", err)
	}
	if first.Values[0] != int64(1) || first.Values[1] != "Alice" {
		t.Errorf("aliased row = %v, want [1 Alice]", first.Values)
	}
}

func TestTakeRange(t *testing.T) {
	cat := newMockCatalog(t)

	tests := []struct {
		query string
		names []string
	}{
		{"from users | take 2..3", []string{"Bob", "Charlie"}},
		{"from users | take 3..", []string{"Charlie", "Diana"}},
		{"from users | take ..2", []string{"Alice", "Bob"}},
	}
	for _, tt := range tests {
		plan := mustPlan(t, tt.query, cat, nil, nil)
		names := drainColumn(t, plan, 1)
		if len(names) != len(tt.names) {
			t.Fatalf("%q: got %v, want %v", tt.query, names, tt.names)
		}
		for i := range names {
			if names[i] != tt.names[i] {
				t.Errorf("%q: row %d = %q, want %q", tt.query, i, names[i], tt.names[i])
			}
		}
	}
}

// TestTakeParameterized exercises `take` bounds bound at plan time. The bounds
// are integer expressions evaluated when the plan is built, so pagination
// (`LIMIT ? OFFSET ?`) works.
func TestTakeParameterized(t *testing.T) {
	cat := newMockCatalog(t)

	tests := []struct {
		query  string
		params []any
		names  []string
	}{
		{"from users | take $1", []any{int64(2)}, []string{"Alice", "Bob"}},
		{"from users | take $1..$2", []any{int64(2), int64(3)}, []string{"Bob", "Charlie"}},
		{"from users | take $1..", []any{int64(3)}, []string{"Charlie", "Diana"}},
		{"from users | take ..$1", []any{int64(2)}, []string{"Alice", "Bob"}},
	}
	for _, tt := range tests {
		plan := mustPlan(t, tt.query, cat, nil, tt.params)
		names := drainColumn(t, plan, 1)
		if len(names) != len(tt.names) {
			t.Fatalf("%q: got %v, want %v", tt.query, names, tt.names)
		}
		for i := range names {
			if names[i] != tt.names[i] {
				t.Errorf("%q: row %d = %q, want %q", tt.query, i, names[i], tt.names[i])
			}
		}
	}
}

// TestTakeBoundsErrors checks that take bounds are validated when the plan is
// built, so a parameterized bound is checked once it is bound.
func TestTakeBoundsErrors(t *testing.T) {
	cat := newMockCatalog(t)
	tests := []struct {
		query  string
		params []any
	}{
		{"from users | take 5..3", nil},
		{"from users | take 0..5", nil},
		{"from users | take $1..$2", []any{int64(5), int64(3)}},
		{"from users | take $1", []any{int64(-1)}},
	}
	for _, tt := range tests {
		if _, err := resolveAndBuild(tt.query, cat, nil, tt.params); err == nil {
			t.Errorf("expected an error for %q with params %v", tt.query, tt.params)
		}
	}
}

// drainColumn runs a plan to completion and returns the values of one column.
func drainColumn(t *testing.T, plan Operator, col int) []any {
	t.Helper()
	rows := drainPlan(t, plan)
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r.Values[col]
	}
	return out
}

func TestExecutePipelineFull(t *testing.T) {
	cat := newMockCatalog(t)
	input := `
from users
filter status == "active" && age >= 25
select { id, name, age }
sort { -age }
take 2
`
	plan := mustPlan(t, input, cat, nil, nil)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("plan init error: %v", err)
	}
	defer func() {
		_ = plan.Close()
	}()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("plan next error: %v", err)
		}
		results = append(results, tuple)
	}

	// Active and age >= 25: Diana (40), Alice (30), Charlie (25)
	// Sorted by -age: Diana (40), Alice (30), Charlie (25)
	// Take 2: Diana, Alice
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	// Row 0: Diana (40)
	if results[0].Values[1] != "Diana" || results[0].Values[2] != int64(40) {
		t.Errorf("result 0 mismatch: %v", results[0].Values)
	}
	// Row 1: Alice (30)
	if results[1].Values[1] != "Alice" || results[1].Values[2] != int64(30) {
		t.Errorf("result 1 mismatch: %v", results[1].Values)
	}
}

func TestExecuteDerive(t *testing.T) {
	cat := newMockCatalog(t)
	input := `from orders | derive { total = price * quantity } | filter total > 50.0 | select { id, total }`
	plan := mustPlan(t, input, cat, nil, nil)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("plan init error: %v", err)
	}
	defer func() {
		_ = plan.Close()
	}()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("plan next error: %v", err)
		}
		results = append(results, tuple)
	}

	// orders:
	// 101: 25.5 * 2 = 51.0 > 50.0 (match)
	// 102: 10.0 * 5 = 50.0 not > 50.0
	// 103: 50.0 * 1 = 50.0 not > 50.0
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Values[0] != int64(101) || results[0].Values[1] != 51.0 {
		t.Errorf("unexpected tuple values: %v", results[0].Values)
	}
}

func TestBuildPlanErrors(t *testing.T) {
	cat := newMockCatalog(t)

	tests := []struct {
		name  string
		query string
	}{
		{"unknown table", "from unknown_table"},
		{"negative take", "from users | take -5"},
		{"invalid column in select", "from users | select { non_existent_col }"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := resolveAndBuild(tt.query, cat, nil, nil); err == nil {
				t.Fatalf("expected error for %q, got nil", tt.query)
			}
		})
	}
}

func TestTupleMethods(t *testing.T) {
	tup := &Tuple{
		RowID:  page.RowID(12345),
		Values: []any{int64(1), "Alice"},
	}
	if tup.RowID != 12345 {
		t.Errorf("RowID mismatch: %v", tup.RowID)
	}
	if len(tup.Values) != 2 {
		t.Errorf("Values mismatch: %v", tup.Values)
	}
}
