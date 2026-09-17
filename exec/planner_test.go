package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"zenithdb/page"
	"zenithdb/prql"
)

// Tests implementation of SPEC.md Section 6:
// "PRQL Surface, Lexer, Parser & Query Interface"
// Pipeline to Volcano execution operators:
// from -> TableScan, filter -> Filter, select/derive -> Project, sort -> Sort, take -> Limit

// MockTableProvider provides sample in-memory data for planner and operator tests.
type MockTableProvider struct {
	tables map[string]MockTable
}

type MockTable struct {
	Schema []string
	Rows   [][]any
}

func newMockCatalog() *MockTableProvider {
	return &MockTableProvider{
		tables: map[string]MockTable{
			"users": {
				Schema: []string{"id", "name", "age", "status", "location.city"},
				Rows: [][]any{
					{int64(1), "Alice", int64(30), "active", "New York"},
					{int64(2), "Bob", int64(17), "inactive", "San Francisco"},
					{int64(3), "Charlie", int64(25), "active", "London"},
					{int64(4), "Diana", int64(40), "active", "New York"},
				},
			},
			"orders": {
				Schema: []string{"id", "user_id", "price", "quantity"},
				Rows: [][]any{
					{int64(101), int64(1), 25.5, int64(2)},
					{int64(102), int64(2), 10.0, int64(5)},
					{int64(103), int64(3), 50.0, int64(1)},
				},
			},
		},
	}
}

func (m *MockTableProvider) GetTable(name string) (*MockTable, error) {
	t, ok := m.tables[name]
	if !ok {
		return nil, errors.New("table not found: " + name)
	}
	return &t, nil
}

func TestBuildPlanTableScan(t *testing.T) {
	cat := newMockCatalog()
	stmt, err := prql.ParsePipeline("from users")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	scan, ok := plan.(*TableScanOperator)
	if !ok {
		t.Fatalf("expected *TableScanOperator, got %T", plan)
	}
	if len(scan.Schema()) != 5 {
		t.Errorf("schema len mismatch: %v", scan.Schema())
	}
}

func TestBuildPlanFilterAndProject(t *testing.T) {
	cat := newMockCatalog()
	stmt, err := prql.ParsePipeline(`from users | filter status == "active" | select { id, name }`)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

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

func TestExecutePipelineFull(t *testing.T) {
	cat := newMockCatalog()
	input := `
from users
filter status == "active" and age >= 25
select { id, name, age }
sort { -age }
take 2
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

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
	cat := newMockCatalog()
	input := `from orders | derive { total = price * quantity } | filter total > 50.0 | select { id, total }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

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
	cat := newMockCatalog()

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
			stmt, err := prql.ParsePipeline(tt.query)
			if err != nil {
				// parse error is also acceptable for bad queries
				return
			}
			_, err = BuildPlan(stmt, cat, nil)
			if err == nil {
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
