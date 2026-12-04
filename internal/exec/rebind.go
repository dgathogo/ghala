package exec

import (
	"ghala.dev/internal/prql"
)

// IsRebindable reports whether op can have new parameter values rebound in
// place by RebindParams without rebuilding the operator tree.
func IsRebindable(op Operator) bool {
	switch o := op.(type) {
	case *TableScanOperator, *RowCountOperator, *IndexDistinctOperator:
		return true
	case *IndexGroupCountOperator:
		return o.AntiJoin == nil
	case *ProjectOperator:
		return IsRebindable(o.Child)
	case *FilterOperator:
		return IsRebindable(o.Child)
	case *SortOperator:
		return IsRebindable(o.Child)
	case *LimitOperator:
		return !o.ParamBounds && IsRebindable(o.Child)
	case *IndexOrderScanOperator:
		return !o.HasParamLimit
	case *IndexScanOperator:
		if o.HasParamLimit || o.TextPrefix != nil {
			return false
		}
		for _, pe := range o.PrefixExprs {
			if pe == nil {
				return false
			}
		}
		if o.Op != 0 && o.TargetExpr == nil {
			return false
		}
		return o.UpperOp == 0 || o.UpperExpr != nil
	default:
		return false
	}
}

// RebindParams updates a cached physical plan's parameter bindings in place so
// repeated parameterized queries skip rebuilding the operator tree. It returns
// false when any operator in the plan cannot be safely rebound (for example,
// joins, aggregates, text index scans, or NULL index bounds that fall back to a
// table scan), leaving the caller to build a fresh plan for the new binding.
func RebindParams(op Operator, params []any) bool {
	switch o := op.(type) {
	case *TableScanOperator, *RowCountOperator, *IndexDistinctOperator:
		return true
	case *IndexGroupCountOperator:
		return o.AntiJoin == nil
	case *ProjectOperator:
		if !RebindParams(o.Child, params) {
			return false
		}
		o.Params = params
		return true
	case *FilterOperator:
		if !RebindParams(o.Child, params) {
			return false
		}
		o.Params = params
		return true
	case *SortOperator:
		if !RebindParams(o.Child, params) {
			return false
		}
		o.Params = params
		return true
	case *LimitOperator:
		if o.ParamBounds {
			return false
		}
		return RebindParams(o.Child, params)
	case *IndexOrderScanOperator:
		if o.HasParamLimit {
			return false
		}
		o.Params = params
		if o.FilterPred != nil && o.table != nil {
			o.RawFilter = matchRawScanFilter(o.FilterPred, o.table, params)
		}
		return true
	case *IndexScanOperator:
		if o.HasParamLimit || o.TextPrefix != nil {
			return false
		}
		for i, pe := range o.PrefixExprs {
			if pe == nil || i >= len(o.PrefixVals) {
				return false
			}
			pv, pok := rebindBoundExpr(pe, o.PrefixVals[i], params)
			if !pok {
				return false
			}
			o.PrefixVals[i] = pv
		}
		if o.Op != 0 {
			if o.TargetExpr == nil {
				return false
			}
			v, ok := rebindBoundExpr(o.TargetExpr, o.TargetVal, params)
			if !ok {
				return false
			}
			if o.UpperOp != 0 {
				if o.UpperExpr == nil {
					return false
				}
				upperV, uok := rebindBoundExpr(o.UpperExpr, o.UpperVal, params)
				if !uok {
					return false
				}
				o.UpperVal = upperV
			}
			o.TargetVal = v
		}
		o.Params = params
		return true
	default:
		return false
	}
}

func rebindBoundExpr(expr prql.Expr, cur any, params []any) (any, bool) {
	var v any
	var err error
	if p, ok := expr.(*prql.Param); ok {
		if p.Index <= 0 || p.Index > len(params) {
			return nil, false
		}
		v, err = coerceTemporalValue(p.Type, params[p.Index-1])
	} else {
		switch expr.(type) {
		case *prql.Literal, *prql.EnumRef:
			return cur, cur != nil
		default:
			evalCtx := EvalContext{Params: params}
			v, err = Eval(expr, &evalCtx)
		}
	}
	if err != nil || v == nil {
		return nil, false
	}
	return v, true
}
