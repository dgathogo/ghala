package exec

import (
	"context"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Tests for Three-Valued Logic (3VL) in filter evaluation:
// - Unknown results (e.g. from composite equality with NULL leaves) are filtered out
// - IS NULL correctly returns true for null parent/leaf

func Test3VL_FilterEvaluation(t *testing.T) {
	compPresent := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main", 2: int64(123)},
	}
	compWithNull := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main", 2: nil},
	}
	compNull := (*CompositeValue)(nil)

	table := &TableData{
		Schema: []string{"id", "loc"},
		Rows: [][]any{
			{int64(1), compPresent},
			{int64(2), compWithNull},
			{int64(3), compNull},
		},
	}

	ctx := context.Background()

	// 1. Filter: loc == compPresent -> only row 1 matches (row 2 has leaf null -> unknown -> filtered)
	filterOp := NewFilterOperator(
		NewTableScanOperator("users", table),
		&prql.BinaryExpr{
			Op:    prql.TokenEq,
			Left:  &prql.IdentExpr{Name: "loc"},
			Right: &prql.ParamExpr{Index: 1},
		},
		[]any{compPresent},
	)

	if err := filterOp.Init(ctx); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	tup1, err := filterOp.Next(ctx)
	if err != nil || tup1 == nil {
		t.Fatalf("expected row 1, got tup=%v, err=%v", tup1, err)
	}
	if tup1.Values[0] != int64(1) {
		t.Errorf("expected id 1, got %v", tup1.Values[0])
	}

	tup2, _ := filterOp.Next(ctx)
	if tup2 != nil {
		t.Errorf("expected no more rows, got %v", tup2)
	}

	// 2. Filter: loc is null -> matches only row 3
	filterNull := NewFilterOperator(
		NewTableScanOperator("users", table),
		&prql.IsNullExpr{
			Expr: &prql.IdentExpr{Name: "loc"},
			Not:  false,
		},
		nil,
	)
	if err := filterNull.Init(ctx); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	nullTup, err := filterNull.Next(ctx)
	if err != nil || nullTup == nil {
		t.Fatalf("expected row 3 for is null, got tup=%v, err=%v", nullTup, err)
	}
	if nullTup.Values[0] != int64(3) {
		t.Errorf("expected id 3 for is null, got %v", nullTup.Values[0])
	}
}
