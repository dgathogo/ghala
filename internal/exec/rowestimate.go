package exec

import "math"

// estimateRows returns an upper bound on the number of rows op will emit, and
// whether such a bound is known. It is a plan-time, shape-based estimate: the
// engine keeps no statistics, so a leaf scan's bound is its exact live-row count
// and a `take`'s is its `offset+limit`, while a filter or sort passes its child's
// count through (selectivity is unknown). Above a leaf the number is therefore an
// upper bound, never an under-estimate — the safe direction for a cost decision.
//
// A false ok means no bound could be produced (an operator this does not model);
// a caller that needs a cost decision must treat it as "could be any size".
func estimateRows(op Operator) (int, bool) {
	switch o := op.(type) {
	case *TableScanOperator:
		if o.table == nil {
			return 0, true
		}
		return o.table.RowCount(), true
	case *ValuesOperator:
		return len(o.rows), true
	case *RowCountOperator:
		return 1, true
	case *IndexScanOperator:
		if o.table == nil {
			return 0, false
		}
		return o.table.RowCount(), true
	case *TextScanOperator:
		if o.table == nil {
			return 0, false
		}
		return o.table.RowCount(), true
	case *LimitOperator:
		rows, ok := estimateRows(o.Child)
		if !ok {
			return 0, false
		}
		if o.Limit >= 0 {
			rows = min(rows, int(o.Offset+o.Limit))
		}
		return rows, true
	case *FilterOperator:
		return estimateRows(o.Child)
	case *ProjectOperator:
		return estimateRows(o.Child)
	case *SortOperator:
		return estimateRows(o.Child)
	case *MaterializeOperator:
		return estimateRows(o.child)
	case *GroupTakeOperator:
		return estimateRows(o.Child)
	case *WindowOperator:
		return estimateRows(o.Child)
	case *HashAggregateOperator:
		// At most one output row per input row.
		return estimateRows(o.Child)
	case *SetOpOperator:
		return estimateRows(o.Left)
	case *AppendOperator:
		left, leftOK := estimateRows(o.Left)
		right, rightOK := estimateRows(o.Right)
		return cappedAdd(left, right), leftOK && rightOK
	case *HashJoinOperator:
		return estimateJoinRows(o.Outer, o.Inner)
	case *NestedLoopJoinOperator:
		return estimateJoinRows(o.Outer, o.Inner)
	case *IndexJoinOperator:
		return estimateJoinRows(o.Outer, o.Inner)
	default:
		return 0, false
	}
}

// exactRowCount reports op's output row count when it can be known exactly
// without scanning — a leaf whose size is materialized (a table or values scan)
// or a `take` over one. It is the sizing companion to estimateRows: a join cache
// pre-sized from an exact count allocates once and never grows, whereas sizing
// from estimateRows could over-allocate badly when the inner is a selective
// filter (whose bound is its child's row count, not its own output).
func exactRowCount(op Operator) (int, bool) {
	switch o := op.(type) {
	case *TableScanOperator:
		if o.table == nil {
			return 0, false
		}
		return o.table.RowCount(), true
	case *ValuesOperator:
		return len(o.rows), true
	case *LimitOperator:
		rows, ok := exactRowCount(o.Child)
		if !ok {
			return 0, false
		}
		if o.Limit >= 0 {
			rows = min(rows, int(o.Offset+o.Limit))
		}
		return rows, true
	default:
		return 0, false
	}
}

// estimateJoinRows bounds a join's output by the product of its inputs' bounds —
// a join can emit no more than the cross product (excluding an outer join's
// NULL-extended rows, which are already within the outer or inner bound).
func estimateJoinRows(outer, inner Operator) (int, bool) {
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return 0, false
	}
	return cappedMul(outerRows, innerRows), true
}

// cappedMul multiplies two row bounds, saturating rather than overflowing.
func cappedMul(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt/b {
		return math.MaxInt
	}
	return a * b
}

// cappedAdd adds two row bounds, saturating rather than overflowing.
func cappedAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}
