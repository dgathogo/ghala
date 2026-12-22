package plan

import (
	"fmt"
	"slices"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// Physical Join Selection: INLJ -> HashJoin -> NestedLoopJoin
// ---------------------------------------------------------------------------

func matchEqExpr(e ir.Expr) (lhs, rhs ir.Expr, ok bool) {
	switch ex := e.(type) {
	case *ir.Binary:
		if ex.Op == token.TokenEq {
			return ex.Left, ex.Right, true
		}
	case *ir.Call:
		if ex.Func == "std.eq" && len(ex.Args) == 2 {
			return ex.Args[0].Value, ex.Args[1].Value, true
		}
	}
	return nil, nil, false
}

func matchInequalityExpr(e ir.Expr) (lhs, rhs ir.Expr, op valcmp.CompareOp, ok bool) {
	var tok token.Type
	switch ex := e.(type) {
	case *ir.Binary:
		tok = ex.Op
		lhs, rhs = ex.Left, ex.Right
	case *ir.Call:
		var mapped bool
		if tok, mapped = ir.StdBinaryOp(ex.Func); mapped && len(ex.Args) == 2 {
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
	leftExpr  ir.Expr
	rightCol  int
	isLower   bool // true for rightCol > / >= leftExpr
	inclusive bool
	lossless  bool
}

type colRangePredPair struct {
	lower *joinRangePred
	upper *joinRangePred
}

func isLosslessJoinRangeTypes(leftExpr ir.Expr, leftSchema []ir.Column, rightCol ir.Column) bool {
	if rightCol.Type == ir.TypeFloat || rightCol.Type == ir.TypeUnknown || rightCol.Type == ir.TypeNull {
		return false
	}
	leftType, _, leftEnumID, _ := exprTypeIdentity(leftExpr, leftSchema)
	if leftType != rightCol.Type {
		return false
	}
	if rightCol.Type == ir.TypeEnum {
		return leftEnumID != 0 && leftEnumID == rightCol.EnumID
	}
	return true
}

func extractJoinRangePreds(
	resConjuncts []ir.Expr,
	leftSchema []ir.Column,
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

		var leftExpr ir.Expr
		var rightRef *ir.ColumnRef
		var rightOp valcmp.CompareOp
		switch {
		case lUL && !lUR && !rUL && rUR:
			ref, ok := rhs.(*ir.ColumnRef)
			if !ok || len(ref.Path) != 0 {
				continue
			}
			leftExpr = lhs
			rightRef = ref
			rightOp = flipCompareOp(op)
		case !lUL && lUR && rUL && !rUR:
			ref, ok := lhs.(*ir.ColumnRef)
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

func splitJoinCondition(on ir.Expr, leftLen, rightLen int) (equi []JoinKeyPair, residual ir.Expr) {
	if on == nil {
		return nil, nil
	}
	rightShift := buildRightShiftMap(leftLen, rightLen)
	var resParts []ir.Expr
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
			lEnum, rEnum := ir.ExprEnumID(lhs), ir.ExprEnumID(rhs)
			equi = append(equi, JoinKeyPair{
				LeftExpr:    lhs,
				RightExpr:   remapExprCols(rhs, rightShift),
				LeftEnumID:  lEnum,
				RightEnumID: rEnum,
			})
		case !lUL && lUR && rUL && !rUR:
			lEnum, rEnum := ir.ExprEnumID(rhs), ir.ExprEnumID(lhs)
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

func equiKeysToExpr(equi []JoinKeyPair, leftLen int, rightCols []ir.Column) ir.Expr {
	if len(equi) == 0 {
		return nil
	}
	shiftRight := make([]int, len(rightCols))
	for i := range shiftRight {
		shiftRight[i] = leftLen + i
	}
	parts := make([]ir.Expr, len(equi))
	for i, kp := range equi {
		parts[i] = &ir.Binary{
			Op:    token.TokenEq,
			Left:  kp.LeftExpr,
			Right: remapExprCols(kp.RightExpr, shiftRight),
			Type:  ir.TypeBool,
		}
	}
	return joinConjuncts(parts)
}

func extractScanAndFilter(node LogicalNode) (*LogicalScan, ir.Expr, bool) {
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

func maxParamIndex(e ir.Expr) int {
	maxP := 0
	ir.WalkExpr(e, func(node ir.Expr) bool {
		if p, ok := node.(*ir.Param); ok && p.Index > maxP {
			maxP = p.Index
		}
		return true
	})
	return maxP
}

func tryPlanIndexNestedLoopJoin(
	j *LogicalJoin,
	equi []JoinKeyPair,
	residual ir.Expr,
	pctx physCtx,
) (PhysicalNode, bool, error) {
	if j.Side != ir.JoinInner && j.Side != ir.JoinLeft && j.Side != ir.JoinSemi && j.Side != ir.JoinAnti {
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
		if ref, ok := kp.RightExpr.(*ir.ColumnRef); ok && len(ref.Path) == 0 {
			if ref.Index >= 0 && ref.Index < len(rightScan.Columns) &&
				rightScan.Columns[ref.Index].Type == ir.TypeEnum {
				refEnumID := rightScan.Columns[ref.Index].EnumID
				if kp.LeftEnumID == 0 || kp.LeftEnumID != refEnumID {
					continue
				}
			}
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
			if j.Side == ir.JoinInner && leftCard < buildCard {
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
	lookupKeys := make([]ir.Expr, 0, len(best.equiIdxs)+2)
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
				Expr: &ir.Param{
					Index: idx,
					Type:  ir.TypeUnknown,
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
				Expr: &ir.Param{
					Index: idx,
					Type:  ir.TypeUnknown,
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
			pExpr := &ir.Param{Index: paramOffset + 1, Type: ir.TypeUnknown, Name: "__inlj_0"}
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
			pExpr := &ir.Param{
				Index: paramOffset + 1 + i,
				Type:  ir.TypeUnknown,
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

func nonNilExprs(exprs ...ir.Expr) []ir.Expr {
	var out []ir.Expr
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
	if leftEmpty && rightEmpty && j.Side == ir.JoinFull {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}
	if leftEmpty && (j.Side == ir.JoinInner || j.Side == ir.JoinLeft ||
		j.Side == ir.JoinSemi || j.Side == ir.JoinAnti) {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}
	if rightEmpty && (j.Side == ir.JoinInner || j.Side == ir.JoinRight || j.Side == ir.JoinSemi) {
		return &PhysicalEmpty{Columns: cloneColumns(j.Schema())}, nil
	}

	if len(equi) > 0 {
		buildLeft := j.Side == ir.JoinInner &&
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

func collectExprColRefsSplit(e ir.Expr, leftLen int, leftNeed, rightNeed []bool) {
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch ex := node.(type) {
		case *ir.ColumnRef:
			if ex.Index >= 0 && ex.Index < leftLen {
				leftNeed[ex.Index] = true
			} else if rIdx := ex.Index - leftLen; rIdx >= 0 && rIdx < len(rightNeed) {
				rightNeed[rIdx] = true
			}
		case *ir.RowRef:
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
	origCols []ir.Column,
) (outMap, combinedMap []int, outCols []ir.Column) {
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

	newLeftCols := make([]ir.Column, newLeftLen)
	for i := range leftLen {
		if leftMap[i] >= 0 && i < len(origCols) {
			newLeftCols[leftMap[i]] = cloneColumn(origCols[i])
		}
	}

	if side == ir.JoinSemi || side == ir.JoinAnti {
		return leftMap, combinedMap, newLeftCols
	}

	newRightLen := 0
	for _, rm := range rightMap {
		if rm >= 0 && rm+1 > newRightLen {
			newRightLen = rm + 1
		}
	}
	outCols = make([]ir.Column, newLeftLen+newRightLen)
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
	if n.Side != ir.JoinSemi && n.Side != ir.JoinAnti {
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
	if n.Side != ir.JoinSemi && n.Side != ir.JoinAnti {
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

	newLookups := make([]ir.Expr, len(n.LookupKeys))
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
	if n.Side != ir.JoinSemi && n.Side != ir.JoinAnti {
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
