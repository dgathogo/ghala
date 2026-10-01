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

// Tests for PRQL's null-as-value semantics:
// - null is a value: null == null is true, null != null is false
// - a NULL sorts before any non-NULL
// - x == null / x != null are nullness tests (normalized to ir.IsNull in sema)

func TestNullAsValue_CompositeFilter(t *testing.T) {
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

	// loc == compPresent -> only row 1 (row 2 has a NULL leaf, row 3 is NULL).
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
	if tup2, _ := filterOp.Next(ctx); tup2 != nil {
		t.Errorf("expected no more rows, got %v", tup2)
	}

	// loc is null -> matches only row 3.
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

// Truth table for scalar comparisons under null-as-value: null equals null and
// sorts before any non-null.
func TestNullAsValue_ScalarComparison(t *testing.T) {
	cases := []struct {
		op    token.Type
		left  any
		right any
		want  bool
	}{
		{token.TokenEq, nil, nil, true},
		{token.TokenEq, nil, int64(5), false},
		{token.TokenEq, int64(5), nil, false},
		{token.TokenNeq, nil, nil, false},
		{token.TokenNeq, nil, int64(5), true},
		{token.TokenNeq, int64(5), nil, true},
		{token.TokenLt, nil, nil, false},
		{token.TokenLt, nil, int64(5), true},
		{token.TokenLt, int64(5), nil, false},
		{token.TokenLte, nil, nil, true},
		{token.TokenLte, nil, int64(5), true},
		{token.TokenLte, int64(5), nil, false},
		{token.TokenGt, nil, nil, false},
		{token.TokenGt, nil, int64(5), false},
		{token.TokenGt, int64(5), nil, true},
		{token.TokenGte, nil, nil, true},
		{token.TokenGte, nil, int64(5), false},
		{token.TokenGte, int64(5), nil, true},
	}
	for _, c := range cases {
		got, err := evalBinary(c.op, c.left, c.right)
		if err != nil {
			t.Fatalf("%v(%v, %v) errored: %v", c.op, c.left, c.right, err)
		}
		if got != c.want {
			t.Errorf("%v(%v, %v) = %v, want %v", c.op, c.left, c.right, got, c.want)
		}
	}

	t.Run("non-comparison operators unchanged", func(t *testing.T) {
		if _, err := evalBinary(token.TokenAnd, nil, true); err == nil {
			t.Error("and with a NULL operand must still error")
		}
		if _, err := evalBinary(token.TokenPlus, nil, int64(1)); err == nil {
			t.Error("math with a NULL operand must still error")
		}
	})

	t.Run("sort ordering of NULLs is preserved", func(t *testing.T) {
		if compareValues(nil, int64(5)) != -1 {
			t.Error("sort ordering: NULL must sort before values")
		}
		if compareValues(nil, nil) != 0 {
			t.Error("sort ordering: NULL must equal NULL")
		}
	})
}

// End-to-end: a NULL parameter compares as a value, so `email == NULL` matches
// the NULL row and `email != NULL` matches the non-NULL row.
func TestNullAsValue_ScalarNullFilter(t *testing.T) {
	table := &TableData{
		Schema: []string{"id", "email"},
		Rows: [][]any{
			{int64(1), "a@x"},
			{int64(2), nil},
		},
	}
	ctx := context.Background()

	firstID := func(t *testing.T, pred ir.Expr, params []any) any {
		t.Helper()
		op := NewFilterOperator(NewTableScanOperator("users", table), pred, params)
		if err := op.Init(ctx); err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		tup, err := op.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			return nil
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		return tup.Values[0]
	}

	eq := &ir.Binary{Op: token.TokenEq, Left: &ir.ColumnRef{Index: 1, Name: "email"}, Right: &ir.Param{Index: 1}}
	if got := firstID(t, eq, []any{nil}); got != int64(2) {
		t.Errorf("email == NULL must match row 2, got %v", got)
	}

	neq := &ir.Binary{Op: token.TokenNeq, Left: &ir.ColumnRef{Index: 1, Name: "email"}, Right: &ir.Param{Index: 1}}
	if got := firstID(t, neq, []any{nil}); got != int64(1) {
		t.Errorf("email != NULL must match row 1, got %v", got)
	}

	isNull := &ir.IsNull{Expr: &ir.ColumnRef{Index: 1, Name: "email"}, Not: false}
	if got := firstID(t, isNull, nil); got != int64(2) {
		t.Errorf("is null must match row 2, got %v", got)
	}
}
