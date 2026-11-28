package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Null semantics. PRQL treats a literal `null` as a value (`null == null` is
// true) but leaves column comparisons to the database. ZenithDB implements the
// literal half in sema, which rewrites `x == null` to a nullness test and folds
// `null == null`. Every comparison that reaches evalBinary is therefore a
// column/parameter comparison and uses SQL semantics: a NULL operand is unknown.

func TestNullComparison_SQLSemantics(t *testing.T) {
	// Any comparison with a NULL operand is unknown — never true, never false.
	ops := []token.Type{
		token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte,
	}
	for _, op := range ops {
		for _, operands := range []struct {
			name  string
			left  any
			right any
		}{
			{"null vs null", nil, nil},
			{"null vs value", nil, int64(5)},
			{"value vs null", int64(5), nil},
		} {
			got, err := evalBinary(op, operands.left, operands.right)
			if err != nil {
				t.Fatalf("%v with %s must not error, got %v", op, operands.name, err)
			}
			if got != nil {
				t.Errorf("%v with %s must be unknown (nil), got %v", op, operands.name, got)
			}
		}
	}

	// Non-null comparisons stay boolean.
	if got, err := evalBinary(token.TokenEq, int64(5), int64(5)); err != nil || got != true {
		t.Errorf("5 == 5 must be true, got %v err %v", got, err)
	}
	if got, err := evalBinary(token.TokenEq, int64(5), int64(6)); err != nil || got != false {
		t.Errorf("5 == 6 must be false, got %v err %v", got, err)
	}

	// Logical operators use SQL three-valued logic: false dominates AND, true
	// dominates OR, and the remaining NULL combinations stay unknown.
	for _, tc := range []struct {
		op    token.Type
		left  any
		right any
		want  any
	}{
		{token.TokenAnd, nil, true, nil},
		{token.TokenAnd, true, nil, nil},
		{token.TokenAnd, nil, false, false},
		{token.TokenAnd, false, nil, false},
		{token.TokenAnd, nil, nil, nil},
		{token.TokenOr, nil, true, true},
		{token.TokenOr, true, nil, true},
		{token.TokenOr, nil, false, nil},
		{token.TokenOr, false, nil, nil},
		{token.TokenOr, nil, nil, nil},
	} {
		got, err := evalBinary(tc.op, tc.left, tc.right)
		if err != nil {
			t.Errorf("%v(%v, %v) errored: %v", tc.op, tc.left, tc.right, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%v(%v, %v) = %v, want %v", tc.op, tc.left, tc.right, got, tc.want)
		}
	}
	if got, err := evalUnary(token.TokenNot, nil); err != nil || got != nil {
		t.Errorf("not unknown = %v (err %v), want unknown", got, err)
	}

	// Arithmetic propagates NULL (SQL three-valued semantics).
	if got, err := evalBinary(token.TokenPlus, nil, int64(1)); err != nil || got != nil {
		t.Errorf("NULL + 1 = (%v, %v), want (nil, nil)", got, err)
	}

	// Sort ordering keeps NULLs first.
	if CompareValues(nil, int64(5)) != -1 {
		t.Error("sort ordering: NULL must sort before values")
	}
	if CompareValues(nil, nil) != 0 {
		t.Error("sort ordering: NULL must equal NULL")
	}
}

func TestNullComparison_CompositeUnknown(t *testing.T) {
	compPresent := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main", 2: int64(123)},
	}
	compWithNull := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main", 2: nil},
	}
	compNull := (*composite.Record)(nil)

	tbl := table.NewVirtualTable(
		[]string{"id", "loc"},
		[][]any{
			{int64(1), compPresent},
			{int64(2), compWithNull},
			{int64(3), compNull},
		},
	)
	ctx := context.Background()

	// loc == compPresent -> only row 1 (row 2 has a NULL leaf, row 3 is NULL).
	filterOp := NewFilterOperator(
		NewTableScanOperator("users", tbl),
		&prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 1, Name: "loc"},
			Right: &prql.Param{Index: 1},
		},
		[]any{compPresent},
	)
	if err := filterOp.Init(ctx); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	tup1, err := filterOp.Next(ctx)
	if err != nil || tup1 == nil || tup1.Values[0] != int64(1) {
		t.Fatalf("expected row 1, got tup=%v err=%v", tup1, err)
	}
	if tup2, _ := filterOp.Next(ctx); tup2 != nil {
		t.Errorf("expected no more rows, got %v", tup2)
	}

	// loc is null -> matches only row 3.
	filterNull := NewFilterOperator(
		NewTableScanOperator("users", tbl),
		&prql.IsNull{Expr: &prql.ColumnRef{Index: 1, Name: "loc"}, Not: false},
		nil,
	)
	if err := filterNull.Init(ctx); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	nullTup, err := filterNull.Next(ctx)
	if err != nil || nullTup == nil || nullTup.Values[0] != int64(3) {
		t.Fatalf("expected row 3 for is null, got tup=%v err=%v", nullTup, err)
	}
}

// A NULL parameter is a column comparison, so it matches nothing.
func TestNullComparison_NullParamFilter(t *testing.T) {
	tbl := table.NewVirtualTable(
		[]string{"id", "email"},
		[][]any{
			{int64(1), "a@x"},
			{int64(2), nil},
		},
	)
	ctx := context.Background()

	firstID := func(t *testing.T, pred prql.Expr, params []any) any {
		t.Helper()
		op := NewFilterOperator(NewTableScanOperator("users", tbl), pred, params)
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

	eq := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 1, Name: "email"},
		Right: &prql.Param{Index: 1},
	}
	if got := firstID(t, eq, []any{nil}); got != nil {
		t.Errorf("email == NULL must match nothing, got %v", got)
	}

	neq := &prql.Binary{
		Op:    token.TokenNeq,
		Left:  &prql.ColumnRef{Index: 1, Name: "email"},
		Right: &prql.Param{Index: 1},
	}
	if got := firstID(t, neq, []any{nil}); got != nil {
		t.Errorf("email != NULL must match nothing, got %v", got)
	}

	isNull := &prql.IsNull{Expr: &prql.ColumnRef{Index: 1, Name: "email"}, Not: false}
	if got := firstID(t, isNull, nil); got != int64(2) {
		t.Errorf("is null must match row 2, got %v", got)
	}
}
