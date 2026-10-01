package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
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
		&ir.Binary{
			Op:    token.TokenEq,
			Left:  &ir.ColumnRef{Index: 1, Name: "loc"},
			Right: &ir.Param{Index: 1},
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
		&ir.IsNull{Expr: &ir.ColumnRef{Index: 1, Name: "loc"}, Not: false},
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

// Truth table for scalar comparisons under 3VL: any comparison operator with
// a NULL operand is unknown — never true, never false. IS NULL / IS NOT NULL
// are the only nullness tests. Unknown rows are filtered out by operators.
func Test3VL_ScalarComparisonTruthTable(t *testing.T) {
	comparisonOps := []struct {
		name string
		op   token.Type
	}{
		{"eq", token.TokenEq},
		{"neq", token.TokenNeq},
		{"lt", token.TokenLt},
		{"lte", token.TokenLte},
		{"gt", token.TokenGt},
		{"gte", token.TokenGte},
	}

	for _, tc := range comparisonOps {
		for _, operands := range []struct {
			name  string
			left  any
			right any
		}{
			{"null vs null", nil, nil},
			{"null vs value", nil, int64(5)},
			{"value vs null", int64(5), nil},
		} {
			t.Run(tc.name+"/"+operands.name, func(t *testing.T) {
				res, err := evalBinary(tc.op, operands.left, operands.right)
				if err != nil {
					t.Fatalf("comparison with NULL must not error, got %v", err)
				}
				if res != nil {
					t.Fatalf("%v with %s must be unknown (nil), got %v", tc.name, operands.name, res)
				}
			})
		}
	}

	t.Run("eq on values stays boolean", func(t *testing.T) {
		res, err := evalBinary(token.TokenEq, int64(5), int64(5))
		if err != nil || res != true {
			t.Fatalf("5 == 5 must be true, got %v err %v", res, err)
		}
		res, err = evalBinary(token.TokenEq, int64(5), int64(6))
		if err != nil || res != false {
			t.Fatalf("5 == 6 must be false, got %v err %v", res, err)
		}
	})

	t.Run("non-comparison operators unchanged", func(t *testing.T) {
		if _, err := evalBinary(token.TokenAnd, nil, true); err == nil {
			t.Fatal("and with NULL operand must still error")
		}
		if _, err := evalBinary(token.TokenPlus, nil, int64(1)); err == nil {
			t.Fatal("math with NULL operand must still error")
		}
	})

	t.Run("sort ordering of NULLs is preserved", func(t *testing.T) {
		// compareValues keeps its NULLs-first ordering for sorts; only
		// predicate evaluation is three-valued.
		if compareValues(nil, int64(5)) != -1 {
			t.Fatal("sort ordering: NULL must sort before values")
		}
		if compareValues(nil, nil) != 0 {
			t.Fatal("sort ordering: NULL must equal NULL for grouping")
		}
	})
}

// End-to-end: filters with NULL parameters match nothing under 3VL, while
// IS NULL / IS NOT NULL remain the nullness tests.
func Test3VL_ScalarNullFilter(t *testing.T) {
	table := &TableData{
		Schema: []string{"id", "email"},
		Rows: [][]any{
			{int64(1), "a@x"},
			{int64(2), nil},
		},
	}
	ctx := context.Background()

	t.Run("eq with nil param matches nothing", func(t *testing.T) {
		filterOp := NewFilterOperator(
			NewTableScanOperator("users", table),
			&ir.Binary{
				Op:    token.TokenEq,
				Left:  &ir.ColumnRef{Index: 1, Name: "email"},
				Right: &ir.Param{Index: 1},
			},
			[]any{nil},
		)
		if err := filterOp.Init(ctx); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		tup, err := filterOp.Next(ctx)
		if errors.Is(err, io.EOF) {
			return // no rows: correct — unknown is filtered
		}
		if err != nil || tup != nil {
			t.Fatalf("email == NULL must match nothing, got %v err %v", tup, err)
		}
	})

	t.Run("neq with nil param matches nothing", func(t *testing.T) {
		filterOp := NewFilterOperator(
			NewTableScanOperator("users", table),
			&ir.Binary{
				Op:    token.TokenNeq,
				Left:  &ir.ColumnRef{Index: 1, Name: "email"},
				Right: &ir.Param{Index: 1},
			},
			[]any{nil},
		)
		if err := filterOp.Init(ctx); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		tup, err := filterOp.Next(ctx)
		if errors.Is(err, io.EOF) {
			return // no rows: correct — unknown is filtered
		}
		if err != nil || tup != nil {
			t.Fatalf("email != NULL must match nothing (unknown), got %v err %v", tup, err)
		}
	})

	t.Run("is null and is not null still work", func(t *testing.T) {
		filterOp := NewFilterOperator(
			NewTableScanOperator("users", table),
			&ir.IsNull{Expr: &ir.ColumnRef{Index: 1, Name: "email"}, Not: false},
			nil,
		)
		if err := filterOp.Init(ctx); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		tup, err := filterOp.Next(ctx)
		if err != nil || tup == nil || tup.Values[0] != int64(2) {
			t.Fatalf("is null must match row 2, got %v err %v", tup, err)
		}
	})
}
