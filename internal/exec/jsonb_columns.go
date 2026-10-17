package exec

import (
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// JSONBColumns reports which output columns of a plan carry binary JSONB
// payloads (json columns), keyed by output position. The engine's row
// materialization uses this to render json values as JSON text while other
// columns keep their native types.
func JSONBColumns(plan Operator) map[int]bool {
	out := make(map[int]bool)
	if plan == nil {
		return out
	}
	collectJSONBColumns(plan, out)
	return out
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
	case *ProjectOperator:
		if o.Child == nil {
			return
		}
		childSet := make(map[int]bool)
		collectJSONBColumns(o.Child, childSet)
		nameToPos := jsonbNamePositions(o.Child.Schema())
		for i, expr := range o.Projections {
			if ref, ok := expr.(*prql.ColumnRef); ok {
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
	default:
		if w, ok := op.(jsonbWrapper); ok {
			if inner := w.UnwrapOperator(); inner != nil {
				collectJSONBColumns(inner, out)
			}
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
