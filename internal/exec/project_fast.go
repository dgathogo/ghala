package exec

import (
	"math"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

type projExprKind uint8

const (
	projEval projExprKind = iota
	projColRef
	projConst
	projCase
)

type caseValKind uint8

const (
	caseInt64 caseValKind = iota
	caseFloat64
	caseString
)

type compiledCaseBranch struct {
	colIdx int
	op     token.Type
	kind   caseValKind
	rhsInt int64
	rhsFlt float64
	rhsStr string
	result any
}

type compiledCaseExpr struct {
	branches   []compiledCaseBranch
	hasDefault bool
	defaultVal any
}

type projColPlan struct {
	kind     projExprKind
	colIdx   int
	constVal any
	casePlan *compiledCaseExpr
	expr     prql.Expr
}

func compileProjectionsInto(dst []projColPlan, exprs []prql.Expr, params []any) []projColPlan {
	dst = dst[:0]
	evalCtx := EvalContext{Params: params}
	for _, expr := range exprs {
		switch e := expr.(type) {
		case *prql.ColumnRef:
			if len(e.Path) == 0 && e.Index >= 0 {
				dst = append(dst, projColPlan{kind: projColRef, colIdx: e.Index, expr: expr})
				continue
			}
		case *prql.Literal, *prql.EnumRef:
			if v, err := Eval(expr, &evalCtx); err == nil {
				dst = append(dst, projColPlan{kind: projConst, constVal: v, expr: expr})
				continue
			}
		case *prql.Param:
			if v, err := Eval(expr, &evalCtx); err == nil {
				dst = append(dst, projColPlan{kind: projConst, constVal: v, expr: expr})
				continue
			}
		case *prql.Case:
			if cp := compileCaseExpr(e, &evalCtx); cp != nil {
				dst = append(dst, projColPlan{kind: projCase, casePlan: cp, expr: expr})
				continue
			}
		}
		dst = append(dst, projColPlan{kind: projEval, expr: expr})
	}
	return dst
}

func compileCaseExpr(c *prql.Case, evalCtx *EvalContext) *compiledCaseExpr {
	if c == nil || len(c.Branches) == 0 {
		return nil
	}
	out := &compiledCaseExpr{branches: make([]compiledCaseBranch, 0, len(c.Branches))}
	for _, b := range c.Branches {
		if !isCaseConstExpr(b.Value) {
			return nil
		}
		res, err := Eval(b.Value, evalCtx)
		if err != nil {
			return nil
		}
		if lit, ok := b.Condition.(*prql.Literal); ok {
			if bv, isBool := lit.Value.(bool); isBool {
				if bv {
					out.hasDefault = true
					out.defaultVal = res
					return out
				}
				continue
			}
			return nil
		}
		bin, ok := b.Condition.(*prql.Binary)
		if !ok {
			return nil
		}
		br, ok := compileCaseBranch(bin, res, evalCtx)
		if !ok {
			return nil
		}
		out.branches = append(out.branches, br)
	}
	return out
}

func compileCaseBranch(bin *prql.Binary, res any, evalCtx *EvalContext) (compiledCaseBranch, bool) {
	op := bin.Op
	var ref *prql.ColumnRef
	var rhsExpr prql.Expr

	if lr, ok := bin.Left.(*prql.ColumnRef); ok && isCaseConstExpr(bin.Right) {
		ref = lr
		rhsExpr = bin.Right
	} else if rr, ok := bin.Right.(*prql.ColumnRef); ok && isCaseConstExpr(bin.Left) {
		flipped, fok := flipCmpOp(op)
		if !fok {
			return compiledCaseBranch{}, false
		}
		op = flipped
		ref = rr
		rhsExpr = bin.Left
	} else {
		return compiledCaseBranch{}, false
	}

	if len(ref.Path) != 0 || ref.Index < 0 {
		return compiledCaseBranch{}, false
	}
	rhsVal, err := Eval(rhsExpr, evalCtx)
	if err != nil {
		return compiledCaseBranch{}, false
	}
	br := compiledCaseBranch{colIdx: ref.Index, op: op, result: res}
	switch v := rhsVal.(type) {
	case int64:
		br.kind = caseInt64
		br.rhsInt = v
	case float64:
		if math.IsNaN(v) {
			return compiledCaseBranch{}, false
		}
		br.kind = caseFloat64
		br.rhsFlt = v
	case string:
		br.kind = caseString
		br.rhsStr = v
	default:
		return compiledCaseBranch{}, false
	}
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return br, true
	default:
		return compiledCaseBranch{}, false
	}
}

func isCaseConstExpr(e prql.Expr) bool {
	switch ex := e.(type) {
	case *prql.Literal, *prql.Param, *prql.EnumRef:
		return true
	case *prql.Unary:
		return ex.Op == token.TokenMinus && isCaseConstExpr(ex.Expr)
	default:
		return false
	}
}

func flipCmpOp(op token.Type) (token.Type, bool) {
	switch op {
	case token.TokenEq, token.TokenNeq:
		return op, true
	case token.TokenLt:
		return token.TokenGt, true
	case token.TokenLte:
		return token.TokenGte, true
	case token.TokenGt:
		return token.TokenLt, true
	case token.TokenGte:
		return token.TokenLte, true
	default:
		return 0, false
	}
}

func (c *compiledCaseExpr) eval(row []any) (any, bool) {
	for i := range c.branches {
		b := &c.branches[i]
		if b.colIdx >= len(row) {
			return nil, false
		}
		cell := row[b.colIdx]
		if cell == nil {
			continue
		}
		switch b.kind {
		case caseInt64:
			lv, ok := cell.(int64)
			if !ok {
				return nil, false
			}
			if evalOrderedCmp(b.op, lv, b.rhsInt) {
				return b.result, true
			}
		case caseFloat64:
			lv, ok := cell.(float64)
			if !ok || math.IsNaN(lv) {
				return nil, false
			}
			if evalOrderedCmp(b.op, lv, b.rhsFlt) {
				return b.result, true
			}
		case caseString:
			lv, ok := cell.(string)
			if !ok {
				return nil, false
			}
			if evalOrderedCmp(b.op, lv, b.rhsStr) {
				return b.result, true
			}
		}
	}
	if c.hasDefault {
		return c.defaultVal, true
	}
	return nil, true
}

func evalOrderedCmp[T int64 | float64 | string](op token.Type, l, r T) bool {
	switch op {
	case token.TokenEq:
		return l == r
	case token.TokenNeq:
		return l != r
	case token.TokenLt:
		return l < r
	case token.TokenLte:
		return l <= r
	case token.TokenGt:
		return l > r
	case token.TokenGte:
		return l >= r
	default:
		return false
	}
}

func (op *ProjectOperator) evalRowProjected(
	rowID page.RowID,
	src []any,
	dst []any,
	fallbackTuple *Tuple,
) error {
	for i := range op.projPlans {
		p := &op.projPlans[i]
		switch p.kind {
		case projColRef:
			if p.colIdx < len(src) {
				dst[i] = src[p.colIdx]
				continue
			}
		case projConst:
			dst[i] = p.constVal
			continue
		case projCase:
			if val, ok := p.casePlan.eval(src); ok {
				dst[i] = val
				continue
			}
		}
		if fallbackTuple.Values == nil {
			fallbackTuple.RowID = rowID
			fallbackTuple.Values = src
		}
		op.evalCtx.Tuple = fallbackTuple
		val, err := Eval(p.expr, &op.evalCtx)
		if err != nil {
			return err
		}
		dst[i] = val
	}
	return nil
}
