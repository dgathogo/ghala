package plan

import (
	"fmt"
	"slices"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/valcmp"
)

func isValidJoinSide(side string) bool {
	switch side {
	case prql.JoinInner, prql.JoinLeft, prql.JoinRight, prql.JoinFull, prql.JoinSemi, prql.JoinAnti:
		return true
	default:
		return false
	}
}

func joinColumnsForSide(leftCols, rightCols []prql.Column, side string) []prql.Column {
	out := cloneColumns(leftCols)
	if side == prql.JoinSemi || side == prql.JoinAnti {
		return out
	}
	return append(out, cloneColumns(rightCols)...)
}

func lowerJoin(
	left LogicalNode,
	j *prql.Join,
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
		if (isNull || (isBool && !b)) && (j.Side == prql.JoinInner || j.Side == prql.JoinSemi) &&
			allErrorFreeExprs([]prql.Expr{onExpr}) {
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

func valuesColNullability(rows [][]prql.Expr, colIdx int) (nullable, known bool) {
	if len(rows) == 0 {
		return false, false
	}
	for _, row := range rows {
		if colIdx >= len(row) {
			return true, true
		}
		e := row[colIdx]
		switch ex := e.(type) {
		case *prql.Literal:
			if ex.Type == prql.TypeNull || ex.Value == nil {
				return true, true
			}
		case *prql.BlobLit, *prql.EnumRef:
		default:
			return true, false
		}
	}
	return false, true
}

func joinColNullability(j *LogicalJoin, colIdx int) (nullable, known bool) {
	lLen := len(j.Left.Schema())
	if colIdx >= 0 && colIdx < lLen {
		if j.Side == prql.JoinRight || j.Side == prql.JoinFull {
			return true, true
		}
		return columnNullability(j.Left, colIdx)
	}
	if j.Side == prql.JoinSemi || j.Side == prql.JoinAnti {
		return true, false
	}
	rIdx := colIdx - lLen
	if rIdx >= 0 && rIdx < len(j.Right.Schema()) {
		if j.Side == prql.JoinLeft || j.Side == prql.JoinFull {
			return true, true
		}
		return columnNullability(j.Right, rIdx)
	}
	return true, false
}

// isNullRejecting reports whether e can never evaluate to TriTrue when every column
// matched by isTargetNull is SQL NULL (under 3VL semantics).
func isNullRejecting(e prql.Expr, isTargetNull func(int) bool) bool {
	_, mustNotBeTrue := evalNullnessWhenTargetNull(e, isTargetNull)
	return mustNotBeTrue
}

func evalNullnessWhenTargetNull(
	e prql.Expr,
	isTargetNull func(int) bool,
) (mustBeNull, mustNotBeTrue bool) {
	if e == nil {
		return false, false
	}
	switch ex := e.(type) {
	case *prql.ColumnRef:
		if isTargetNull(ex.Index) {
			return true, true
		}
		return false, false
	case *prql.Literal:
		if ex.Type == prql.TypeNull || ex.Value == nil {
			return true, true
		}
		if b, ok := ex.Value.(bool); ok && !b {
			return false, true
		}
		return false, false
	case *prql.IsNull:
		subNull, _ := evalNullnessWhenTargetNull(ex.Expr, isTargetNull)
		if ex.Not && subNull {
			return false, true
		}
		return false, false
	case *prql.Unary:
		subNull, _ := evalNullnessWhenTargetNull(ex.Expr, isTargetNull)
		if subNull {
			return true, true
		}
		return false, false
	case *prql.Binary:
		return evalBinaryNullness(ex.Op, ex.Left, ex.Right, isTargetNull)
	case *prql.Call:
		return evalCallNullness(ex, isTargetNull)
	default:
		return false, false
	}
}

func evalBinaryNullness(
	op token.Type,
	left, right prql.Expr,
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

func evalCallNullness(ex *prql.Call, isTargetNull func(int) bool) (mustBeNull, mustNotBeTrue bool) {
	if tok, ok := stdBinaryOpMap[ex.Func]; ok && len(ex.Args) == 2 {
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
	conjuncts []prql.Expr,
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
	case prql.JoinLeft:
		if rejRight {
			return prql.JoinInner
		}
	case prql.JoinRight:
		if rejLeft {
			return prql.JoinInner
		}
	case prql.JoinFull:
		if rejLeft && rejRight {
			return prql.JoinInner
		}
		if rejRight {
			return prql.JoinLeft
		}
		if rejLeft {
			return prql.JoinRight
		}
	}
	return side
}

func findAntiJoinConjunct(conjuncts []prql.Expr, j *LogicalJoin, leftLen, rightLen int) int {
	for i, c := range conjuncts {
		isNull, ok := c.(*prql.IsNull)
		if !ok || isNull.Not {
			continue
		}
		ref, ok := isNull.Expr.(*prql.ColumnRef)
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

func exprSideUse(e prql.Expr, leftLen int) (usesLeft, usesRight bool) {
	walkExpr(e, func(node prql.Expr) bool {
		switch ex := node.(type) {
		case *prql.ColumnRef:
			if ex.Index < leftLen {
				usesLeft = true
			} else {
				usesRight = true
			}
		case *prql.RowRef:
			if ex.Offset < leftLen {
				usesLeft = true
			} else {
				usesRight = true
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

func pushFilterIntoJoin(conjuncts []prql.Expr, j *LogicalJoin) LogicalNode {
	leftLen := len(j.Left.Schema())
	rightLen := len(j.Right.Schema())

	side := simplifyOuterSide(j.Side, conjuncts, leftLen, rightLen)
	if side == prql.JoinLeft && len(conjuncts) > 0 {
		if antiIdx := findAntiJoinConjunct(conjuncts, j, leftLen, rightLen); antiIdx >= 0 {
			remaining := make([]prql.Expr, 0, len(conjuncts)-1)
			remaining = append(remaining, conjuncts[:antiIdx]...)
			remaining = append(remaining, conjuncts[antiIdx+1:]...)

			antiJoin := pushFilterIntoJoin(nil, &LogicalJoin{
				Left:      j.Left,
				Right:     j.Right,
				Side:      prql.JoinAnti,
				On:        j.On,
				Columns:   cloneColumns(j.Left.Schema()),
				RightCols: j.RightCols,
			})

			padCols := joinColumnsForSide(antiJoin.Schema(), j.RightCols, prql.JoinLeft)
			padExprs := make([]prql.Expr, len(padCols))
			padNames := make([]string, len(padCols))
			for i, c := range antiJoin.Schema() {
				padExprs[i] = &prql.ColumnRef{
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
				padExprs[len(antiJoin.Schema())+i] = &prql.Literal{Type: prql.TypeNull, Value: nil}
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
	var leftPush, rightPush, onKeep, stay []prql.Expr

	for _, c := range conjuncts {
		ul, ur := exprSideUse(c, leftLen)
		switch {
		case ul && !ur:
			if side == prql.JoinInner || side == prql.JoinLeft || side == prql.JoinSemi || side == prql.JoinAnti {
				leftPush = append(leftPush, c)
			} else {
				stay = append(stay, c)
			}
		case !ul && ur:
			if side == prql.JoinInner || side == prql.JoinRight {
				rightPush = append(rightPush, remapExprCols(c, rightRemap))
			} else {
				stay = append(stay, c)
			}
		case ul && ur:
			if side == prql.JoinInner {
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
		case ul && !ur:
			if side == prql.JoinInner || side == prql.JoinRight || side == prql.JoinSemi {
				leftPush = append(leftPush, c)
			} else {
				onKeep = append(onKeep, c)
			}
		case !ul && ur:
			if side == prql.JoinInner || side == prql.JoinLeft || side == prql.JoinSemi || side == prql.JoinAnti {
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

	if leftEmpty && rightEmpty && j.Side == prql.JoinFull {
		return &LogicalEmpty{Columns: cloneColumns(j.Schema())}
	}
	if leftEmpty && (j.Side == prql.JoinInner || j.Side == prql.JoinLeft ||
		j.Side == prql.JoinSemi || j.Side == prql.JoinAnti) {
		return &LogicalEmpty{Columns: cloneColumns(j.Schema())}
	}
	if rightEmpty && (j.Side == prql.JoinInner || j.Side == prql.JoinRight || j.Side == prql.JoinSemi) {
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
		case prql.JoinSemi, prql.JoinAnti, prql.JoinLeft:
			return l
		case prql.JoinRight:
			return r
		case prql.JoinFull:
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

func hasExactPKOrUniqueFilter(tbl *catalog.TableDef, pred prql.Expr) bool {
	if tbl == nil || pred == nil {
		return false
	}
	eqCols := make(map[int]bool)
	for _, c := range splitConjuncts(pred) {
		lhs, rhs, ok := matchEqExpr(c)
		if !ok {
			continue
		}
		if ref, isRef := lhs.(*prql.ColumnRef); isRef && len(ref.Path) == 0 && !exprHasColRef(rhs) {
			eqCols[ref.Index] = true
		} else if ref, isRef := rhs.(*prql.ColumnRef); isRef && len(ref.Path) == 0 && !exprHasColRef(lhs) {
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

func exprHasColRef(e prql.Expr) bool {
	found := false
	walkExpr(e, func(node prql.Expr) bool {
		switch node.(type) {
		case *prql.ColumnRef, *prql.RowRef:
			found = true
			return false
		}
		return true
	})
	return found
}

func exprHasRowRef(e prql.Expr) bool {
	found := false
	walkExpr(e, func(node prql.Expr) bool {
		if _, ok := node.(*prql.RowRef); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

type innerJoinLeaf struct {
	node    LogicalNode
	cols    []prql.Column // prefixed schema in original join tree
	origOff int
}

type innerJoinGlobalPred struct {
	expr prql.Expr
	mask []bool // per-leaf dependency
}

func flattenInnerJoin(
	node LogicalNode,
	prefixedCols []prql.Column,
	origOff int,
	leaves *[]innerJoinLeaf,
	preds *[]innerJoinGlobalPred,
) bool {
	j, isJoin := node.(*LogicalJoin)
	if !isJoin || j.Side != prql.JoinInner {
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
	// Shift j.On by origOff to global [0..totalCols) space.
	shiftMap := make([]int, len(j.Schema()))
	for i := range shiftMap {
		shiftMap[i] = origOff + i
	}
	for _, c := range splitConjuncts(j.On) {
		*preds = append(*preds, innerJoinGlobalPred{expr: remapExprCols(c, shiftMap)})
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
		if n.Side != prql.JoinInner {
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
		walkExpr(preds[pi].expr, func(ex prql.Expr) bool {
			if ref, ok := ex.(*prql.ColumnRef); ok && ref.Index >= 0 && ref.Index < totalCols {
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
		cp := *orig
		cp.Left = reorderInnerJoins(orig.Left, stats)
		cp.Right = reorderInnerJoins(orig.Right, stats)
		return &cp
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

		var stepPreds []prql.Expr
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
			Side:      prql.JoinInner,
			On:        joinConjuncts(stepPreds),
			Columns:   joinColumnsForSide(curCols, lf.cols, prql.JoinInner),
			RightCols: lf.cols,
		}
		curCols = curNode.Schema()
	}

	// Restore original output column order with LogicalProject.
	origCols := cloneColumns(orig.Schema())
	projExprs := make([]prql.Expr, totalCols)
	projNames := make([]string, totalCols)
	for i, c := range origCols {
		projExprs[i] = &prql.ColumnRef{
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

// ---------------------------------------------------------------------------
// Physical Join Selection: INLJ -> HashJoin -> NestedLoopJoin
// ---------------------------------------------------------------------------

func matchEqExpr(e prql.Expr) (lhs, rhs prql.Expr, ok bool) {
	switch ex := e.(type) {
	case *prql.Binary:
		if ex.Op == token.TokenEq {
			return ex.Left, ex.Right, true
		}
	case *prql.Call:
		if ex.Func == "std.eq" && len(ex.Args) == 2 {
			return ex.Args[0].Value, ex.Args[1].Value, true
		}
	}
	return nil, nil, false
}

func matchInequalityExpr(e prql.Expr) (lhs, rhs prql.Expr, op valcmp.CompareOp, ok bool) {
	var tok token.Type
	switch ex := e.(type) {
	case *prql.Binary:
		tok = ex.Op
		lhs, rhs = ex.Left, ex.Right
	case *prql.Call:
		var mapped bool
		if tok, mapped = stdBinaryOpMap[ex.Func]; mapped && len(ex.Args) == 2 {
			lhs, rhs = ex.Args[0].Value, ex.Args[1].Value
		}
	}
	cmpOp, isCmp := tokenToCompareOp(tok)
	if !isCmp {
		return nil, nil, 0, false
	}
	switch cmpOp {
	case valcmp.OpLt, valcmp.OpLte, valcmp.OpGt, valcmp.OpGte:
		return lhs, rhs, cmpOp, true
	default:
		return nil, nil, 0, false
	}
}

type joinRangePred struct {
	conjIdx   int
	leftExpr  prql.Expr
	rightCol  int
	isLower   bool // true for rightCol > / >= leftExpr
	inclusive bool
	lossless  bool
}

type colRangePredPair struct {
	lower *joinRangePred
	upper *joinRangePred
}

func isLosslessJoinRangeTypes(leftExpr prql.Expr, leftSchema []prql.Column, rightCol prql.Column) bool {
	if rightCol.Type == prql.TypeFloat || rightCol.Type == prql.TypeUnknown || rightCol.Type == prql.TypeNull {
		return false
	}
	leftType, _, leftEnumID, _ := exprTypeIdentity(leftExpr, leftSchema)
	if leftType != rightCol.Type {
		return false
	}
	if rightCol.Type == prql.TypeEnum {
		return leftEnumID != 0 && leftEnumID == rightCol.EnumID
	}
	return true
}

func extractJoinRangePreds(
	resConjuncts []prql.Expr,
	leftSchema []prql.Column,
	rightScan *LogicalScan,
) map[int]*colRangePredPair {
	if len(resConjuncts) == 0 || rightScan == nil {
		return nil
	}
	leftLen := len(leftSchema)
	out := make(map[int]*colRangePredPair)
	for ci, c := range resConjuncts {
		lhs, rhs, op, ok := matchInequalityExpr(c)
		if !ok {
			continue
		}
		lUL, lUR := exprSideUse(lhs, leftLen)
		rUL, rUR := exprSideUse(rhs, leftLen)

		var leftExpr prql.Expr
		var rightRef *prql.ColumnRef
		var rightOp valcmp.CompareOp
		switch {
		case lUL && !lUR && !rUL && rUR:
			ref, ok := rhs.(*prql.ColumnRef)
			if !ok || len(ref.Path) != 0 {
				continue
			}
			leftExpr = lhs
			rightRef = ref
			rightOp = flipCompareOp(op)
		case !lUL && lUR && rUL && !rUR:
			ref, ok := lhs.(*prql.ColumnRef)
			if !ok || len(ref.Path) != 0 {
				continue
			}
			leftExpr = rhs
			rightRef = ref
			rightOp = op
		default:
			continue
		}

		rIdx := rightRef.Index - leftLen
		if rIdx < 0 || rIdx >= len(rightScan.Columns) {
			continue
		}
		colDef := rightScan.Columns[rIdx]
		recType, ok := prqlTypeToRecordType(colDef.Type)
		if !ok || !recType.KeyOrderable() {
			continue
		}

		pair := out[rIdx]
		if pair == nil {
			pair = &colRangePredPair{}
			out[rIdx] = pair
		}
		isLower := rightOp == valcmp.OpGt || rightOp == valcmp.OpGte
		inclusive := rightOp == valcmp.OpGte || rightOp == valcmp.OpLte
		pred := &joinRangePred{
			conjIdx:   ci,
			leftExpr:  leftExpr,
			rightCol:  rIdx,
			isLower:   isLower,
			inclusive: inclusive,
			lossless:  isLosslessJoinRangeTypes(leftExpr, leftSchema, colDef),
		}
		if isLower {
			if pair.lower == nil {
				pair.lower = pred
			}
		} else if pair.upper == nil {
			pair.upper = pred
		}
	}
	return out
}

func splitJoinCondition(on prql.Expr, leftLen, rightLen int) (equi []JoinKeyPair, residual prql.Expr) {
	if on == nil {
		return nil, nil
	}
	rightShift := buildRightShiftMap(leftLen, rightLen)
	var resParts []prql.Expr
	for _, c := range splitConjuncts(on) {
		lhs, rhs, ok := matchEqExpr(c)
		if !ok {
			resParts = append(resParts, c)
			continue
		}
		lUL, lUR := exprSideUse(lhs, leftLen)
		rUL, rUR := exprSideUse(rhs, leftLen)
		switch {
		case lUL && !lUR && !rUL && rUR:
			lEnum, rEnum := exprEnumID(lhs), exprEnumID(rhs)
			equi = append(equi, JoinKeyPair{
				LeftExpr:    lhs,
				RightExpr:   remapExprCols(rhs, rightShift),
				LeftEnumID:  lEnum,
				RightEnumID: rEnum,
			})
		case !lUL && lUR && rUL && !rUR:
			lEnum, rEnum := exprEnumID(rhs), exprEnumID(lhs)
			equi = append(equi, JoinKeyPair{
				LeftExpr:    rhs,
				RightExpr:   remapExprCols(lhs, rightShift),
				LeftEnumID:  lEnum,
				RightEnumID: rEnum,
			})
		default:
			resParts = append(resParts, c)
		}
	}
	return equi, joinConjuncts(resParts)
}

func exprEnumID(e prql.Expr) int {
	switch ex := e.(type) {
	case *prql.ColumnRef:
		return ex.EnumID
	case *prql.EnumRef:
		return ex.EnumID
	case *prql.Param:
		return ex.EnumID
	}
	return 0
}

func equiKeysToExpr(equi []JoinKeyPair, leftLen int, rightCols []prql.Column) prql.Expr {
	if len(equi) == 0 {
		return nil
	}
	shiftRight := make([]int, len(rightCols))
	for i := range shiftRight {
		shiftRight[i] = leftLen + i
	}
	parts := make([]prql.Expr, len(equi))
	for i, kp := range equi {
		parts[i] = &prql.Binary{
			Op:    token.TokenEq,
			Left:  kp.LeftExpr,
			Right: remapExprCols(kp.RightExpr, shiftRight),
			Type:  prql.TypeBool,
		}
	}
	return joinConjuncts(parts)
}

func extractScanAndFilter(node LogicalNode) (*LogicalScan, prql.Expr, bool) {
	switch n := node.(type) {
	case *LogicalScan:
		return n, nil, true
	case *LogicalFilter:
		if sc, ok := n.Input.(*LogicalScan); ok {
			return sc, n.Predicate, true
		}
	}
	return nil, nil, false
}

func maxParamIndex(e prql.Expr) int {
	maxP := 0
	walkExpr(e, func(node prql.Expr) bool {
		if p, ok := node.(*prql.Param); ok && p.Index > maxP {
			maxP = p.Index
		}
		return true
	})
	return maxP
}

func tryPlanIndexNestedLoopJoin(
	j *LogicalJoin,
	equi []JoinKeyPair,
	residual prql.Expr,
	pctx physCtx,
) (PhysicalNode, bool, error) {
	if j.Side != prql.JoinInner && j.Side != prql.JoinLeft && j.Side != prql.JoinSemi && j.Side != prql.JoinAnti {
		return nil, false, nil
	}
	rightScan, rightPred, ok := extractScanAndFilter(j.Right)
	if !ok || rightScan.Table == nil {
		return nil, false, nil
	}
	resConjuncts := splitConjuncts(residual)
	rangeByRightCol := extractJoinRangePreds(resConjuncts, j.Left.Schema(), rightScan)
	if len(equi) == 0 && len(rangeByRightCol) == 0 {
		return nil, false, nil
	}
	// Without runtime table stats, fall back to HashJoin when Right has an exact PK/unique
	// filter and Left is likely larger than a small lookup.
	if len(equi) > 0 && pctx.opts.Stats == nil && rightPred != nil &&
		hasExactPKOrUniqueFilter(rightScan.Table, rightPred) &&
		estLogicalCard(j.Left, nil) > estCardVirtualDefault {
		return nil, false, nil
	}

	tbl := rightScan.Table
	// Map right column index -> indices into `equi` where RightExpr is a bare ColumnRef.
	equiByRightCol := make(map[int][]int)
	for i, kp := range equi {
		if ref, ok := kp.RightExpr.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
			equiByRightCol[ref.Index] = append(equiByRightCol[ref.Index], i)
		}
	}

	type matchCand struct {
		score       int
		isClustered bool
		isCovering  bool
		isUnique    bool
		hasRange    bool
		rangeCol    int
		rangeLower  *joinRangePred
		rangeUpper  *joinRangePred
		index       *catalog.IndexDef
		keyCols     []int
		equiIdxs    []int
	}
	var best matchCand

	if tbl.ClusteredPK && len(tbl.PKColumns) == 1 {
		if _, pkIdx, ok := tbl.Column(tbl.PKColumns[0]); ok {
			if idxs := equiByRightCol[pkIdx]; len(idxs) > 0 {
				best = matchCand{
					score:       1000,
					isClustered: true,
					isCovering:  true,
					isUnique:    true,
					keyCols:     []int{pkIdx},
					equiIdxs:    []int{idxs[0]},
				}
			} else if rp := rangeByRightCol[pkIdx]; rp != nil && (rp.lower != nil || rp.upper != nil) {
				score := 50
				if rp.lower != nil && rp.upper != nil {
					score = 80
				}
				best = matchCand{
					score:       score,
					isClustered: true,
					isCovering:  true,
					hasRange:    true,
					rangeCol:    pkIdx,
					rangeLower:  rp.lower,
					rangeUpper:  rp.upper,
					keyCols:     []int{pkIdx},
				}
			}
		}
	}

	for i := range tbl.Indexes {
		idxDef := &tbl.Indexes[i]
		keyCols, ok := resolveSimpleIndexKeys(tbl, idxDef)
		if !ok || len(keyCols) == 0 {
			continue
		}
		var matchedIdxs []int
		for _, kc := range keyCols {
			cands := equiByRightCol[kc]
			if len(cands) == 0 {
				break
			}
			matchedIdxs = append(matchedIdxs, cands[0])
		}
		var rp *colRangePredPair
		rangeCol := -1
		if len(matchedIdxs) < len(keyCols) {
			nextCol := keyCols[len(matchedIdxs)]
			if candRP := rangeByRightCol[nextCol]; candRP != nil &&
				(candRP.lower != nil || candRP.upper != nil) {
				rp = candRP
				rangeCol = nextCol
			}
		}
		if len(matchedIdxs) == 0 && rp == nil {
			continue
		}

		var score int
		var isUnique bool
		switch {
		case len(matchedIdxs) > 0:
			score = len(matchedIdxs) * 100
			isUnique = idxDef.Unique && len(matchedIdxs) == len(keyCols) && rp == nil
			if isUnique {
				score = 900
			} else if rp != nil {
				if rp.lower != nil && rp.upper != nil {
					score += 40
				} else {
					score += 20
				}
			}
		default:
			score = 40
			if rp.lower != nil && rp.upper != nil {
				score = 70
			}
		}

		usedCols := keyCols[:len(matchedIdxs)]
		if rp != nil {
			usedCols = keyCols[:len(matchedIdxs)+1]
		}
		isCovering := false
		if pctx.scanNeeded != nil {
			rightNeed := slices.Clone(pctx.scanNeeded[rightScan])
			if len(rightNeed) == len(rightScan.Columns) {
				collectExprColRefs(rightPred, rightNeed)
				lLen := len(j.Left.Schema())
				rLen := len(j.Right.Schema())
				lDummy := make([]bool, lLen)
				for ci, conj := range resConjuncts {
					if rp != nil {
						if rp.lower != nil && rp.lower.lossless && rp.lower.conjIdx == ci {
							continue
						}
						if rp.upper != nil && rp.upper.lossless && rp.upper.conjIdx == ci {
							continue
						}
					}
					collectExprColRefsSplit(conj, lLen, lDummy, rightNeed)
				}
				usedSet := make(map[int]bool, len(matchedIdxs))
				for _, ei := range matchedIdxs {
					usedSet[ei] = true
				}
				for ei, kp := range equi {
					if !usedSet[ei] && len(rightNeed) == rLen {
						collectExprColRefs(kp.RightExpr, rightNeed)
					}
				}
				candProj := filterProjectedCols(rightScan.ProjectedCols, rightNeed)
				if isIndexCovering(tbl, idxDef, candProj) {
					score += 8
					isCovering = true
				}
			}
		}
		if score > best.score || (score == best.score && !best.isClustered &&
			best.index != nil && idxDef.Name < best.index.Name) {
			var rLo, rHi *joinRangePred
			if rp != nil {
				rLo, rHi = rp.lower, rp.upper
			}
			best = matchCand{
				score:      score,
				isCovering: isCovering,
				isUnique:   isUnique,
				hasRange:   rp != nil,
				rangeCol:   rangeCol,
				rangeLower: rLo,
				rangeUpper: rHi,
				index:      idxDef,
				keyCols:    usedCols,
				equiIdxs:   matchedIdxs,
			}
		}
	}

	if best.score == 0 {
		return nil, false, nil
	}

	if len(best.equiIdxs) == 0 {
		leftCard := min(max(estLogicalCard(j.Left, pctx.opts.Stats), 1), maxEstCard)
		twoSided := best.rangeLower != nil && best.rangeUpper != nil
		maxLeft := int64(16)
		if twoSided {
			maxLeft = 64
		}
		if best.isClustered || best.isCovering {
			maxLeft = 64
			if twoSided {
				maxLeft = 256
			}
		}
		if leftCard > maxLeft {
			return nil, false, nil
		}
		if pctx.opts.Stats != nil {
			if rightStats, hasStats := pctx.opts.Stats(tbl); hasStats {
				rightBaseCard := rightStats.RowCount
				depth := min(max(rightStats.Depth, 1), 64)
				rightOutCard := estLogicalCard(j.Right, pctx.opts.Stats)
				if rightBaseCard == 0 && leftCard <= estCardMinFiltered {
					rightBaseCard = estCardScanDefault
					depth = 2
					if rightPred != nil && hasExactPKOrUniqueFilter(tbl, rightPred) {
						rightOutCard = 1
					} else {
						rightOutCard = estCardScanDefault
					}
				} else {
					rightBaseCard = min(max(rightBaseCard, 1), maxEstCard)
				}
				estMatches := max(rightBaseCard/6, 1)
				if twoSided {
					estMatches = max(rightBaseCard/16, 1)
				}
				matchFetchCost := int64(4)
				if best.isClustered || best.isCovering {
					matchFetchCost = 1
				}
				inljCost := leftCard * (int64(depth)*4 + 8 + estMatches*matchFetchCost)
				rightScanCost := rightBaseCard * 2
				if rightPred != nil && hasExactPKOrUniqueFilter(tbl, rightPred) {
					rightScanCost = 16
				}
				rightOut := min(max(rightOutCard, 1), maxEstCard)
				nljCost := rightScanCost + leftCard*rightOut*3
				if inljCost >= nljCost {
					return nil, false, nil
				}
			}
		}
	} else if pctx.opts.Stats != nil {
		if rightStats, hasStats := pctx.opts.Stats(tbl); hasStats {
			leftCard := min(max(estLogicalCard(j.Left, pctx.opts.Stats), 1), maxEstCard)
			rightBaseCard := rightStats.RowCount
			depth := min(max(rightStats.Depth, 1), 64)
			rightOutCard := estLogicalCard(j.Right, pctx.opts.Stats)
			if rightBaseCard == 0 && leftCard <= estCardMinFiltered {
				// Empty inner table with selective outer (e.g. PreparedStmt before load): keep INLJ.
				rightBaseCard = estCardScanDefault
				depth = 2
				if rightPred != nil && hasExactPKOrUniqueFilter(tbl, rightPred) {
					rightOutCard = 1
				} else {
					rightOutCard = estCardScanDefault
				}
			} else {
				rightBaseCard = min(max(rightBaseCard, 1), maxEstCard)
			}

			perProbe := int64(depth)*4 + 8
			if !best.isClustered && !best.isCovering {
				perProbe += 8
			}
			if !best.isUnique {
				perProbe += 4
			}
			inljCost := leftCard * perProbe

			rightScanCost := rightBaseCard * 2
			if rightPred != nil && hasExactPKOrUniqueFilter(tbl, rightPred) {
				rightScanCost = 16
			}
			buildCard := min(max(rightOutCard, 1), maxEstCard)
			if j.Side == prql.JoinInner && leftCard < buildCard {
				buildCard = leftCard
			}
			hashCost := rightScanCost + buildCard*3 + leftCard
			if hashCost < inljCost {
				return nil, false, nil
			}
		}
	}

	leftPhys, err := toPhysical(j.Left, pctx)
	if err != nil {
		return nil, false, err
	}
	if _, ok := leftPhys.(*PhysicalEmpty); ok {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, true, nil
	}

	paramOffset := maxParamIndex(rightPred)
	lookupKeys := make([]prql.Expr, 0, len(best.equiIdxs)+2)
	usedEqui := make(map[int]bool, len(best.equiIdxs))
	for _, eqIdx := range best.equiIdxs {
		lookupKeys = append(lookupKeys, equi[eqIdx].LeftExpr)
		usedEqui[eqIdx] = true
	}

	buildRangeCR := func(colIdx int) ColumnRange {
		recType, _ := prqlTypeToRecordType(rightScan.Columns[colIdx].Type)
		cr := ColumnRange{
			ColumnName: tbl.Columns[colIdx].Name,
			ColumnIdx:  colIdx,
			Type:       recType,
			IsExact:    false,
		}
		if best.rangeLower != nil {
			idx := paramOffset + 1 + len(lookupKeys)
			lookupKeys = append(lookupKeys, best.rangeLower.leftExpr)
			cr.Lower = BoundEndpoint{
				Expr: &prql.Param{
					Index: idx,
					Type:  prql.TypeUnknown,
					Name:  fmt.Sprintf("__inlj_%d", idx-paramOffset-1),
				},
				Inclusive: best.rangeLower.inclusive,
				IsSet:     true,
			}
		}
		if best.rangeUpper != nil {
			idx := paramOffset + 1 + len(lookupKeys)
			lookupKeys = append(lookupKeys, best.rangeUpper.leftExpr)
			cr.Upper = BoundEndpoint{
				Expr: &prql.Param{
					Index: idx,
					Type:  prql.TypeUnknown,
					Name:  fmt.Sprintf("__inlj_%d", idx-paramOffset-1),
				},
				Inclusive: best.rangeUpper.inclusive,
				IsSet:     true,
			}
		}
		return cr
	}

	var rightPhys PhysicalNode
	if best.isClustered {
		pkIdx := best.keyCols[0]
		var rkRange ColumnRange
		if best.hasRange {
			rkRange = buildRangeCR(pkIdx)
		} else {
			pExpr := &prql.Param{Index: paramOffset + 1, Type: prql.TypeUnknown, Name: "__inlj_0"}
			recType, _ := prqlTypeToRecordType(rightScan.Columns[pkIdx].Type)
			rkRange = ColumnRange{
				ColumnName: tbl.Columns[pkIdx].Name,
				ColumnIdx:  pkIdx,
				Type:       recType,
				Lower:      BoundEndpoint{Expr: pExpr, Inclusive: true, IsSet: true},
				Upper:      BoundEndpoint{Expr: pExpr, Inclusive: true, IsSet: true},
				IsExact:    true,
			}
		}
		rightPhys = &PhysicalTableScan{
			Table:         tbl,
			Alias:         rightScan.Alias,
			Columns:       cloneColumns(rightScan.Columns),
			ProjectedCols: slices.Clone(rightScan.ProjectedCols),
			RowKeyRange:   &rkRange,
		}
	} else {
		keyBounds := make([]ColumnRange, len(best.keyCols))
		for i := range best.equiIdxs {
			colIdx := best.keyCols[i]
			pExpr := &prql.Param{
				Index: paramOffset + 1 + i,
				Type:  prql.TypeUnknown,
				Name:  fmt.Sprintf("__inlj_%d", i),
			}
			recType, _ := prqlTypeToRecordType(rightScan.Columns[colIdx].Type)
			keyBounds[i] = ColumnRange{
				ColumnName: tbl.Columns[colIdx].Name,
				ColumnIdx:  colIdx,
				Type:       recType,
				Lower:      BoundEndpoint{Expr: pExpr, Inclusive: true, IsSet: true},
				Upper:      BoundEndpoint{Expr: pExpr, Inclusive: true, IsSet: true},
				IsExact:    true,
			}
		}
		if best.hasRange {
			keyBounds[len(best.equiIdxs)] = buildRangeCR(best.rangeCol)
		}
		rightPhys = &PhysicalIndexScan{
			Table:         tbl,
			Index:         best.index,
			Alias:         rightScan.Alias,
			Columns:       cloneColumns(rightScan.Columns),
			ProjectedCols: slices.Clone(rightScan.ProjectedCols),
			KeyBounds:     keyBounds,
		}
	}
	if rightPred != nil {
		rightPhys = &PhysicalFilter{
			Input:     rightPhys,
			Predicate: rightPred,
		}
	}

	var leftoverEqui []JoinKeyPair
	for i, kp := range equi {
		if !usedEqui[i] {
			leftoverEqui = append(leftoverEqui, kp)
		}
	}
	keptResParts := resConjuncts[:0]
	for ci, conj := range resConjuncts {
		if best.hasRange {
			if best.rangeLower != nil && best.rangeLower.lossless && best.rangeLower.conjIdx == ci {
				continue
			}
			if best.rangeUpper != nil && best.rangeUpper.lossless && best.rangeUpper.conjIdx == ci {
				continue
			}
		}
		keptResParts = append(keptResParts, conj)
	}
	keptResidual := joinConjuncts(keptResParts)
	fullResidual := joinConjuncts(nonNilExprs(
		equiKeysToExpr(leftoverEqui, len(j.Left.Schema()), j.Right.Schema()),
		keptResidual,
	))

	return &PhysicalIndexNestedLoopJoin{
		Left:        leftPhys,
		Right:       rightPhys,
		Side:        j.Side,
		LookupKeys:  lookupKeys,
		ParamOffset: paramOffset,
		RightIndex:  best.index,
		Residual:    fullResidual,
		Columns:     cloneColumns(j.Schema()),
	}, true, nil
}

func nonNilExprs(exprs ...prql.Expr) []prql.Expr {
	var out []prql.Expr
	for _, e := range exprs {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

func planJoinNode(j *LogicalJoin, pctx physCtx) (PhysicalNode, error) {
	lLen := len(j.Left.Schema())
	rLen := len(j.Right.Schema())
	equi, residual := splitJoinCondition(j.On, lLen, rLen)

	if inlj, used, err := tryPlanIndexNestedLoopJoin(j, equi, residual, pctx); err != nil {
		return nil, err
	} else if used {
		return inlj, nil
	}

	leftPhys, err := toPhysical(j.Left, pctx)
	if err != nil {
		return nil, err
	}
	rightPhys, err := toPhysical(j.Right, pctx)
	if err != nil {
		return nil, err
	}

	_, leftEmpty := leftPhys.(*PhysicalEmpty)
	_, rightEmpty := rightPhys.(*PhysicalEmpty)
	if leftEmpty && rightEmpty && j.Side == prql.JoinFull {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}
	if leftEmpty && (j.Side == prql.JoinInner || j.Side == prql.JoinLeft ||
		j.Side == prql.JoinSemi || j.Side == prql.JoinAnti) {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}
	if rightEmpty && (j.Side == prql.JoinInner || j.Side == prql.JoinRight || j.Side == prql.JoinSemi) {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}

	if len(equi) > 0 {
		buildLeft := j.Side == prql.JoinInner &&
			estLogicalCard(j.Left, pctx.opts.Stats) < estLogicalCard(j.Right, pctx.opts.Stats)
		return &PhysicalHashJoin{
			Left:      leftPhys,
			Right:     rightPhys,
			Side:      j.Side,
			EquiKeys:  equi,
			Residual:  residual,
			BuildLeft: buildLeft,
			Columns:   cloneColumns(j.Schema()),
		}, nil
	}

	return &PhysicalNestedLoopJoin{
		Left:     leftPhys,
		Right:    rightPhys,
		Side:     j.Side,
		Residual: j.On,
		Columns:  cloneColumns(j.Schema()),
	}, nil
}

// ---------------------------------------------------------------------------
// Join-tree Column Pruning & Reindexing
// ---------------------------------------------------------------------------

func collectExprColRefsSplit(e prql.Expr, leftLen int, leftNeed, rightNeed []bool) {
	walkExpr(e, func(node prql.Expr) bool {
		switch ex := node.(type) {
		case *prql.ColumnRef:
			if ex.Index >= 0 && ex.Index < leftLen {
				leftNeed[ex.Index] = true
			} else if rIdx := ex.Index - leftLen; rIdx >= 0 && rIdx < len(rightNeed) {
				rightNeed[rIdx] = true
			}
		case *prql.RowRef:
			for i := range ex.Names {
				idx := ex.Offset + i
				if idx >= 0 && idx < leftLen {
					leftNeed[idx] = true
				} else if rIdx := idx - leftLen; rIdx >= 0 && rIdx < len(rightNeed) {
					rightNeed[rIdx] = true
				}
			}
		}
		return true
	})
}

func buildJoinPruneMaps(
	leftLen, rightLen int,
	side string,
	leftMap, rightMap []int,
	newLeftLen int,
	origCols []prql.Column,
) (outMap, combinedMap []int, outCols []prql.Column) {
	combinedMap = make([]int, leftLen+rightLen)
	for i := range leftLen {
		combinedMap[i] = leftMap[i]
	}
	for i := range rightLen {
		if rightMap[i] >= 0 {
			combinedMap[leftLen+i] = newLeftLen + rightMap[i]
		} else {
			combinedMap[leftLen+i] = -1
		}
	}

	newLeftCols := make([]prql.Column, newLeftLen)
	for i := range leftLen {
		if leftMap[i] >= 0 && i < len(origCols) {
			newLeftCols[leftMap[i]] = cloneColumn(origCols[i])
		}
	}

	if side == prql.JoinSemi || side == prql.JoinAnti {
		return leftMap, combinedMap, newLeftCols
	}

	newRightLen := 0
	for _, rm := range rightMap {
		if rm >= 0 && rm+1 > newRightLen {
			newRightLen = rm + 1
		}
	}
	outCols = make([]prql.Column, newLeftLen+newRightLen)
	copy(outCols, newLeftCols)
	for i := range rightLen {
		if rightMap[i] >= 0 && leftLen+i < len(origCols) {
			outCols[newLeftLen+rightMap[i]] = cloneColumn(origCols[leftLen+i])
		}
	}
	return combinedMap, combinedMap, outCols
}

func pruneHashJoin(n *PhysicalHashJoin, needed []bool) (PhysicalNode, []int) {
	lLen := len(n.Left.Schema())
	rLen := len(n.Right.Schema())
	leftNeed := make([]bool, lLen)
	rightNeed := make([]bool, rLen)

	copy(leftNeed, needed[:min(len(needed), lLen)])
	if n.Side != prql.JoinSemi && n.Side != prql.JoinAnti {
		for i := 0; i < rLen && lLen+i < len(needed); i++ {
			rightNeed[i] = needed[lLen+i]
		}
	}
	for _, kp := range n.EquiKeys {
		collectExprColRefs(kp.LeftExpr, leftNeed)
		collectExprColRefs(kp.RightExpr, rightNeed)
	}
	collectExprColRefsSplit(n.Residual, lLen, leftNeed, rightNeed)

	newLeft, leftMap := pruneAndReindex(n.Left, leftNeed)
	newRight, rightMap := pruneAndReindex(n.Right, rightNeed)
	outMap, combinedMap, outCols := buildJoinPruneMaps(
		lLen, rLen, n.Side, leftMap, rightMap, len(newLeft.Schema()), n.Columns,
	)

	newEqui := make([]JoinKeyPair, len(n.EquiKeys))
	for i, kp := range n.EquiKeys {
		newEqui[i] = JoinKeyPair{
			LeftExpr:    remapExprCols(kp.LeftExpr, leftMap),
			RightExpr:   remapExprCols(kp.RightExpr, rightMap),
			LeftEnumID:  kp.LeftEnumID,
			RightEnumID: kp.RightEnumID,
		}
	}
	return &PhysicalHashJoin{
		Left:      newLeft,
		Right:     newRight,
		Side:      n.Side,
		EquiKeys:  newEqui,
		Residual:  remapExprCols(n.Residual, combinedMap),
		BuildLeft: n.BuildLeft,
		Columns:   outCols,
	}, outMap
}

func pruneIndexNestedLoopJoin(n *PhysicalIndexNestedLoopJoin, needed []bool) (PhysicalNode, []int) {
	lLen := len(n.Left.Schema())
	rLen := len(n.Right.Schema())
	leftNeed := make([]bool, lLen)
	rightNeed := make([]bool, rLen)

	copy(leftNeed, needed[:min(len(needed), lLen)])
	if n.Side != prql.JoinSemi && n.Side != prql.JoinAnti {
		for i := 0; i < rLen && lLen+i < len(needed); i++ {
			rightNeed[i] = needed[lLen+i]
		}
	}
	for _, lk := range n.LookupKeys {
		collectExprColRefs(lk, leftNeed)
	}
	collectExprColRefsSplit(n.Residual, lLen, leftNeed, rightNeed)

	newLeft, leftMap := pruneAndReindex(n.Left, leftNeed)
	newRight, rightMap := pruneAndReindex(n.Right, rightNeed)
	outMap, combinedMap, outCols := buildJoinPruneMaps(
		lLen, rLen, n.Side, leftMap, rightMap, len(newLeft.Schema()), n.Columns,
	)

	newLookups := make([]prql.Expr, len(n.LookupKeys))
	for i, lk := range n.LookupKeys {
		newLookups[i] = remapExprCols(lk, leftMap)
	}
	return &PhysicalIndexNestedLoopJoin{
		Left:        newLeft,
		Right:       newRight,
		Side:        n.Side,
		LookupKeys:  newLookups,
		ParamOffset: n.ParamOffset,
		RightIndex:  n.RightIndex,
		Residual:    remapExprCols(n.Residual, combinedMap),
		Columns:     outCols,
	}, outMap
}

func pruneNestedLoopJoin(n *PhysicalNestedLoopJoin, needed []bool) (PhysicalNode, []int) {
	lLen := len(n.Left.Schema())
	rLen := len(n.Right.Schema())
	leftNeed := make([]bool, lLen)
	rightNeed := make([]bool, rLen)

	copy(leftNeed, needed[:min(len(needed), lLen)])
	if n.Side != prql.JoinSemi && n.Side != prql.JoinAnti {
		for i := 0; i < rLen && lLen+i < len(needed); i++ {
			rightNeed[i] = needed[lLen+i]
		}
	}
	collectExprColRefsSplit(n.Residual, lLen, leftNeed, rightNeed)

	newLeft, leftMap := pruneAndReindex(n.Left, leftNeed)
	newRight, rightMap := pruneAndReindex(n.Right, rightNeed)
	outMap, combinedMap, outCols := buildJoinPruneMaps(
		lLen, rLen, n.Side, leftMap, rightMap, len(newLeft.Schema()), n.Columns,
	)

	return &PhysicalNestedLoopJoin{
		Left:     newLeft,
		Right:    newRight,
		Side:     n.Side,
		Residual: remapExprCols(n.Residual, combinedMap),
		Columns:  outCols,
	}, outMap
}
