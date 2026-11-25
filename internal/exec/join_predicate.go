package exec

import (
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// joinOperand is one side of a compiled join conjunct: a column of the outer or
// inner tuple, or a constant evaluated once at construction. side is sideOuter,
// sideInner, or sideNone (a constant).
type joinOperand struct {
	side  int
	index int
	val   any
}

// joinConjunct is a simple join predicate — `a OP b` where each operand is a
// scalar column or a constant — resolved at construction so a pair is evaluated
// against the two tuples without walking the expression tree.
type joinConjunct struct {
	op    token.Type
	left  joinOperand
	right joinOperand
}

// value returns the operand's value for a pair: the outer or inner column, or the
// constant.
func (o joinOperand) value(outer, inner *Tuple) any {
	switch o.side {
	case sideOuter:
		return outer.Values[o.index]
	case sideInner:
		return inner.Values[o.index]
	default:
		return o.val
	}
}

// match reports whether the pair satisfies the conjunct. A NULL operand makes the
// comparison unknown, so the pair does not match — the same SQL semantics
// evalBinary applies.
func (c joinConjunct) match(outer, inner *Tuple) bool {
	l := c.left.value(outer, inner)
	r := c.right.value(outer, inner)
	if isNullValue(l) || isNullValue(r) {
		return false
	}
	return compareMatches(c.op, CompareValues(l, r))
}

// compareMatches reports whether a three-way comparison result satisfies op.
func compareMatches(op token.Type, cmp int) bool {
	switch op {
	case token.TokenEq:
		return cmp == 0
	case token.TokenNeq:
		return cmp != 0
	case token.TokenLt:
		return cmp < 0
	case token.TokenLte:
		return cmp <= 0
	case token.TokenGt:
		return cmp > 0
	case token.TokenGte:
		return cmp >= 0
	}
	return false
}

// compileJoinPredicate splits a join condition into the simple conjuncts the
// nested loop evaluates against the two tuples and the residual conjunction it
// evaluates on the combined row. When no conjunct is simple it returns no fast
// conjuncts and the whole condition as the residual, so the operator falls back
// to the original eval-on-combined-row path.
func compileJoinPredicate(
	on prql.Expr,
	outerWidth, innerWidth int,
	params []any,
) (fast []joinConjunct, residual prql.Expr) {
	if on == nil {
		return nil, nil
	}
	var rest []prql.Expr
	for _, c := range flattenAnd(on) {
		if jc, ok := compileJoinConjunct(c, outerWidth, innerWidth, params); ok {
			fast = append(fast, jc)
			continue
		}
		rest = append(rest, c)
	}
	if len(fast) == 0 {
		return nil, on
	}
	return fast, andAll(rest)
}

// compileJoinConjunct compiles one conjunct into a joinConjunct when it is a
// comparison of two scalar operands, each a bare column or a constant.
func compileJoinConjunct(
	e prql.Expr,
	outerWidth, innerWidth int,
	params []any,
) (joinConjunct, bool) {
	bin, ok := e.(*prql.Binary)
	if !ok {
		return joinConjunct{}, false
	}
	switch bin.Op {
	case token.TokenEq, token.TokenNeq,
		token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return joinConjunct{}, false
	}
	left, ok := compileJoinOperand(bin.Left, outerWidth, innerWidth, params)
	if !ok {
		return joinConjunct{}, false
	}
	right, ok := compileJoinOperand(bin.Right, outerWidth, innerWidth, params)
	if !ok {
		return joinConjunct{}, false
	}
	return joinConjunct{op: bin.Op, left: left, right: right}, true
}

// compileJoinOperand resolves one side of a conjunct: a bare scalar column of the
// outer or inner tuple, or a constant expression evaluated once. A composite or
// container operand is left to the residual, whose evalBinary handles it.
func compileJoinOperand(
	e prql.Expr,
	outerWidth, innerWidth int,
	params []any,
) (joinOperand, bool) {
	if ref, ok := columnRefKey(e); ok {
		if !scalarJoinType(ref.Type) {
			return joinOperand{}, false
		}
		switch {
		case isOuterColumn(ref.Index, outerWidth):
			return joinOperand{side: sideOuter, index: ref.Index}, true
		case isInnerColumn(ref.Index, outerWidth, innerWidth):
			return joinOperand{side: sideInner, index: ref.Index - outerWidth}, true
		default:
			return joinOperand{}, false
		}
	}
	// A constant: no column references, evaluable without a tuple.
	hasRef := false
	collectRefs(e, func(int) { hasRef = true })
	if hasRef {
		return joinOperand{}, false
	}
	val, err := Eval(e, &EvalContext{Params: params})
	if err != nil {
		return joinOperand{}, false
	}
	if isContainer(val) {
		return joinOperand{}, false
	}
	return joinOperand{side: sideNone, val: val}, true
}

// scalarJoinType reports whether a column of type t is a known scalar that
// CompareValues can compare. A composite, array, tuple, or range value needs
// evalBinary's container/composite handling, and an unknown or null type cannot
// be proven scalar, so all are left to the residual.
func scalarJoinType(t prql.Type) bool {
	switch t {
	case prql.TypeComposite, prql.TypeArray, prql.TypeTuple, prql.TypeRange,
		prql.TypeUnknown, prql.TypeNull:
		return false
	}
	return true
}
