package exec

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: a text literal compared to a timestamp column is retyped by sema and
// parsed by the executor, so the filter matches the equal instant rather than
// silently matching nothing.
func TestFilter_TimestampLiteralCoercion(t *testing.T) {
	noon := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	midnight := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
	tbl := newSeededTable(t,
		[]string{"id", "at"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "at", TypeID: encoding.TypeTimestampTZ},
		},
		[][]any{{int64(1), noon}, {int64(2), midnight}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"events": tbl}}

	plan := mustPlan(t,
		`from events | filter at == "2026-09-15T12:00:00Z" | select { id }`,
		provider, nil, nil)
	if err := plan.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var ids []int64
	for {
		tup, err := plan.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids = %v, want [1] (the noon row)", ids)
	}
}

// Contract: a cross-family comparison is rejected at plan build time, not
// silently coerced or dropped.
func TestPlan_CrossTypeComparisonErrors(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "a"}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}

	_, err := resolveAndBuild(`from users | filter id == name`, provider, nil, nil)
	if !errors.Is(err, prql.ErrTypeMismatch) {
		t.Fatalf("err = %v, want prql.ErrTypeMismatch", err)
	}
}

// Contract: the runtime comparison rejects values in different type families,
// catching a parameter whose bound value does not match its inferred type.
func TestEval_CrossFamilyComparisonErrors(t *testing.T) {
	ctx := &EvalContext{
		Tuple:  &Tuple{Values: []any{int64(1)}},
		Params: []any{"not-an-int"},
	}
	expr := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.Param{Index: 1, Type: prql.TypeInt},
	}
	_, err := Eval(expr, ctx)
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("err = %v, want ErrTypeMismatch", err)
	}
}
