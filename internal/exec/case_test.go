package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Contract: a `case` expression returns the value of the first branch whose
// condition is true, and NULL when no branch matches.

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
