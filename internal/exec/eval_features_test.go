package exec

import (
	"context"
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

func caseFixture() *prql.Case {
	col := func() prql.Expr { return &prql.ColumnRef{Index: 0, Name: "x"} }
	lit := func(v any) prql.Expr { return &prql.Literal{Value: v, Type: prql.TypeInt} }
	return &prql.Case{
		Branches: []prql.CaseBranch{
			{
				Condition: &prql.Binary{Op: token.TokenGt, Left: col(), Right: lit(int64(10))},
				Value:     &prql.Literal{Value: "big", Type: prql.TypeText},
			},
			{
				Condition: &prql.Binary{Op: token.TokenGt, Left: col(), Right: lit(int64(5))},
				Value:     &prql.Literal{Value: "medium", Type: prql.TypeText},
			},
			{
				Condition: &prql.Literal{Value: true, Type: prql.TypeBool},
				Value:     &prql.Literal{Value: "small", Type: prql.TypeText},
			},
		},
	}
}

func TestEvalCase(t *testing.T) {
	c := caseFixture()
	cases := []struct {
		x    int64
		want string
	}{
		{20, "big"},
		{7, "medium"},
		{1, "small"},
	}
	for _, tc := range cases {
		got, err := Eval(c, &EvalContext{Tuple: &Tuple{Values: []any{tc.x}}})
		if err != nil {
			t.Fatalf("x=%d: %v", tc.x, err)
		}
		if got != tc.want {
			t.Fatalf("x=%d: got %v, want %v", tc.x, got, tc.want)
		}
	}
}

func TestEvalCaseNoMatchIsNull(t *testing.T) {
	c := &prql.Case{
		Branches: []prql.CaseBranch{{
			Condition: &prql.Literal{Value: false, Type: prql.TypeBool},
			Value:     &prql.Literal{Value: "x", Type: prql.TypeText},
		}},
	}
	got, err := Eval(c, &EvalContext{})
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got != nil {
		t.Fatalf("got %v, want NULL", got)
	}
}

func TestCheckContextCanceledReportsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := CheckContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckContext(canceled) = %v, want context.Canceled", err)
	}
}

func TestCheckContextLiveIsNoError(t *testing.T) {
	if err := CheckContext(context.Background()); err != nil {
		t.Fatalf("CheckContext(background) = %v, want nil", err)
	}
}

func TestCompareComposites_Equality(t *testing.T) {
	compA := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compB := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compDiff := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Other St", 2: int64(94105)},
	}
	compWithNull := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: nil},
	}

	// Equal values -> equal
	res, unknown := CompareComposites(compA, compB)
	if unknown || res != 0 {
		t.Errorf("compA == compB: got res=%d, unknown=%v; want res=0, unknown=false", res, unknown)
	}

	// Different values -> not equal
	res, unknown = CompareComposites(compA, compDiff)
	if unknown || res == 0 {
		t.Errorf("compA == compDiff: got res=%d, unknown=%v; want non-zero", res, unknown)
	}

	// A NULL leaf -> unknown (SQL semantics)
	if _, unknown = CompareComposites(compA, compWithNull); !unknown {
		t.Error("compA vs compWithNull: expected unknown=true")
	}

	// A NULL parent -> unknown
	if _, unknown = CompareComposites(nil, compA); !unknown {
		t.Error("nil vs compA: expected unknown=true")
	}
	if _, unknown = CompareComposites(nil, nil); !unknown {
		t.Error("nil vs nil: expected unknown=true")
	}
}
