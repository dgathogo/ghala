package exec

import (
	"github.com/dgathogo/zenithdb/internal/prql"
)

// IsRebindable reports whether op can have new parameter values rebound in
// place by RebindParams without rebuilding the operator tree.
func IsRebindable(op Operator) bool {
	switch o := op.(type) {
	case *TableScanOperator, *RowCountOperator, *IndexGroupCountOperator:
		return true
	case *ProjectOperator:
		return IsRebindable(o.Child)
	case *FilterOperator:
		return IsRebindable(o.Child)
	case *SortOperator:
		return IsRebindable(o.Child)
	case *LimitOperator:
		return !o.ParamBounds && IsRebindable(o.Child)
	case *IndexScanOperator:
		return o.TextPrefix == nil && o.TargetExpr != nil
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
	case *TableScanOperator, *RowCountOperator, *IndexGroupCountOperator:
		return true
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
	case *IndexScanOperator:
		if o.TextPrefix != nil || o.TargetExpr == nil {
			return false
		}
		var v any
		var err error
		if p, ok := o.TargetExpr.(*prql.Param); ok {
			if p.Index <= 0 || p.Index > len(params) {
				return false
			}
			v, err = coerceTemporalValue(p.Type, params[p.Index-1])
		} else {
			switch o.TargetExpr.(type) {
			case *prql.Literal, *prql.EnumRef:
				// A constant bound does not vary with params.
				o.Params = params
				return true
			default:
				evalCtx := EvalContext{Params: params}
				v, err = Eval(o.TargetExpr, &evalCtx)
			}
		}
		if err != nil || v == nil {
			return false
		}
		o.TargetVal = v
		o.Params = params
		return true
	default:
		return false
	}
}
