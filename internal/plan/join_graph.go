package plan

import (
	"fmt"
	"slices"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

func isValidJoinSide(side string) bool {
	switch side {
	case ir.JoinInner, ir.JoinLeft, ir.JoinRight, ir.JoinFull, ir.JoinSemi, ir.JoinAnti:
		return true
	default:
		return false
	}
}

func joinColumnsForSide(leftCols, rightCols []ir.Column, side string) []ir.Column {
	out := cloneColumns(leftCols)
	if side == ir.JoinSemi || side == ir.JoinAnti {
		return out
	}
	return append(out, cloneColumns(rightCols)...)
}

func lowerJoin(
	left LogicalNode,
	j *ir.Join,
	opts OptimizeOptions,
	st lowerState,
) (LogicalNode, error) {
	if j == nil || !isValidJoinSide(j.Side) {
		return nil, fmt.Errorf("%w: invalid join node", ErrInvalidPlan)
	}
	var (
		right LogicalNode
		err   error
	)
	switch {
	case j.Relation != nil:
		subSt := st
		subSt.depth++
		right, err = lowerPipeline(j.Relation, opts, subSt)
	case j.Table != "":
		right, err = lowerNamedSource(j.Table, j.Alias, opts, st)
	default:
		return nil, fmt.Errorf("%w: join missing right relation", ErrInvalidPlan)
	}
	if err != nil {
		return nil, err
	}

	rightCols := cloneColumns(j.Columns)
	if len(rightCols) != len(right.Schema()) {
		rightCols = cloneColumns(right.Schema())
	}
	return &LogicalJoin{
		Left:      left,
		Right:     right,
		Side:      j.Side,
		On:        j.On,
		Columns:   joinColumnsForSide(left.Schema(), rightCols, j.Side),
		RightCols: rightCols,
	}, nil
}

func foldJoin(j *LogicalJoin, opts OptimizeOptions) (LogicalNode, error) {
	left, err := foldAndSimplify(j.Left, opts)
	if err != nil {
		return nil, err
	}
	right, err := foldAndSimplify(j.Right, opts)
	if err != nil {
		return nil, err
	}
	onExpr, err := foldExpr(j.On, opts.Folder, 0)
	if err != nil {
		return nil, err
	}
	if onExpr != nil {
		b, isBool, isNull := evalBoolConst(onExpr)
		if (isNull || (isBool && !b)) && (j.Side == ir.JoinInner || j.Side == ir.JoinSemi) &&
			allErrorFreeExprs([]ir.Expr{onExpr}) {
			return &LogicalEmpty{Columns: cloneColumns(j.Schema())}, nil
		}
		if isBool && b {
			onExpr = nil
		}
	}
	cp := *j
	cp.Left = left
	cp.Right = right
	cp.On = onExpr
	cp.Columns = joinColumnsForSide(left.Schema(), j.RightCols, j.Side)
	return &cp, nil
}

func valuesColNullability(rows [][]ir.Expr, colIdx int) (nullable, known bool) {
	if len(rows) == 0 {
		return false, false
	}
	for _, row := range rows {
		if colIdx >= len(row) {
			return true, true
		}
		e := row[colIdx]
		switch ex := e.(type) {
		case *ir.Literal:
			if ex.Type == ir.TypeNull || ex.Value == nil {
				return true, true
			}
		case *ir.BlobLit, *ir.EnumRef:
		default:
			return true, false
		}
	}
	return false, true
}

func joinColNullability(j *LogicalJoin, colIdx int) (nullable, known bool) {
	lLen := len(j.Left.Schema())
	if colIdx >= 0 && colIdx < lLen {
		if j.Side == ir.JoinRight || j.Side == ir.JoinFull {
			return true, true
		}
		return columnNullability(j.Left, colIdx)
	}
	if j.Side == ir.JoinSemi || j.Side == ir.JoinAnti {
		return true, false
	}
	rIdx := colIdx - lLen
	if rIdx >= 0 && rIdx < len(j.Right.Schema()) {
		if j.Side == ir.JoinLeft || j.Side == ir.JoinFull {
			return true, true
		}
		return columnNullability(j.Right, rIdx)
	}
	return true, false
}

// isNullRejecting reports whether e can never evaluate to TriTrue when every column
// matched by isTargetNull is SQL NULL (under 3VL semantics).
func isNullRejecting(e ir.Expr, isTargetNull func(int) bool) bool {
	_, mustNotBeTrue := evalNullnessWhenTargetNull(e, isTargetNull)
	return mustNotBeTrue
}

func evalNullnessWhenTargetNull(
	e ir.Expr,
	isTargetNull func(int) bool,
) (mustBeNull, mustNotBeTrue bool) {
	if e == nil {
		return false, false
	}
	switch ex := e.(type) {
	case *ir.ColumnRef:
		if isTargetNull(ex.Index) {
			return true, true
		}
		return false, false
	case *ir.Literal:
		if ex.Type == ir.TypeNull || ex.Value == nil {
			return true, true
		}
		if b, ok := ex.Value.(bool); ok && !b {
			return false, true
		}
		return false, false
	case *ir.IsNull:
		subNull, _ := evalNullnessWhenTargetNull(ex.Expr, isTargetNull)
		if ex.Not && subNull {
			return false, true
		}
		return false, false
	case *ir.Unary:
		subNull, _ := evalNullnessWhenTargetNull(ex.Expr, isTargetNull)
		if subNull {
			return true, true
		}
		return false, false
	case *ir.Binary:
		return evalBinaryNullness(ex.Op, ex.Left, ex.Right, isTargetNull)
	case *ir.Call:
		return evalCallNullness(ex, isTargetNull)
	default:
		return false, false
	}
}

func evalBinaryNullness(
	op token.Type,
	left, right ir.Expr,
	isTargetNull func(int) bool,
) (mustBeNull, mustNotBeTrue bool) {
	lNull, lNotTrue := evalNullnessWhenTargetNull(left, isTargetNull)
	rNull, rNotTrue := evalNullnessWhenTargetNull(right, isTargetNull)

	switch op {
	case token.TokenAnd:
		return lNull && rNull, lNotTrue || rNotTrue
	case token.TokenOr:
		return lNull && rNull, lNotTrue && rNotTrue
	case token.TokenCoalesce:
		if lNull {
			return rNull, rNotTrue
		}
		return false, false
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte,
		token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash,
		token.TokenIntDiv, token.TokenPercent, token.TokenPow,
		token.TokenTilde, token.TokenRegex:
		if lNull || rNull {
			return true, true
		}
		return false, false
	default:
		return false, false
	}
}

func evalCallNullness(ex *ir.Call, isTargetNull func(int) bool) (mustBeNull, mustNotBeTrue bool) {
	if tok, ok := ir.StdBinaryOp(ex.Func); ok && len(ex.Args) == 2 {
		return evalBinaryNullness(tok, ex.Args[0].Value, ex.Args[1].Value, isTargetNull)
	}
	switch ex.Func {
	case "std.not", "std.neg":
		if len(ex.Args) == 1 {
			subNull, _ := evalNullnessWhenTargetNull(ex.Args[0].Value, isTargetNull)
			if subNull {
				return true, true
			}
		}
	case "std.coalesce":
		if len(ex.Args) == 0 {
			return false, false
		}
		for _, a := range ex.Args {
			aNull, _ := evalNullnessWhenTargetNull(a.Value, isTargetNull)
			if !aNull {
				return false, false
			}
		}
		return true, true
	case "std.as":
		valIdx := len(ex.Args) - 1
		if valIdx >= 0 {
			subNull, _ := evalNullnessWhenTargetNull(ex.Args[valIdx].Value, isTargetNull)
			if subNull {
				return true, true
			}
		}
	case "std.in":
		if len(ex.Args) == 2 {
			needleNull, _ := evalNullnessWhenTargetNull(ex.Args[1].Value, isTargetNull)
			if needleNull {
				return false, true
			}
		}
	}
	return false, false
}

func simplifyOuterSide(
	side string,
	conjuncts []ir.Expr,
	leftLen, rightLen int,
) string {
	if len(conjuncts) == 0 {
		return side
	}
	isLeft := func(idx int) bool { return idx >= 0 && idx < leftLen }
	isRight := func(idx int) bool { return idx >= leftLen && idx < leftLen+rightLen }

	var rejLeft, rejRight bool
	for _, c := range conjuncts {
		if !rejLeft && isNullRejecting(c, isLeft) {
			rejLeft = true
		}
		if !rejRight && isNullRejecting(c, isRight) {
			rejRight = true
		}
	}
	switch side {
	case ir.JoinLeft:
		if rejRight {
			return ir.JoinInner
		}
	case ir.JoinRight:
		if rejLeft {
			return ir.JoinInner
		}
	case ir.JoinFull:
		if rejLeft && rejRight {
			return ir.JoinInner
		}
		if rejRight {
			return ir.JoinRight
		}
		if rejLeft {
			return ir.JoinLeft
		}
	}
	return side
}

func findAntiJoinConjunct(conjuncts []ir.Expr, j *LogicalJoin, leftLen, rightLen int) int {
	for i, c := range conjuncts {
		isNull, ok := c.(*ir.IsNull)
		if !ok || isNull.Not {
			continue
		}
		ref, ok := isNull.Expr.(*ir.ColumnRef)
		if !ok || len(ref.Path) > 0 || ref.Index < leftLen || ref.Index >= leftLen+rightLen {
			continue
		}
		nullable, known := columnNullability(j.Right, ref.Index-leftLen)
		if (known && !nullable) || isNullRejecting(j.On, func(idx int) bool { return idx == ref.Index }) {
			return i
		}
	}
	return -1
}

func exprSideUse(e ir.Expr, leftLen int) (usesLeft, usesRight bool) {
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch ex := node.(type) {
		case *ir.ColumnRef:
			if ex.Index < leftLen {
				usesLeft = true
			} else {
				usesRight = true
			}
		case *ir.RowRef:
			if ex.Offset < 0 || len(ex.Names) == 0 {
				usesLeft = true
				usesRight = true
			} else {
				if ex.Offset < leftLen {
					usesLeft = true
				}
				if ex.Offset >= leftLen || len(ex.Names) > leftLen-ex.Offset {
					usesRight = true
				}
			}
		}
		return !usesLeft || !usesRight
	})
	return usesLeft, usesRight
}

func buildRightShiftMap(leftLen, rightLen int) []int {
	m := make([]int, leftLen+rightLen)
	for i := range leftLen {
		m[i] = -1
	}
	for i := range rightLen {
		m[leftLen+i] = i
	}
	return m
}

func pushFilterIntoJoin(conjuncts []ir.Expr, j *LogicalJoin) LogicalNode {
	leftLen := len(j.Left.Schema())
	rightLen := len(j.Right.Schema())

	side := simplifyOuterSide(j.Side, conjuncts, leftLen, rightLen)
	if side == ir.JoinLeft && len(conjuncts) > 0 {
		if antiIdx := findAntiJoinConjunct(conjuncts, j, leftLen, rightLen); antiIdx >= 0 {
			remaining := make([]ir.Expr, 0, len(conjuncts)-1)
			remaining = append(remaining, conjuncts[:antiIdx]...)
			remaining = append(remaining, conjuncts[antiIdx+1:]...)

			antiJoin := pushFilterIntoJoin(nil, &LogicalJoin{
				Left:      j.Left,
				Right:     j.Right,
				Side:      ir.JoinAnti,
				On:        j.On,
				Columns:   cloneColumns(j.Left.Schema()),
				RightCols: j.RightCols,
			})

			padCols := joinColumnsForSide(antiJoin.Schema(), j.RightCols, ir.JoinLeft)
			padExprs := make([]ir.Expr, len(padCols))
			padNames := make([]string, len(padCols))
			for i, c := range antiJoin.Schema() {
				padExprs[i] = &ir.ColumnRef{
					Index:    i,
					Name:     c.Name,
					Segments: slices.Clone(c.Segments),
					Type:     c.Type,
					TypeName: c.TypeName,
					EnumID:   c.EnumID,
				}
				padNames[i] = c.Name
			}
			for i := range j.RightCols {
				padExprs[len(antiJoin.Schema())+i] = &ir.Literal{Type: ir.TypeNull, Value: nil}
				padNames[len(antiJoin.Schema())+i] = j.RightCols[i].Name
			}
			padProj := &LogicalProject{
				Input:   antiJoin,
				Columns: padCols,
				Exprs:   padExprs,
				Names:   padNames,
			}
			if len(remaining) == 0 {
				return padProj
			}
			return pushFilterDown(joinConjuncts(remaining), padProj)
		}
	}

	rightRemap := buildRightShiftMap(leftLen, rightLen)
	var leftPush, rightPush, onKeep, stay []ir.Expr

	for _, c := range conjuncts {
		ul, ur := exprSideUse(c, leftLen)
		switch {
		case ul && !ur:
			if side == ir.JoinInner || side == ir.JoinLeft || side == ir.JoinSemi || side == ir.JoinAnti {
				leftPush = append(leftPush, c)
			} else {
				stay = append(stay, c)
			}
		case !ul && ur:
			if side == ir.JoinInner || side == ir.JoinRight {
				rightPush = append(rightPush, remapExprCols(c, rightRemap))
			} else {
				stay = append(stay, c)
			}
		case ul && ur:
			if side == ir.JoinInner {
				onKeep = append(onKeep, c)
			} else {
				stay = append(stay, c)
			}
		default:
			stay = append(stay, c)
		}
	}

	for _, c := range splitConjuncts(j.On) {
		ul, ur := exprSideUse(c, leftLen)
		switch {
		case ul && !ur && isPureErrorFreeExpr(c):
			if side == ir.JoinInner || side == ir.JoinRight || side == ir.JoinSemi {
				leftPush = append(leftPush, c)
			} else {
				onKeep = append(onKeep, c)
			}
		case !ul && ur && isPureErrorFreeExpr(c):
			if side == ir.JoinInner || side == ir.JoinLeft || side == ir.JoinSemi || side == ir.JoinAnti {
				rightPush = append(rightPush, remapExprCols(c, rightRemap))
			} else {
				onKeep = append(onKeep, c)
			}
		default:
			onKeep = append(onKeep, c)
		}
	}

	optLeft := pushDownOperators(j.Left)
	if len(leftPush) > 0 {
		optLeft = pushFilterDown(joinConjuncts(leftPush), optLeft)
	}
	optRight := pushDownOperators(j.Right)
	if len(rightPush) > 0 {
		optRight = pushFilterDown(joinConjuncts(rightPush), optRight)
	}

	out := &LogicalJoin{
		Left:      optLeft,
		Right:     optRight,
		Side:      side,
		On:        joinConjuncts(onKeep),
		Columns:   joinColumnsForSide(optLeft.Schema(), j.RightCols, side),
		RightCols: j.RightCols,
	}
	if len(stay) > 0 {
		return &LogicalFilter{
			Input:     out,
			Predicate: joinConjuncts(stay),
		}
	}
	return out
}

func propagateEmptyJoin(j *LogicalJoin) LogicalNode {
	left := propagateEmpty(j.Left)
	right := propagateEmpty(j.Right)

	_, leftEmpty := left.(*LogicalEmpty)
	_, rightEmpty := right.(*LogicalEmpty)

	if leftEmpty && rightEmpty && j.Side == ir.JoinFull {
		return &LogicalEmpty{Columns: cloneColumns(j.Schema())}
	}
	if leftEmpty && (j.Side == ir.JoinInner || j.Side == ir.JoinLeft ||
		j.Side == ir.JoinSemi || j.Side == ir.JoinAnti) {
		return &LogicalEmpty{Columns: cloneColumns(j.Schema())}
	}
	if rightEmpty && (j.Side == ir.JoinInner || j.Side == ir.JoinRight || j.Side == ir.JoinSemi) {
		return &LogicalEmpty{Columns: cloneColumns(j.Schema())}
	}

	cp := *j
	cp.Left = left
	cp.Right = right
	cp.Columns = joinColumnsForSide(left.Schema(), j.RightCols, j.Side)
	return &cp
}

// ---------------------------------------------------------------------------
// Baseline Join Ordering (connected greedy inner-join ordering)
// ---------------------------------------------------------------------------

const (
	estCardScanDefault    int64 = 10000
	estCardVirtualDefault int64 = 100
	estCardMinFiltered    int64 = 10
	estCardFilterDivisor  int64 = 10
	maxEstCard            int64 = 1 << 40
)

func estTableCard(tbl *catalog.TableDef, stats TableStatsProvider) int64 {
	if stats != nil && tbl != nil {
		if st, ok := stats(tbl); ok {
			return min(max(st.RowCount, 1), maxEstCard)
		}
	}
	return estCardScanDefault
}

func estLogicalCard(node LogicalNode, stats TableStatsProvider) int64 {
	if node == nil {
		return 0
	}
	switch n := node.(type) {
	case *LogicalEmpty:
		return 0
	case *LogicalValues:
		return int64(len(n.Rows))
	case *LogicalVirtualScan:
		return estCardVirtualDefault
	case *LogicalScan:
		return estTableCard(n.Table, stats)
	case *LogicalLimit:
		in := estLogicalCard(n.Input, stats)
		if n.HasLimit && n.Limit < in {
			return n.Limit
		}
		return in
	case *LogicalProject, *LogicalSort:
		return estLogicalCard(n.Children()[0], stats)
	case *LogicalFilter:
		in := estLogicalCard(n.Input, stats)
		if scan, ok := n.Input.(*LogicalScan); ok {
			if hasExactPKOrUniqueFilter(scan.Table, n.Predicate) {
				return 1
			}
		}
		if stats != nil {
			if in <= 1 {
				return in
			}
			return max(in/estCardFilterDivisor, 1)
		}
		return max(in/estCardFilterDivisor, estCardMinFiltered)
	case *LogicalJoin:
		l := estLogicalCard(n.Left, stats)
		r := estLogicalCard(n.Right, stats)
		switch n.Side {
		case ir.JoinSemi, ir.JoinAnti, ir.JoinLeft:
			return l
		case ir.JoinRight:
			return r
		case ir.JoinFull:
			return min(l+r, maxEstCard)
		default:
			return min(l, r)
		}
	case *LogicalAggregate:
		if len(n.GroupKeys) == 0 {
			return 1
		}
		return max(estLogicalCard(n.Child, stats)/estCardFilterDivisor, 1)
	case *LogicalWindow:
		return estLogicalCard(n.Child, stats)
	case *LogicalSetOp:
		l := estLogicalCard(n.Left, stats)
		r := estLogicalCard(n.Right, stats)
		switch n.Kind {
		case "append":
			return min(l+r, maxEstCard)
		case "remove":
			return l
		case "intersect":
			return min(l, r)
		default:
			return min(l+r, maxEstCard)
		}
	default:
		return estCardScanDefault
	}
}

func hasExactPKOrUniqueFilter(tbl *catalog.TableDef, pred ir.Expr) bool {
	if tbl == nil || pred == nil {
		return false
	}
	eqCols := make(map[int]bool)
	for _, c := range splitConjuncts(pred) {
		lhs, rhs, ok := matchEqExpr(c)
		if !ok {
			continue
		}
		if ref, isRef := lhs.(*ir.ColumnRef); isRef && len(ref.Path) == 0 && !exprHasColRef(rhs) {
			eqCols[ref.Index] = true
		} else if ref, isRef := rhs.(*ir.ColumnRef); isRef && len(ref.Path) == 0 && !exprHasColRef(lhs) {
			eqCols[ref.Index] = true
		}
	}
	if tbl.ClusteredPK && len(tbl.PKColumns) == 1 {
		if _, pkIdx, ok := tbl.Column(tbl.PKColumns[0]); ok && eqCols[pkIdx] {
			return true
		}
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.Unique {
			continue
		}
		keys, ok := resolveSimpleIndexKeys(tbl, idx)
		if !ok || len(keys) == 0 {
			continue
		}
		allMatched := true
		for _, k := range keys {
			if !eqCols[k] {
				allMatched = false
				break
			}
		}
		if allMatched {
			return true
		}
	}
	return false
}

func exprHasColRef(e ir.Expr) bool {
	found := false
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch node.(type) {
		case *ir.ColumnRef, *ir.RowRef:
			found = true
			return false
		}
		return true
	})
	return found
}

func exprHasRowRef(e ir.Expr) bool {
	found := false
	ir.WalkExpr(e, func(node ir.Expr) bool {
		if _, ok := node.(*ir.RowRef); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

type innerJoinLeaf struct {
	node    LogicalNode
	cols    []ir.Column // prefixed schema in original join tree
	origOff int
}

type innerJoinGlobalPred struct {
	expr ir.Expr
	mask []bool // per-leaf dependency
}

func flattenInnerJoin(
	node LogicalNode,
	prefixedCols []ir.Column,
	origOff int,
	leaves *[]innerJoinLeaf,
	preds *[]innerJoinGlobalPred,
) bool {
	j, isJoin := node.(*LogicalJoin)
	if !isJoin || j.Side != ir.JoinInner {
		*leaves = append(*leaves, innerJoinLeaf{
			node:    node,
			cols:    prefixedCols,
			origOff: origOff,
		})
		return true
	}
	if exprHasRowRef(j.On) {
		return false
	}
	lLen := len(j.Left.Schema())
	lCols := prefixedCols[:lLen]
	rCols := j.RightCols
	if !flattenInnerJoin(j.Left, lCols, origOff, leaves, preds) {
		return false
	}
	if !flattenInnerJoin(j.Right, rCols, origOff+lLen, leaves, preds) {
		return false
	}
	if j.On != nil {
		if origOff == 0 {
			for _, c := range splitConjuncts(j.On) {
				*preds = append(*preds, innerJoinGlobalPred{expr: c})
			}
		} else {
			// Shift j.On by origOff to global [0..totalCols) space.
			shiftMap := make([]int, len(j.Schema()))
			for i := range shiftMap {
				shiftMap[i] = origOff + i
			}
			for _, c := range splitConjuncts(j.On) {
				*preds = append(*preds, innerJoinGlobalPred{expr: remapExprCols(c, shiftMap)})
			}
		}
	}
	return true
}

func reorderInnerJoins(node LogicalNode, stats TableStatsProvider) LogicalNode {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *LogicalFilter:
		cp := *n
		cp.Input = reorderInnerJoins(n.Input, stats)
		return &cp
	case *LogicalProject:
		cp := *n
		cp.Input = reorderInnerJoins(n.Input, stats)
		return &cp
	case *LogicalSort:
		cp := *n
		cp.Input = reorderInnerJoins(n.Input, stats)
		return &cp
	case *LogicalLimit:
		cp := *n
		cp.Input = reorderInnerJoins(n.Input, stats)
		return &cp
	case *LogicalAggregate:
		cp := *n
		cp.Child = reorderInnerJoins(n.Child, stats)
		return &cp
	case *LogicalWindow:
		cp := *n
		cp.Child = reorderInnerJoins(n.Child, stats)
		return &cp
	case *LogicalSetOp:
		cp := *n
		cp.Left = reorderInnerJoins(n.Left, stats)
		cp.Right = reorderInnerJoins(n.Right, stats)
		return &cp
	case *LogicalJoin:
		if n.Side != ir.JoinInner {
			cp := *n
			cp.Left = reorderInnerJoins(n.Left, stats)
			cp.Right = reorderInnerJoins(n.Right, stats)
			return &cp
		}
		var leaves []innerJoinLeaf
		var preds []innerJoinGlobalPred
		if !flattenInnerJoin(n, n.Schema(), 0, &leaves, &preds) || len(leaves) < 2 {
			cp := *n
			cp.Left = reorderInnerJoins(n.Left, stats)
			cp.Right = reorderInnerJoins(n.Right, stats)
			return &cp
		}
		return buildOrderedInnerJoin(n, leaves, preds, stats)
	default:
		return node
	}
}

func buildOrderedInnerJoin(
	orig *LogicalJoin,
	leaves []innerJoinLeaf,
	preds []innerJoinGlobalPred,
	stats TableStatsProvider,
) LogicalNode {
	totalCols := len(orig.Schema())
	colToLeaf := make([]int, totalCols)
	for li, lf := range leaves {
		for c := range lf.cols {
			colToLeaf[lf.origOff+c] = li
		}
	}
	for pi := range preds {
		mask := make([]bool, len(leaves))
		ir.WalkExpr(preds[pi].expr, func(ex ir.Expr) bool {
			if ref, ok := ex.(*ir.ColumnRef); ok && ref.Index >= 0 && ref.Index < totalCols {
				mask[colToLeaf[ref.Index]] = true
			}
			return true
		})
		preds[pi].mask = mask
	}

	cards := make([]int64, len(leaves))
	used := make([]bool, len(leaves))
	order := make([]int, 0, len(leaves))
	start := 0
	for i, lf := range leaves {
		cards[i] = estLogicalCard(lf.node, stats)
		if cards[i] < cards[start] {
			start = i
		}
	}
	used[start] = true
	order = append(order, start)

	for len(order) < len(leaves) {
		best := -1
		bestConn := false
		for i := range leaves {
			if used[i] {
				continue
			}
			conn := leafConnectedToSet(i, used, preds)
			if best < 0 || (conn && !bestConn) || (conn == bestConn && cards[i] < cards[best]) {
				best = i
				bestConn = conn
			}
		}
		used[best] = true
		order = append(order, best)
	}

	isIdentityOrder := true
	for i, idx := range order {
		if idx != i {
			isIdentityOrder = false
			break
		}
	}
	if isIdentityOrder {
		for i := range leaves {
			leaves[i].node = reorderInnerJoins(leaves[i].node, stats)
		}
		var splice func(n LogicalNode, idx *int) LogicalNode
		splice = func(n LogicalNode, idx *int) LogicalNode {
			j, ok := n.(*LogicalJoin)
			if !ok || j.Side != ir.JoinInner {
				lf := leaves[*idx].node
				*idx++
				return lf
			}
			cp := *j
			cp.Left = splice(j.Left, idx)
			cp.Right = splice(j.Right, idx)
			return &cp
		}
		idx := 0
		return splice(orig, &idx)
	}
	for i := range leaves {
		leaves[i].node = reorderInnerJoins(leaves[i].node, stats)
	}

	// Build left-deep join tree in `order` and remap predicates into each step's schema.
	curNode := leaves[order[0]].node
	curCols := cloneColumns(leaves[order[0]].cols)
	curOffByOrig := make([]int, totalCols)
	for c := range leaves[order[0]].cols {
		curOffByOrig[leaves[order[0]].origOff+c] = c
	}
	inTree := make([]bool, len(leaves))
	inTree[order[0]] = true
	predUsed := make([]bool, len(preds))

	for _, nextLeafIdx := range order[1:] {
		lf := leaves[nextLeafIdx]
		baseOff := len(curCols)
		for c := range lf.cols {
			curOffByOrig[lf.origOff+c] = baseOff + c
		}
		inTree[nextLeafIdx] = true

		var stepPreds []ir.Expr
		for pi, p := range preds {
			if predUsed[pi] {
				continue
			}
			ready := true
			for li, dep := range p.mask {
				if dep && !inTree[li] {
					ready = false
					break
				}
			}
			if ready {
				predUsed[pi] = true
				stepPreds = append(stepPreds, remapExprCols(p.expr, curOffByOrig))
			}
		}
		curNode = &LogicalJoin{
			Left:      curNode,
			Right:     lf.node,
			Side:      ir.JoinInner,
			On:        joinConjuncts(stepPreds),
			Columns:   joinColumnsForSide(curCols, lf.cols, ir.JoinInner),
			RightCols: lf.cols,
		}
		curCols = curNode.Schema()
	}

	// Restore original output column order with LogicalProject.
	origCols := cloneColumns(orig.Schema())
	projExprs := make([]ir.Expr, totalCols)
	projNames := make([]string, totalCols)
	for i, c := range origCols {
		projExprs[i] = &ir.ColumnRef{
			Index:    curOffByOrig[i],
			Name:     c.Name,
			Segments: slices.Clone(c.Segments),
			Type:     c.Type,
			TypeName: c.TypeName,
			EnumID:   c.EnumID,
		}
		projNames[i] = c.Name
	}
	return &LogicalProject{
		Input:   curNode,
		Columns: origCols,
		Exprs:   projExprs,
		Names:   projNames,
	}
}

func leafConnectedToSet(cand int, inSet []bool, preds []innerJoinGlobalPred) bool {
	for _, p := range preds {
		if !p.mask[cand] {
			continue
		}
		for li, dep := range p.mask {
			if dep && li != cand && inSet[li] {
				return true
			}
		}
	}
	return false
}
