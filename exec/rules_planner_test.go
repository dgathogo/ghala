package exec

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"zenithdb/prql"
)

// Tests implementation of SPEC.md Section 6:
// "PRQL Surface, Lexer, Parser & Query Interface"
// Rules-Based Planner: Index scan vs sequential scan selection and simple cost model.

func newMockCatalogWithIndexes() *MockTableProvider {
	return &MockTableProvider{
		tables: map[string]*TableData{
			"users": {
				Schema: []string{"id", "name", "age", "status", "location.zip"},
				Rows: [][]any{
					{int64(1), "Alice", int64(30), "active", int64(94105)},
					{int64(2), "Bob", int64(17), "inactive", int64(94106)},
					{int64(3), "Charlie", int64(25), "active", int64(94105)},
					{int64(4), "Diana", int64(40), "active", int64(75001)},
				},
				Indexes: []IndexMeta{
					{Name: "idx_users_id", Column: "id", IsUnique: true},
					{Name: "idx_users_zip", Column: "location.zip", IsUnique: false},
				},
			},
		},
	}
}

func TestPlannerChoosesIndexScan(t *testing.T) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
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

	// Leaf of project (or child of filter if filter preserved) should be IndexScanOperator
	var idxScan *IndexScanOperator
	switch child := proj.Child.(type) {
	case *IndexScanOperator:
		idxScan = child
	case *FilterOperator:
		if is, ok := child.Child.(*IndexScanOperator); ok {
			idxScan = is
		}
	}

	if idxScan == nil {
		t.Fatalf("expected IndexScanOperator in plan, got child: %T", proj.Child)
		return
	}
	if idxScan.IndexName != "idx_users_id" {
		t.Errorf("got index name %q, want 'idx_users_id'", idxScan.IndexName)
	}

	// Execute plan and verify output
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		results = append(results, tuple)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Values[0] != int64(2) || results[0].Values[1] != "Bob" {
		t.Errorf("result mismatch: %v", results[0].Values)
	}
}

func TestPlannerChoosesSeqScanWhenNoIndex(t *testing.T) {
	cat := newMockCatalogWithIndexes()
	// 'name' has no index -> must choose TableScanOperator
	input := `from users | filter name == "Bob" | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	proj, ok := plan.(*ProjectOperator)
	if !ok {
		t.Fatalf("expected *ProjectOperator, got %T", plan)
	}

	filter, ok := proj.Child.(*FilterOperator)
	if !ok {
		t.Fatalf("expected *FilterOperator, got %T", proj.Child)
	}

	scan, ok := filter.Child.(*TableScanOperator)
	if !ok {
		t.Fatalf("expected *TableScanOperator, got %T", filter.Child)
	}
	if scan.TableName != "users" {
		t.Errorf("got table name %q, want 'users'", scan.TableName)
	}
}

func TestPlannerChoosesDottedIndex(t *testing.T) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter location.zip == 94105 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	explain, err := ExplainPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("explain plan error: %v", err)
	}
	if !strings.Contains(explain, "IndexScan") || !strings.Contains(explain, "idx_users_zip") {
		t.Errorf("explain should reference IndexScan on idx_users_zip, got: %s", explain)
	}

	// Verify execution returns Alice and Charlie (both 94105)
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		results = append(results, tuple)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 results for zip 94105, got %d", len(results))
	}
}

func TestCostModelCalculations(t *testing.T) {
	seqCost := EstimateScanCost(10000, false)
	idxCost := EstimateScanCost(10000, true)

	if idxCost >= seqCost {
		t.Errorf("index scan cost (%f) should be lower than seq scan cost (%f)", idxCost, seqCost)
	}
}
