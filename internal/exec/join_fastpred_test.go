package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the nested loop's pair-resolved predicate (T3.1): the join
// condition's simple conjuncts are resolved once at construction into (side,
// index) accessors and constants, evaluated against the two tuples before the
// combined row is materialized, and the residual is evaluated on the combined
// row. The fast path must return exactly what eval-on-combined-row returns.

func fastOn(op token.Type, l, r prql.Expr) prql.Expr {
	return &prql.Binary{Op: op, Left: l, Right: r}
}

func fastRef(i int, name string, typ prql.Type) *prql.ColumnRef {
	return &prql.ColumnRef{Index: i, Name: name, Type: typ}
}

func fastLit(v any, typ prql.Type) *prql.Literal {
	return &prql.Literal{Value: v, Type: typ}
}

// buildNestedLoop builds a nested loop over fresh scans of the two tables. When
// fast is false it forces the eval-on-combined-row path, so a test can compare
// the fast predicate against the semantic reference.
func buildNestedLoop(
	t *testing.T,
	outerTbl, innerTbl *table.Table,
	on prql.Expr,
	side string,
	fast bool,
) *NestedLoopJoinOperator {
	t.Helper()
	op, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", outerTbl),
		NewTableScanOperator("orders", innerTbl),
		"orders", on, side, nil,
	)
	if err != nil {
		t.Fatalf("nested loop: %v", err)
	}
	if !fast {
		op.fast = nil
		op.residual = op.On
	}
	return op
}

// fastPredicateCases enumerates the predicate shapes over the compositeJoinTables
// frame [id, region, name, orders.user_id, orders.region, orders.item].
func fastPredicateCases() []struct {
	name string
	on   prql.Expr
} {
	equi := fastOn(token.TokenEq, fastRef(0, "id", prql.TypeInt), fastRef(3, "orders.user_id", prql.TypeInt))
	return []struct {
		name string
		on   prql.Expr
	}{
		{"equi", equi},
		{"range", fastOn(token.TokenLt, fastRef(0, "id", prql.TypeInt), fastRef(3, "orders.user_id", prql.TypeInt))},
		{"same_side", fastOn(token.TokenEq, fastRef(1, "region", prql.TypeText), fastRef(2, "name", prql.TypeText))},
		{"const", fastOn(token.TokenEq, fastRef(0, "id", prql.TypeInt), fastLit(int64(1), prql.TypeInt))},
		{"compound", fastOn(
			token.TokenAnd,
			equi,
			fastOn(token.TokenEq, fastRef(1, "region", prql.TypeText), fastRef(4, "orders.region", prql.TypeText)),
		)},
		{"mixed", fastOn(
			token.TokenAnd,
			equi,
			fastOn(
				token.TokenGt,
				fastOn(token.TokenPlus, fastRef(0, "id", prql.TypeInt), fastLit(int64(1), prql.TypeInt)),
				fastLit(int64(2), prql.TypeInt),
			),
		)},
		{"cross", fastLit(true, prql.TypeBool)},
	}
}

// Contract: a simple conjunct compiles to a fast predicate, a compound condition
// compiles every conjunct, a mixed condition keeps the non-simple conjunct as the
// residual, and a cross join compiles nothing.
func TestNestedLoopJoin_FastPredicateCompiled(t *testing.T) {
	users, orders := compositeJoinTables(t, false)
	cases := []struct {
		name     string
		on       prql.Expr
		wantFast int
		wantRes  bool
	}{
		{"equi", fastPredicateCases()[0].on, 1, false},
		{"range", fastPredicateCases()[1].on, 1, false},
		{"same_side", fastPredicateCases()[2].on, 1, false},
		{"const", fastPredicateCases()[3].on, 1, false},
		{"compound", fastPredicateCases()[4].on, 2, false},
		{"mixed", fastPredicateCases()[5].on, 1, true},
		{"cross", fastPredicateCases()[6].on, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := buildNestedLoop(t, users, orders, tc.on, "inner", true)
			if len(op.fast) != tc.wantFast {
				t.Errorf("fast conjuncts = %d, want %d", len(op.fast), tc.wantFast)
			}
			if (op.residual != nil) != tc.wantRes {
				t.Errorf("residual = %v, want present=%v", op.residual, tc.wantRes)
			}
		})
	}
}

// Contract: for every predicate shape and side, the fast predicate returns the
// same rows as eval-on-combined-row.
func TestNestedLoopJoin_FastPredicateMatchesEval(t *testing.T) {
	for _, tc := range fastPredicateCases() {
		for _, side := range []string{"inner", "left", "right", "full"} {
			t.Run(tc.name+"/"+side, func(t *testing.T) {
				users, orders := compositeJoinTables(t, false)
				fast := buildNestedLoop(t, users, orders, tc.on, side, true)
				got := collectJoin(t, fast)

				users2, orders2 := compositeJoinTables(t, false)
				slow := buildNestedLoop(t, users2, orders2, tc.on, side, false)
				want := collectJoin(t, slow)

				if !sameMultiset(got, want) {
					t.Fatalf("fast = %v, eval = %v", got, want)
				}
			})
		}
	}
}

// Contract: a selective join materializes only its output rows — the fast
// conjuncts reject a pair before the combined row is built, so combines equal the
// output count and are far below the pairs evaluated.
func TestNestedLoopJoin_FastPredicateSkipsCombine(t *testing.T) {
	users, orders := compositeJoinTables(t, false)
	op := buildNestedLoop(t, users, orders, fastPredicateCases()[0].on, "inner", true)
	rows := collectJoin(t, op)

	c := op.Counters()
	if c.CombinesEvaluated != int64(len(rows)) {
		t.Errorf("combines = %d, want %d (one per output row)", c.CombinesEvaluated, len(rows))
	}
	if c.CombinesEvaluated >= c.PairsEvaluated {
		t.Errorf("combines = %d, pairs = %d; the fast path must skip the combine for rejected pairs",
			c.CombinesEvaluated, c.PairsEvaluated)
	}
}

// Contract: a NULL operand makes a comparison unknown, so the pair does not
// match — the fast path agrees with eval-on-combined-row.
func TestNestedLoopJoin_FastPredicateNullSemantics(t *testing.T) {
	meta := []table.ColumnMeta{{Name: "k", TypeID: encoding.TypeInt}}
	outer := newSeededTable(t, []string{"k"}, meta, [][]any{{int64(1)}, {nil}, {int64(2)}})
	inner := newSeededTable(t, []string{"k"}, meta, [][]any{{int64(1)}, {nil}, {int64(2)}})
	on := fastOn(token.TokenEq, fastRef(0, "k", prql.TypeInt), fastRef(1, "inner.k", prql.TypeInt))

	fast := buildNestedLoop(t, outer, inner, on, "inner", true)
	got := collectJoin(t, fast)
	slow := buildNestedLoop(t, outer, inner, on, "inner", false)
	want := collectJoin(t, slow)

	if !sameMultiset(got, want) {
		t.Fatalf("fast = %v, eval = %v", got, want)
	}
	// The NULL == NULL and NULL == value pairs must not match, so only the two
	// non-NULL equal pairs remain.
	if len(got) != 2 {
		t.Fatalf("matched %d rows, want 2 (k=1 and k=2): %v", len(got), got)
	}
}

// Contract: a composite column and a container constant are not simple operands,
// so they are left to the residual rather than compared with CompareValues.
func TestCompileJoinOperand_RejectsNonScalar(t *testing.T) {
	composite := fastRef(0, "c", prql.TypeComposite)
	if _, ok := compileJoinOperand(composite, 1, 1, nil); ok {
		t.Error("a composite column must not compile to a fast operand")
	}
	unknown := fastRef(0, "c", prql.TypeUnknown)
	if _, ok := compileJoinOperand(unknown, 1, 1, nil); ok {
		t.Error("a column of unknown type must not compile to a fast operand")
	}
	arr := &prql.Array{Items: []prql.Expr{fastLit(int64(1), prql.TypeInt)}}
	if _, ok := compileJoinOperand(arr, 1, 1, nil); ok {
		t.Error("a container constant must not compile to a fast operand")
	}
	// A scalar column and a scalar constant do compile.
	if _, ok := compileJoinOperand(fastRef(0, "k", prql.TypeInt), 1, 1, nil); !ok {
		t.Error("a scalar outer column must compile")
	}
	if _, ok := compileJoinOperand(fastLit(int64(1), prql.TypeInt), 1, 1, nil); !ok {
		t.Error("a scalar constant must compile")
	}
}

// findNestedLoop returns the first nested-loop join in a plan, walking the
// single-child operators the planner wraps it in.
func findNestedLoop(op Operator) *NestedLoopJoinOperator {
	switch o := op.(type) {
	case *NestedLoopJoinOperator:
		return o
	case *ProjectOperator:
		return findNestedLoop(o.Child)
	case *FilterOperator:
		return findNestedLoop(o.Child)
	}
	return nil
}

// Contract: the planner's join condition carries column types, so the nested loop
// it builds compiles the fast predicate rather than falling back to eval.
func TestNestedLoopJoin_PlannerCompilesFastPredicate(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | join orders (id < orders.user_id)`, cat, nil, nil)
	join := findNestedLoop(plan)
	if join == nil {
		t.Fatalf("plan has no nested loop: %T", plan)
	}
	if len(join.fast) == 0 {
		t.Fatal("the planner's join condition did not compile to a fast predicate")
	}
}
