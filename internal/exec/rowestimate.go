package exec

import (
	"math"
	"strings"

	"ghala.dev/internal/index"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/table"
)

// defaultRangeSelectivity is the fraction of rows a range predicate is assumed
// to pass when its column is indexed. The engine keeps no histogram, so it
// cannot price a range from the data; it uses the classic one-third default.
// The index's presence is what makes the range cheaper than a scan, not the
// fraction's precision.
const defaultRangeSelectivity = 1.0 / 3.0

// estimateRows estimates the number of rows op will emit, and whether such a
// bound is known. It is a plan-time, shape-based estimate: a leaf scan's bound is
// its exact live-row count and a `take`'s is its `offset+limit`. A filter reduces
// its child's bound by the indexed conjuncts' selectivity (T5.2), and a join
// divides the product of its inputs by the distinct-key divisor when both sides'
// equality keys are indexed (T5.3); every other operator passes its child's count
// through. An operator the estimate cannot sharpen keeps its child's count, so an
// unknown predicate stays pessimistic rather than optimistic.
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
	case *RowCountOperator, *JoinCountOperator:
		return 1, true
	case *IndexGroupCountOperator:
		if o.table == nil {
			return 0, false
		}
		if d, ok := indexDistinctKeys(o.table, o.IndexName); ok && d > 0 {
			return min(o.table.RowCount(), d), true
		}
		return o.table.RowCount(), true
	case *analyzeOperator:
		return estimateRows(o.child)
	case *IndexScanOperator:
		return estimateIndexScanRows(o)
	case *IndexOrderScanOperator:
		if o.table == nil {
			return 0, false
		}
		rows := o.table.RowCount()
		if o.Limit >= 0 {
			rows = min(rows, int(o.Limit))
		}
		return rows, true
	case *TextScanOperator:
		if o.table == nil {
			return 0, false
		}
		return o.table.RowCount(), true
	case *TextSearchOperator:
		if o.table == nil {
			return 0, false
		}
		return o.table.RowCount(), true
	case *LimitOperator:
		rows, ok := estimateRows(o.Child)
		if !ok {
			return 0, false
		}
		avail := max(0, rows-int(o.Offset))
		if o.Limit >= 0 {
			rows = min(avail, int(o.Limit))
		} else {
			rows = avail
		}
		return rows, true
	case *FilterOperator:
		return estimateFilterRows(o.Child, o.Predicate)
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
		if len(o.Keys) == 0 {
			return 1, true
		}
		rows, ok := estimateRows(o.Child)
		if !ok {
			return 0, false
		}
		if len(o.Keys) == 1 {
			if ref, isRef := o.Keys[0].Value.(*prql.ColumnRef); isRef && len(ref.Path) == 0 {
				if d, dok := columnDistinct(o.Child, ref.Index); dok && d > 0 {
					return min(rows, d), true
				}
			}
		}
		return rows, true
	case *SetOpOperator:
		return estimateRows(o.Left)
	case *AppendOperator:
		left, leftOK := estimateRows(o.Left)
		right, rightOK := estimateRows(o.Right)
		return cappedAdd(left, right), leftOK && rightOK
	case *HashJoinOperator:
		return estimateJoinRows(o.Outer, o.Inner, o.keys)
	case *HashAntiJoinOperator:
		return estimateRows(o.Outer)
	case *NestedLoopJoinOperator:
		return estimateJoinRows(o.Outer, o.Inner, nil)
	case *IndexJoinOperator:
		if o.rangeKey != nil {
			outerRows, outerOK := estimateRows(o.Outer)
			innerRows, innerOK := estimateRows(o.Inner)
			if !outerOK || !innerOK {
				return 0, false
			}
			product := cappedMul(outerRows, innerRows)
			if product == 0 {
				return 0, true
			}
			return max(1, int(math.Ceil(float64(product)*defaultRangeSelectivity))), true
		}
		return estimateJoinRows(o.Outer, o.Inner, o.keys)
	default:
		return 0, false
	}
}

// estimateFilterRows bounds a filter's output by its child's bound reduced by
// the selectivity of the predicate's indexed conjuncts (T5.2). A conjunct with
// no usable index leaves the bound unchanged, so the estimate never exceeds the
// child's — an unknown predicate is pessimistic, never optimistic.
func estimateFilterRows(child Operator, pred prql.Expr) (int, bool) {
	rows, ok := estimateRows(child)
	if !ok {
		return 0, false
	}
	view := scanView(child)
	if view == nil || pred == nil {
		return rows, true
	}
	for _, c := range flattenAnd(pred) {
		rows = applyConjunct(rows, c, view)
	}
	return rows, true
}

// applyConjunct reduces an estimated row count by one predicate conjunct's
// selectivity against the filtered table. An equality on a unique index yields
// one row; an equality on a non-unique index yields rowCount/distinctKeys; a
// range on an indexed column yields a fixed fraction. Any other conjunct — an
// unindexed column, a non-literal comparison, a disjunction — leaves the count
// unchanged.
func applyConjunct(rows int, c prql.Expr, view table.View) int {
	if rows <= 0 {
		return rows
	}
	if idx, ok := equalityColumn(c); ok {
		if col, ok := frameColumn(view, idx); ok {
			if index, ok := singleColumnIndex(view, col); ok {
				if index.KeyUnique(view.ColumnMeta()) {
					return 1
				}
				if distinct, ok := indexDistinctKeys(view, index.Name); ok && distinct > 0 {
					return max(1, (rows+distinct-1)/distinct)
				}
			}
		}
		return rows
	}
	if idx, ok := rangeColumn(c); ok {
		if col, ok := frameColumn(view, idx); ok {
			if idxMeta, ok := leadingColumnIndex(view, col); ok {
				if op, litVal, isLit := rangeLiteral(c); isLit && idx < len(view.ColumnMeta()) {
					if key, usable := indexKeyForTarget(view.ColumnMeta()[idx], litVal); usable {
						lo, hi, inclLo, inclHi := indexRangeBounds(op, key, len(idxMeta.Columns) > 1)
						if n, nok := view.CountRange(idxMeta.Name, lo, hi, inclLo, inclHi); nok {
							return min(rows, max(1, n))
						}
					}
				}
				return max(1, int(math.Ceil(float64(rows)*defaultRangeSelectivity)))
			}
		}
	}
	return rows
}

// rangeLiteral extracts (op, literalValue, true) from a `col <op> literal` or
// flipped `literal <op> col` comparison where the constant side is an already-
// bound Literal (parameters stay on defaultRangeSelectivity).
func rangeLiteral(e prql.Expr) (token.Type, any, bool) {
	bin, ok := e.(*prql.Binary)
	if !ok || !isRangeOp(bin.Op) {
		return 0, nil, false
	}
	if ref, isRef := bin.Left.(*prql.ColumnRef); isRef && len(ref.Path) == 0 {
		if lit, isLit := bin.Right.(*prql.Literal); isLit {
			return bin.Op, lit.Value, true
		}
	}
	if ref, isRef := bin.Right.(*prql.ColumnRef); isRef && len(ref.Path) == 0 {
		if lit, isLit := bin.Left.(*prql.Literal); isLit {
			return flipRangeOp(bin.Op), lit.Value, true
		}
	}
	return 0, nil, false
}

// indexRangeBounds computes encoded tree bounds matching IndexScanOperator.probeBounds.
func indexRangeBounds(op token.Type, key []byte, composite bool) (lo, hi []byte, inclLo, inclHi bool) {
	if composite {
		cLo, cHi := index.CompositePrefixBounds(key)
		switch op {
		case token.TokenEq:
			return cLo, cHi, true, false
		case token.TokenGt:
			return cHi, nil, true, false
		case token.TokenGte:
			return cLo, nil, true, false
		case token.TokenLt:
			return nil, cLo, false, false
		case token.TokenLte:
			return nil, cHi, false, false
		}
		return nil, nil, false, false
	}
	switch op {
	case token.TokenEq:
		return key, key, true, true
	case token.TokenGt:
		return key, nil, false, false
	case token.TokenGte:
		return key, nil, true, false
	case token.TokenLt:
		return nil, key, false, false
	case token.TokenLte:
		return nil, key, false, true
	}
	return nil, nil, false, false
}

// frameColumn returns the table column name at frame index idx, or ok=false
// when idx is outside the view's schema. A filter over a scan has the table's
// columns as its frame, so the frame index is the column index; the name is
// taken from the schema rather than the reference, whose Name may be qualified
// (`users.id`) where the index column is bare (`id`).
func frameColumn(view table.View, idx int) (string, bool) {
	schema := view.Schema()
	if idx < 0 || idx >= len(schema) {
		return "", false
	}
	return schema[idx], true
}

// equalityColumn returns the frame index of the bare column in a `col ==
// literal` (or `literal == col`) conjunct, or ok=false for any other shape.
func equalityColumn(e prql.Expr) (int, bool) {
	bin, ok := e.(*prql.Binary)
	if !ok || bin.Op != token.TokenEq {
		return 0, false
	}
	if idx, ok := literalColumn(bin.Left, bin.Right); ok {
		return idx, true
	}
	return literalColumn(bin.Right, bin.Left)
}

// rangeColumn returns the frame index of the bare column in a `col <op> literal`
// (or the flipped form) conjunct, or ok=false for any other shape.
func rangeColumn(e prql.Expr) (int, bool) {
	bin, ok := e.(*prql.Binary)
	if !ok || !isRangeOp(bin.Op) {
		return 0, false
	}
	if idx, ok := literalColumn(bin.Left, bin.Right); ok {
		return idx, true
	}
	return literalColumn(bin.Right, bin.Left)
}

// literalColumn returns the frame index of a bare column compared against a
// literal or bound parameter.
func literalColumn(col, lit prql.Expr) (int, bool) {
	ref, ok := col.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return 0, false
	}
	switch lit.(type) {
	case *prql.Literal, *prql.Param:
		return ref.Index, true
	default:
		return 0, false
	}
}

// isRangeOp reports whether op is one of the four range comparisons.
func isRangeOp(op token.Type) bool {
	switch op {
	case token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return true
	default:
		return false
	}
}

// singleColumnIndex returns the table's non-text single-column index on col, if
// any. Its distinct-key count is exactly the column's distinct-value count, so
// it is the faithful denominator for an equality selectivity.
func singleColumnIndex(view table.View, col string) (table.IndexMeta, bool) {
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) != 1 {
			continue
		}
		if strings.EqualFold(idx.Columns[0], col) {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}

// leadingColumnIndex returns the table's non-text index whose leading column is
// col, if any. A range on the leading column is served by the index, so its
// presence is what makes the range cheaper than a scan.
func leadingColumnIndex(view table.View, col string) (table.IndexMeta, bool) {
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) == 0 {
			continue
		}
		if strings.EqualFold(idx.Columns[0], col) {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}

// indexDistinctKeys returns the named index's distinct-key count, or ok=false
// when the index has no live tree (a declared-but-unloaded index, or a view
// whose tree is unavailable). The read goes through the view's locking accessor,
// so a plan-time estimate does not race a concurrent writer's index maintenance.
func indexDistinctKeys(view table.View, name string) (int, bool) {
	return view.DistinctKeys(name)
}

// estimateIndexScanRows estimates the output of an IndexScanOperator by
// applying the same indexed selectivity rules as FilterOperator: an equality on
// a unique single-column index is 1 row, an equality on a non-unique single-
// column index is rowCount/distinctKeys, and a range or prefix probe applies
// defaultRangeSelectivity.
func estimateIndexScanRows(o *IndexScanOperator) (int, bool) {
	if o.table == nil {
		return 0, false
	}
	rows := o.table.RowCount()
	if rows <= 0 {
		return 0, true
	}
	if o.TextPrefix != nil {
		return max(1, int(math.Ceil(float64(rows)*defaultRangeSelectivity))), true
	}
	idxMeta, found := findIndex(o.table, o.IndexName)
	if !found {
		return rows, true
	}
	if len(o.PrefixRefs) > 0 {
		lo, hi, inclLo, inclHi, usable := o.compositeEstimateBounds(idxMeta)
		if usable {
			if n, ok := o.table.CountRange(idxMeta.Name, lo, hi, inclLo, inclHi); ok {
				return max(1, n), true
			}
		}
		return max(1, int(math.Ceil(float64(rows)*defaultRangeSelectivity))), true
	}
	if o.TargetVal != nil && o.Ref != nil && len(o.Ref.Path) == 0 &&
		(isRangeOp(o.Op) || (o.Op == token.TokenEq && (len(idxMeta.Columns) > 1 || !idxMeta.KeyUnique(o.table.ColumnMeta())))) {
		metas := o.table.ColumnMeta()
		if o.Ref.Index >= 0 && o.Ref.Index < len(metas) {
			if key, usable := indexKeyForTarget(metas[o.Ref.Index], o.TargetVal); usable {
				lo, hi, inclLo, inclHi := indexRangeBounds(o.Op, key, len(idxMeta.Columns) > 1)
				if n, ok := o.table.CountRange(idxMeta.Name, lo, hi, inclLo, inclHi); ok {
					return max(1, n), true
				}
			}
		}
	}
	if o.Op == token.TokenEq {
		if len(idxMeta.Columns) == 1 {
			if idxMeta.KeyUnique(o.table.ColumnMeta()) {
				return 1, true
			}
			if distinct, ok := indexDistinctKeys(o.table, idxMeta.Name); ok && distinct > 0 {
				return max(1, (rows+distinct-1)/distinct), true
			}
		}
		return max(1, int(math.Ceil(float64(rows)*defaultRangeSelectivity))), true
	}
	if isRangeOp(o.Op) {
		return max(1, int(math.Ceil(float64(rows)*defaultRangeSelectivity))), true
	}
	return rows, true
}

// scanView returns the table a scan operator reads, or nil for an operator that
// is not a table scan. It unwraps analyze and filter wrappers so chained filters
// and explain-analyze trees retain their table view.
func scanView(op Operator) table.View {
	switch o := op.(type) {
	case *analyzeOperator:
		return scanView(o.child)
	case *FilterOperator:
		return scanView(o.Child)
	case *TableScanOperator:
		return o.table
	case *IndexScanOperator:
		return o.table
	case *IndexOrderScanOperator:
		return o.table
	default:
		return nil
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

// estimateJoinRows estimates a join's output. It is the product of its inputs'
// bounds — a join can emit no more than the cross product — divided by the
// distinct-key divisor when both sides' equality keys are indexed (T5.3). The
// divisor is what makes a multi-way join's later edges reachable by the index
// path: without it every edge after the first sees the full product and falls to
// the hash join. An outer join's NULL-extended rows are already within the outer
// or inner bound, so the product remains a valid upper bound.
func estimateJoinRows(outer, inner Operator, keys []joinKey) (int, bool) {
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return 0, false
	}
	product := cappedMul(outerRows, innerRows)
	if product == 0 {
		return 0, true
	}
	if div, ok := joinKeyDivisor(outer, inner, keys); ok && div > 1 {
		return max(1, product/div), true
	}
	return product, true
}

// joinKeyDivisor returns the divisor that sharpens a join's output estimate: the
// product over the equality keys of max(distinctOuter, distinctInner), for every
// key whose two columns are each served by a single-column index. ok is false
// when no key qualifies, so the caller keeps the product — the safe upper bound.
func joinKeyDivisor(outer, inner Operator, keys []joinKey) (int, bool) {
	div := 1
	any := false
	for _, k := range keys {
		if k.outerIdx < 0 || k.innerIdx < 0 {
			continue
		}
		od, ok := columnDistinct(outer, k.outerIdx)
		if !ok {
			continue
		}
		id, ok := columnDistinct(inner, k.innerIdx)
		if !ok {
			continue
		}
		if d := max(od, id); d > 1 {
			div = cappedMul(div, d)
			any = true
		}
	}
	return div, any
}

// columnDistinct returns the number of distinct values of op's output column at
// frame index colIdx, tracing through frame-preserving wrappers and joins to
// the leaf scan's single-column index. ok is false for any other operator or
// column, so the divisor is applied only where the count is exact.
func columnDistinct(op Operator, colIdx int) (int, bool) {
	switch o := op.(type) {
	case *analyzeOperator:
		return columnDistinct(o.child, colIdx)
	case *FilterOperator:
		return columnDistinct(o.Child, colIdx)
	case *SortOperator:
		return columnDistinct(o.Child, colIdx)
	case *LimitOperator:
		return columnDistinct(o.Child, colIdx)
	case *MaterializeOperator:
		return columnDistinct(o.child, colIdx)
	case *HashJoinOperator:
		return joinColumnDistinct(o.Outer, o.Inner, colIdx)
	case *HashAntiJoinOperator:
		if colIdx >= len(o.Outer.Schema()) {
			return 1, true
		}
		return columnDistinct(o.Outer, colIdx)
	case *NestedLoopJoinOperator:
		return joinColumnDistinct(o.Outer, o.Inner, colIdx)
	case *IndexJoinOperator:
		return joinColumnDistinct(o.Outer, o.Inner, colIdx)
	}
	view := scanView(op)
	if view == nil {
		return 0, false
	}
	schema := view.Schema()
	if colIdx < 0 || colIdx >= len(schema) {
		return 0, false
	}
	idx, ok := singleColumnIndex(view, schema[colIdx])
	if !ok {
		return 0, false
	}
	return indexDistinctKeys(view, idx.Name)
}

// joinColumnDistinct routes colIdx in a join's [outer..., inner...] frame to
// the side that produced it.
func joinColumnDistinct(outer, inner Operator, colIdx int) (int, bool) {
	outerWidth := len(outer.Schema())
	if colIdx < outerWidth {
		return columnDistinct(outer, colIdx)
	}
	return columnDistinct(inner, colIdx-outerWidth)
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
