package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"zenithdb/prql"
)

func TestOperatorsLifecycle(t *testing.T) {
	cat := newMockCatalog()
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table error: %v", err)
	}

	ctx := context.Background()

	// 1. TableScan Operator
	scan := NewTableScanOperator("users", tbl)
	if len(scan.Schema()) != 5 {
		t.Errorf("schema mismatch: %v", scan.Schema())
	}
	emptyScan := NewTableScanOperator("empty", nil)
	if emptyScan.Schema() != nil {
		t.Errorf("expected nil schema for nil table")
	}
	_ = scan.Init(ctx)
	_ = scan.Close()

	// 2. Limit with Offset
	limitOp := NewLimitOperator(scan, 2, 1)
	if len(limitOp.Schema()) != 5 {
		t.Errorf("limit schema mismatch: %v", limitOp.Schema())
	}
	if err := limitOp.Init(ctx); err != nil {
		t.Fatalf("limit init error: %v", err)
	}
	defer func() { _ = limitOp.Close() }()

	var limitRows []*Tuple
	for {
		tup, err := limitOp.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("limit next error: %v", err)
		}
		limitRows = append(limitRows, tup)
	}
	// Skipped 1 (Alice), took 2 (Bob, Charlie)
	if len(limitRows) != 2 {
		t.Fatalf("expected 2 limit rows, got %d", len(limitRows))
	}
	if limitRows[0].Values[1] != "Bob" || limitRows[1].Values[1] != "Charlie" {
		t.Errorf("unexpected rows after offset: %v, %v", limitRows[0].Values, limitRows[1].Values)
	}

	// 3. Sort Operator Schema and Close
	sortOp := NewSortOperator(scan, []prql.SortField{
		{Expr: &prql.IdentExpr{Name: "id"}, Desc: false},
	})
	if len(sortOp.Schema()) != 5 {
		t.Errorf("sort schema mismatch: %v", sortOp.Schema())
	}
	_ = sortOp.Init(ctx)
	_ = sortOp.Close()

	// 4. Project Operator Close
	projOp := NewProjectOperator(scan, []prql.Expr{&prql.IdentExpr{Name: "id"}}, []string{"id"}, nil)
	_ = projOp.Init(ctx)
	_ = projOp.Close()

	// 5. Filter Operator Close
	filtOp := NewFilterOperator(scan, &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "true"}, nil)
	_ = filtOp.Init(ctx)
	_ = filtOp.Close()
}
