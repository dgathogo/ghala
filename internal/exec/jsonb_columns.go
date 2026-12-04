package exec

import (
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/table"
)

// JSONBColumns reports which output columns of a plan carry binary JSONB
// payloads (json columns), keyed by output position. The engine's row
// materialization uses this to render json values as JSON text while other
// columns keep their native types. It returns nil when the plan emits no JSONB
// columns, avoiding map allocations on the common non-JSONB query path.
func JSONBColumns(plan Operator) map[int]bool {
	if !hasJSONBColumns(plan) {
		return nil
	}
	out := make(map[int]bool)
	collectJSONBColumns(plan, out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func metasHaveJSONB(metas []table.ColumnMeta) bool {
	for _, meta := range metas {
		if meta.TypeID == encoding.TypeJSONB {
			return true
		}
	}
	return false
}

func hasJSONBColumns(op Operator) bool {
	switch o := op.(type) {
	case nil:
		return false
	case *TableScanOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *IndexScanOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *IndexOrderScanOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *IndexDistinctOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *TextScanOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *TextSearchOperator:
		return o.table != nil && metasHaveJSONB(o.table.ColumnMeta())
	case *ProjectOperator:
		return hasJSONBColumns(o.Child)
	case *FilterOperator:
		return hasJSONBColumns(o.Child)
	case *SortOperator:
		return hasJSONBColumns(o.Child)
	case *LimitOperator:
		return hasJSONBColumns(o.Child)
	case *MaterializeOperator:
		return hasJSONBColumns(o.child)
	case *WindowOperator:
		return hasJSONBColumns(o.Child)
	case *GroupTakeOperator:
		return hasJSONBColumns(o.Child)
	case *AppendOperator:
		return hasJSONBColumns(o.Left)
	case *SetOpOperator:
		return hasJSONBColumns(o.Left)
	case *HashJoinOperator:
		return hasJSONBColumns(o.Outer) || hasJSONBColumns(o.Inner)
	case *HashAntiJoinOperator:
		return hasJSONBColumns(o.Outer) || hasJSONBColumns(o.Inner)
	case *NestedLoopJoinOperator:
		return hasJSONBColumns(o.Outer) || hasJSONBColumns(o.Inner)
	case *IndexJoinOperator:
		return hasJSONBColumns(o.Outer) || hasJSONBColumns(o.Inner)
	default:
		if w, ok := op.(jsonbWrapper); ok {
			if inner := w.UnwrapOperator(); inner != nil {
				return hasJSONBColumns(inner)
			}
		}
		return false
	}
}

// jsonbWrapper exposes an operator wrapped by an embedding struct (the
// engine's gated/tx-bound plans promote the embedded Operator's methods, but
// a type switch cannot see through the wrapper).
type jsonbWrapper interface {
	UnwrapOperator() Operator
}

// collectJSONBColumns walks the plan tree. A table or index scan contributes
// the jsonb positions of its table; a projection re-maps its child's
// positions to the projection's output positions for pass-through column
// references; every other operator delegates to its child, whose output
// schema is the same positional schema.
func collectJSONBColumns(op Operator, out map[int]bool) {
	switch o := op.(type) {
	case *TableScanOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *IndexScanOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *IndexOrderScanOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *IndexDistinctOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *TextScanOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *TextSearchOperator:
		if o.table == nil {
			return
		}
		markJSONB(o.table.ColumnMeta(), out)
	case *ProjectOperator:
		if o.Child == nil {
			return
		}
		childSet := make(map[int]bool)
		collectJSONBColumns(o.Child, childSet)
		if len(childSet) == 0 {
			return
		}
		nameToPos := jsonbNamePositions(o.Child.Schema())
		for i, expr := range o.Projections {
			if ref, ok := expr.(*prql.ColumnRef); ok {
				if ref.Index >= 0 && childSet[ref.Index] {
					out[i] = true
					continue
				}
				if pos, found := nameToPos[ref.Name]; found && childSet[pos] {
					out[i] = true
				}
			}
		}
	case *FilterOperator:
		collectJSONBColumns(o.Child, out)
	case *SortOperator:
		collectJSONBColumns(o.Child, out)
	case *LimitOperator:
		collectJSONBColumns(o.Child, out)
	case *MaterializeOperator:
		collectJSONBColumns(o.child, out)
	case *WindowOperator:
		collectJSONBColumns(o.Child, out)
	case *GroupTakeOperator:
		collectJSONBColumns(o.Child, out)
	case *AppendOperator:
		collectJSONBColumns(o.Left, out)
	case *SetOpOperator:
		collectJSONBColumns(o.Left, out)
	case *HashJoinOperator:
		collectJoinJSONBColumns(o.Outer, o.Inner, out)
	case *HashAntiJoinOperator:
		collectJoinJSONBColumns(o.Outer, o.Inner, out)
	case *NestedLoopJoinOperator:
		collectJoinJSONBColumns(o.Outer, o.Inner, out)
	case *IndexJoinOperator:
		collectJoinJSONBColumns(o.Outer, o.Inner, out)
	default:
		if w, ok := op.(jsonbWrapper); ok {
			if inner := w.UnwrapOperator(); inner != nil {
				collectJSONBColumns(inner, out)
			}
		}
	}
}

func collectJoinJSONBColumns(outer, inner Operator, out map[int]bool) {
	if outer != nil {
		collectJSONBColumns(outer, out)
	}
	if inner != nil {
		innerSet := make(map[int]bool)
		collectJSONBColumns(inner, innerSet)
		offset := 0
		if outer != nil {
			offset = len(outer.Schema())
		}
		for pos := range innerSet {
			out[offset+pos] = true
		}
	}
}

// markJSONB marks the positions of jsonb columns in a table's metadata.
func markJSONB(metas []table.ColumnMeta, out map[int]bool) {
	for i, meta := range metas {
		if meta.TypeID == encoding.TypeJSONB {
			out[i] = true
		}
	}
}

// jsonbNamePositions maps output column names to positions.
func jsonbNamePositions(schema []string) map[string]int {
	m := make(map[string]int, len(schema))
	for i, name := range schema {
		m[name] = i
	}
	return m
}

// EnableStreamingJSONBBorrow enables zero-copy overflow JSONB slices on an
// IndexOrderScanOperator when plan streams rows sequentially through
// pass-through operators into a row consumer that renders or copies every JSONB
// slice before advancing.
func EnableStreamingJSONBBorrow(op Operator) bool {
	for op != nil {
		switch o := op.(type) {
		case *IndexOrderScanOperator:
			if o.RawFilter != nil {
				return false
			}
			o.BorrowOverflowJSONB = true
			return true
		case *LimitOperator:
			op = o.Child
		case *FilterOperator:
			if !exprSafeForBorrowedJSONB(o.Predicate) {
				return false
			}
			op = o.Child
		case *ProjectOperator:
			for _, expr := range o.Projections {
				if !exprSafeForBorrowedJSONBProjection(expr) {
					return false
				}
			}
			op = o.Child
		default:
			if w, ok := op.(jsonbWrapper); ok {
				op = w.UnwrapOperator()
				continue
			}
			return false
		}
	}
	return false
}

func exprSafeForBorrowedJSONBProjection(e prql.Expr) bool {
	if ref, ok := e.(*prql.ColumnRef); ok {
		return len(ref.Path) == 0
	}
	return exprSafeForBorrowedJSONB(e)
}

func exprSafeForBorrowedJSONB(e prql.Expr) bool {
	switch ex := e.(type) {
	case nil, *prql.Literal, *prql.Param, *prql.EnumRef:
		return true
	case *prql.ColumnRef:
		return len(ex.Path) == 0
	case *prql.Unary:
		return exprSafeForBorrowedJSONB(ex.Expr)
	case *prql.Binary:
		return exprSafeForBorrowedJSONB(ex.Left) && exprSafeForBorrowedJSONB(ex.Right)
	case *prql.IsNull:
		return exprSafeForBorrowedJSONB(ex.Expr)
	case *prql.Array:
		for _, item := range ex.Items {
			if !exprSafeForBorrowedJSONB(item) {
				return false
			}
		}
		return true
	case *prql.Call:
		if ex.Func != "std.json.get" {
			return false
		}
		for _, a := range ex.Args {
			if !exprSafeForBorrowedJSONB(a.Value) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
