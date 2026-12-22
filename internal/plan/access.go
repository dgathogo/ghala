package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// Access path selection, range bound narrowing, Sort elimination & TopN fusion
// ---------------------------------------------------------------------------

type predComparison struct {
	conjIdx    int
	colIdx     int
	op         valcmp.CompareOp
	rhs        ir.Expr
	rhsVal     record.Value
	hasVal     bool
	isParam    bool
	subsumable bool
	groupParts int
	enumID     int
}

type resolvedIndexKey struct {
	name      string
	expr      ir.Expr
	colIdx    int
	path      []int
	recType   record.Type
	enumID    int
	nullable  bool
	isDynamic bool
}

type accessCand struct {
	score          int
	isTable        bool
	isTrigram      bool
	index          *catalog.IndexDef
	textIndex      *catalog.TextIndexDef
	trigrams       []string
	triPatternExpr ir.Expr
	triIsRegex     bool
	pkRange        *ColumnRange
	keyBounds      []ColumnRange
	subsumedConjs  map[int]bool
	reverse        bool
	sortMatches    bool
	tieName        string
}

type colBoundState struct {
	colIdx            int
	colName           string
	recType           record.Type
	nullable          bool
	isDynamic         bool
	lower             BoundEndpoint
	upper             BoundEndpoint
	lowerParamConjIdx int
	upperParamConjIdx int
	subsumedConjs     []int
	appliedParts      map[int]int
	requiredParts     map[int]int
	isExact           bool
	empty             bool
}

func isNumericRecordType(t record.Type) bool {
	return t == record.TypeInt || t == record.TypeFloat
}

func boundFamilyMatch(a, b record.Type) bool {
	return a == b || (isNumericRecordType(a) && isNumericRecordType(b))
}

type colMeta struct {
	name     string
	typ      ir.Type
	nullable bool
	enumID   int
}

type physCtx struct {
	opts       OptimizeOptions
	scanNeeded map[*LogicalScan][]bool
}

func toPhysicalWithNeed(
	node LogicalNode,
	opts OptimizeOptions,
	scanNeeded map[*LogicalScan][]bool,
) (PhysicalNode, error) {
	return toPhysical(node, physCtx{opts: opts, scanNeeded: scanNeeded})
}

func toPhysical(node LogicalNode, pctx physCtx) (PhysicalNode, error) {
	if node == nil {
		return nil, nil
	}
	switch n := node.(type) {
	case *LogicalEmpty:
		return &PhysicalEmpty{Columns: cloneColumns(n.Columns)}, nil
	case *LogicalScan:
		return planTableAccess(n, nil, nil, pctx)
	case *LogicalFTSSearch:
		return &PhysicalFTSSearch{
			Table:         n.Table,
			TextIndex:     n.TextIndex,
			Alias:         n.Alias,
			Query:         n.Query,
			AllowedFields: slices.Clone(n.AllowedFields),
			Weights:       slices.Clone(n.Weights),
			Mode:          n.Mode,
			ScoreColIdx:   n.ScoreColIdx,
			Columns:       cloneColumns(n.Columns),
			ProjectedCols: slices.Clone(n.ProjectedCols),
		}, nil
	case *LogicalVirtualScan:
		return &PhysicalVirtualScan{
			VirtualTable:  n.VirtualTable,
			Alias:         n.Alias,
			Columns:       cloneColumns(n.Columns),
			ProjectedCols: slices.Clone(n.ProjectedCols),
		}, nil
	case *LogicalValues:
		return &PhysicalValues{
			Columns:       cloneColumns(n.Columns),
			Rows:          n.Rows,
			ProjectedCols: slices.Clone(n.ProjectedCols),
		}, nil
	case *LogicalFilter:
		return planFilterStack(n, nil, pctx)
	case *LogicalSort:
		return planSortStack(n, pctx)
	case *LogicalProject:
		in, err := toPhysical(n.Input, pctx)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*PhysicalEmpty); ok {
			return &PhysicalEmpty{Columns: cloneColumns(n.Columns)}, nil
		}
		return &PhysicalProject{
			Input:   in,
			Columns: cloneColumns(n.Columns),
			Exprs:   slices.Clone(n.Exprs),
			Names:   slices.Clone(n.Names),
		}, nil
	case *LogicalLimit:
		return planLimitNode(n, pctx)
	case *LogicalJoin:
		return planJoinNode(n, pctx)
	case *LogicalAggregate:
		return planAggregateNode(n, pctx)
	case *LogicalWindow:
		return planWindowNode(n, pctx)
	case *LogicalSetOp:
		return planSetOpNode(n, pctx)
	default:
		return nil, fmt.Errorf("%w: unexpected logical node %T", ErrInvalidPlan, node)
	}
}

func planLimitNode(n *LogicalLimit, pctx physCtx) (PhysicalNode, error) {
	if n.HasLimit && n.Limit == 0 && n.StartExpr == nil && n.EndExpr == nil {
		return &PhysicalEmpty{Columns: cloneColumns(n.Schema())}, nil
	}
	if sortNode, ok := n.Input.(*LogicalSort); ok {
		in, err := planSortStack(sortNode, pctx)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*PhysicalEmpty); ok {
			return &PhysicalEmpty{Columns: cloneColumns(n.Schema())}, nil
		}
		if physSort, ok := in.(*PhysicalSort); ok &&
			n.HasLimit && n.Limit > 0 && n.StartExpr == nil && n.EndExpr == nil &&
			n.Offset <= math.MaxInt64-n.Limit {
			return &PhysicalTopN{
				Input:   physSort.Input,
				OrderBy: physSort.OrderBy,
				Offset:  n.Offset,
				Limit:   n.Limit,
			}, nil
		}
		if n.HasLimit && n.Limit > 0 && n.StartExpr == nil && n.EndExpr == nil && n.Offset <= math.MaxInt64-n.Limit {
			if ftsNode, isDirectFTS := unwrapFTSTopKTarget(in); isDirectFTS {
				topK64 := n.Offset + n.Limit
				if topK64 <= int64(math.MaxInt) {
					if ftsNode.TopK == 0 || int(topK64) < ftsNode.TopK {
						ftsNode.TopK = int(topK64)
					}
					if n.Offset == 0 {
						return in, nil
					}
				}
			}
		}
		return &PhysicalLimit{
			Input:     in,
			Offset:    n.Offset,
			Limit:     n.Limit,
			HasLimit:  n.HasLimit,
			StartExpr: n.StartExpr,
			EndExpr:   n.EndExpr,
		}, nil
	}
	in, err := toPhysical(n.Input, pctx)
	if err != nil {
		return nil, err
	}
	if _, ok := in.(*PhysicalEmpty); ok {
		return &PhysicalEmpty{Columns: cloneColumns(n.Schema())}, nil
	}
	if n.HasLimit && n.Limit > 0 && n.StartExpr == nil && n.EndExpr == nil && n.Offset <= math.MaxInt64-n.Limit {
		if ftsNode, isDirectFTS := unwrapFTSTopKTarget(in); isDirectFTS {
			topK64 := n.Offset + n.Limit
			if topK64 <= int64(math.MaxInt) {
				if ftsNode.TopK == 0 || int(topK64) < ftsNode.TopK {
					ftsNode.TopK = int(topK64)
				}
				if n.Offset == 0 {
					return in, nil
				}
			}
		}
	}
	return &PhysicalLimit{
		Input:     in,
		Offset:    n.Offset,
		Limit:     n.Limit,
		HasLimit:  n.HasLimit,
		StartExpr: n.StartExpr,
		EndExpr:   n.EndExpr,
	}, nil
}

func planSortStack(s *LogicalSort, pctx physCtx) (PhysicalNode, error) {
	// Check if input is Filter->Scan, Scan, FTSSearch, or Project->(Filter->)Scan/FTSSearch.
	switch in := s.Input.(type) {
	case *LogicalFTSSearch:
		phys, err := toPhysical(in, pctx)
		if err != nil {
			return nil, err
		}
		if ftsSearchMatchesSort(in, s.OrderBy) {
			return phys, nil
		}
		return &PhysicalSort{
			Input:   phys,
			OrderBy: slices.Clone(s.OrderBy),
		}, nil
	case *LogicalScan:
		return planTableAccess(in, nil, s.OrderBy, pctx)
	case *LogicalFilter:
		if scan, ok := in.Input.(*LogicalScan); ok {
			return planTableAccess(scan, in, s.OrderBy, pctx)
		}
	case *LogicalProject:
		// Check if sort keys map directly to columns below Project so index/PK/FTS scan can eliminate Sort.
		mappedOrder, ok := mapSortThroughProject(s.OrderBy, in)
		if ok {
			switch sub := in.Input.(type) {
			case *LogicalFTSSearch:
				if ftsSearchMatchesSort(sub, mappedOrder) {
					phys, err := toPhysical(sub, pctx)
					if err != nil {
						return nil, err
					}
					return wrapProjectIfSortEliminated(phys, in, s.OrderBy)
				}
			case *LogicalScan:
				phys, err := planTableAccess(sub, nil, mappedOrder, pctx)
				if err != nil {
					return nil, err
				}
				return wrapProjectIfSortEliminated(phys, in, s.OrderBy)
			case *LogicalFilter:
				if scan, ok := sub.Input.(*LogicalScan); ok {
					phys, err := planTableAccess(scan, sub, mappedOrder, pctx)
					if err != nil {
						return nil, err
					}
					return wrapProjectIfSortEliminated(phys, in, s.OrderBy)
				}
			}
		}
	}

	in, err := toPhysical(s.Input, pctx)
	if err != nil {
		return nil, err
	}
	if _, ok := in.(*PhysicalEmpty); ok {
		return &PhysicalEmpty{Columns: cloneColumns(s.Schema())}, nil
	}
	return &PhysicalSort{
		Input:   in,
		OrderBy: slices.Clone(s.OrderBy),
	}, nil
}

func wrapProjectIfSortEliminated(
	phys PhysicalNode,
	proj *LogicalProject,
	origOrder []ir.SortField,
) (PhysicalNode, error) {
	if _, ok := phys.(*PhysicalEmpty); ok {
		return &PhysicalEmpty{Columns: cloneColumns(proj.Columns)}, nil
	}
	if sortNode, hasSort := phys.(*PhysicalSort); hasSort {
		// Sort was not eliminated; place Sort above Project using original OrderBy.
		return &PhysicalSort{
			Input: &PhysicalProject{
				Input:   sortNode.Input,
				Columns: cloneColumns(proj.Columns),
				Exprs:   slices.Clone(proj.Exprs),
				Names:   slices.Clone(proj.Names),
			},
			OrderBy: slices.Clone(origOrder),
		}, nil
	}
	return &PhysicalProject{
		Input:   phys,
		Columns: cloneColumns(proj.Columns),
		Exprs:   slices.Clone(proj.Exprs),
		Names:   slices.Clone(proj.Names),
	}, nil
}

func mapSortThroughProject(fields []ir.SortField, proj *LogicalProject) ([]ir.SortField, bool) {
	out := make([]ir.SortField, len(fields))
	for i, f := range fields {
		rewritten, ok := rewriteExprThroughProject(f.Expr, proj.Exprs)
		if !ok {
			return nil, false
		}
		out[i] = ir.SortField{Expr: rewritten, Desc: f.Desc}
	}
	return out, true
}

func planFilterStack(f *LogicalFilter, orderBy []ir.SortField, pctx physCtx) (PhysicalNode, error) {
	switch in := f.Input.(type) {
	case *LogicalScan:
		return planTableAccess(in, f, orderBy, pctx)
	case *LogicalVirtualScan, *LogicalValues:
		metas := metasFromColumns(in.Schema(), in)
		conjuncts := splitConjuncts(f.Predicate)
		_, emptyIdx := buildColumnBounds(conjuncts, metas, pctx.opts.Folder)
		if emptyIdx >= 0 && allErrorFreeExprs(conjuncts) {
			return &PhysicalEmpty{Columns: cloneColumns(f.Schema())}, nil
		}
		physIn, err := toPhysical(in, pctx)
		if err != nil {
			return nil, err
		}
		return &PhysicalFilter{
			Input:     physIn,
			Predicate: f.Predicate,
		}, nil
	default:
		physIn, err := toPhysical(in, pctx)
		if err != nil {
			return nil, err
		}
		if _, ok := physIn.(*PhysicalEmpty); ok {
			return &PhysicalEmpty{Columns: cloneColumns(f.Schema())}, nil
		}
		return &PhysicalFilter{
			Input:     physIn,
			Predicate: f.Predicate,
		}, nil
	}
}

func metasFromColumns(cols []ir.Column, node LogicalNode) []colMeta {
	metas := make([]colMeta, len(cols))
	tblScan, isTbl := node.(*LogicalScan)
	for i, c := range cols {
		nullable := true
		if isTbl && tblScan.Table != nil && i < len(tblScan.Table.Columns) {
			nullable = tblScan.Table.Columns[i].Nullable
		}
		metas[i] = colMeta{
			name:     c.Name,
			typ:      c.Type,
			nullable: nullable,
			enumID:   c.EnumID,
		}
	}
	return metas
}

func planTableAccess(
	scan *LogicalScan,
	filter *LogicalFilter,
	orderBy []ir.SortField,
	pctx physCtx,
) (PhysicalNode, error) {
	var conjuncts []ir.Expr
	if filter != nil {
		conjuncts = splitConjuncts(filter.Predicate)
	}

	upstreamNeed := pctx.scanNeeded[scan]
	candidates, emptyIdx := buildAccessCandidates(scan, conjuncts, orderBy, upstreamNeed, pctx)
	if emptyIdx >= 0 && allErrorFreeExprs(conjuncts) {
		return &PhysicalEmpty{Columns: cloneColumns(scan.Columns)}, nil
	}

	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.score > best.score || (c.score == best.score && c.tieName < best.tieName) {
			best = c
		}
	}

	if len(conjuncts) > 0 && emptyIdx < 0 {
		if unionNode, unionEmpty, ok := tryPlanIndexUnion(scan, conjuncts, orderBy, best.score, pctx); ok {
			if unionEmpty {
				return &PhysicalEmpty{Columns: cloneColumns(scan.Columns)}, nil
			}
			return unionNode, nil
		}
	}

	return materializeAccessCand(scan, best, conjuncts, orderBy), nil
}

func buildAccessCandidates(
	scan *LogicalScan,
	conjuncts []ir.Expr,
	orderBy []ir.SortField,
	upstreamNeed []bool,
	pctx physCtx,
) ([]accessCand, int) {
	tbl := scan.Table
	metas := metasFromColumns(scan.Columns, scan)

	boundsByCol, emptyIdx := buildColumnBounds(conjuncts, metas, pctx.opts.Folder)
	if emptyIdx >= 0 {
		if allErrorFreeExprs(conjuncts) {
			return nil, emptyIdx
		}
		// Keep an unbounded table scan so fallible trailing conjuncts still evaluate.
		return []accessCand{{isTable: true, subsumedConjs: make(map[int]bool)}}, emptyIdx
	}

	var candidates []accessCand

	// Evaluate clustered table scan candidate.
	pkCand := accessCand{
		isTable:       true,
		subsumedConjs: make(map[int]bool),
		tieName:       "",
	}
	if tbl.ClusteredPK && len(tbl.PKColumns) == 1 {
		_, pkIdx, ok := tbl.Column(tbl.PKColumns[0])
		if ok {
			if bs, hasBound := boundsByCol[pkIdx]; hasBound && (bs.lower.IsSet || bs.upper.IsSet) {
				cr := bs.toColumnRange()
				pkCand.pkRange = &cr
				for _, ci := range bs.resolvedSubsumedConjs() {
					pkCand.subsumedConjs[ci] = true
				}
				pkCand.score = scoreRangeCand(true, true, &cr)
			}
			if len(orderBy) > 0 {
				if rev, matched := matchClusteredPKSort(orderBy, pkIdx); matched {
					pkCand.sortMatches = true
					pkCand.reverse = rev
					pkCand.score += 10
					if pkCand.score == 10 {
						// Unbounded clustered PK scan beats unbounded secondary index sort elimination.
						pkCand.score = 50
					}
				}
			}
		}
	}
	candidates = append(candidates, pkCand)

	// Evaluate every IndexDef candidate (simple, composite subfield, and deterministic scalar expr).
	for i := range tbl.Indexes {
		idxDef := &tbl.Indexes[i]
		rKeys, ok := resolveIndexKeys(tbl, scan.Columns, idxDef, pctx.opts.Catalog)
		if !ok || len(rKeys) == 0 {
			continue
		}

		var keyBounds []ColumnRange
		keyStates := make([]*colBoundState, len(rKeys))
		subsumed := make(map[int]bool)
		allStaticExact := len(rKeys) > 0
		staticExactCols := 0
		paramExactCols := 0
		hasRange := false
		exactPrefixLen := 0

		for kPos, rk := range rKeys {
			var bs *colBoundState
			var hasBound bool
			if rk.colIdx >= 0 && len(rk.path) == 0 {
				bs, hasBound = boundsByCol[rk.colIdx]
			} else {
				var exprEmptyIdx int
				bs, exprEmptyIdx = buildExprKeyBound(conjuncts, rk, pctx.opts.Folder)
				if exprEmptyIdx >= 0 && isPureErrorFreeExpr(rk.expr) {
					if allErrorFreeExprs(conjuncts) {
						return nil, exprEmptyIdx
					}
					return []accessCand{{isTable: true, subsumedConjs: make(map[int]bool)}}, exprEmptyIdx
				}
				hasBound = bs != nil
			}
			keyStates[kPos] = bs
			if !hasBound || (!bs.lower.IsSet && !bs.upper.IsSet) {
				allStaticExact = false
				break
			}
			cr := bs.toColumnRange()
			keyBounds = append(keyBounds, cr)
			if !rk.isDynamic {
				for _, ci := range bs.resolvedSubsumedConjs() {
					subsumed[ci] = true
				}
			}
			isCompleteExact := cr.IsExact && cr.Lower.IsSet && cr.Upper.IsSet
			if isCompleteExact && cr.Lower.Expr == nil && cr.Upper.Expr == nil {
				exactPrefixLen++
				staticExactCols++
			} else if isCompleteExact && cr.Lower.Expr != nil && cr.Upper.Expr != nil {
				exactPrefixLen++
				paramExactCols++
				allStaticExact = false
			} else {
				allStaticExact = false
				hasRange = true
				break
			}
		}

		cand := accessCand{
			isTable:       false,
			index:         idxDef,
			keyBounds:     keyBounds,
			subsumedConjs: subsumed,
			tieName:       idxDef.Name,
		}
		if len(keyBounds) > 0 {
			allParamExact := idxDef.Unique && paramExactCols == len(rKeys) && len(keyBounds) == len(rKeys)
			cand.score = scoreIndexCand(
				idxDef.Unique && allStaticExact && len(keyBounds) == len(rKeys),
				allParamExact,
				idxDef.Unique, staticExactCols, paramExactCols, hasRange, keyBounds,
			)
		}
		if len(orderBy) > 0 {
			for kPos := exactPrefixLen; kPos < len(rKeys); kPos++ {
				if keyStates[kPos] != nil {
					continue
				}
				rk := rKeys[kPos]
				if rk.colIdx >= 0 && len(rk.path) == 0 {
					keyStates[kPos] = boundsByCol[rk.colIdx]
				} else {
					keyStates[kPos], _ = buildExprKeyBound(conjuncts, rk, pctx.opts.Folder)
				}
			}
			if rev, matched := matchIndexSort(orderBy, rKeys, exactPrefixLen, keyStates); matched {
				cand.sortMatches = true
				cand.reverse = rev
				cand.score += 10
				if cand.score == 10 {
					// Unbounded index scan solely for Sort elimination.
					cand.score = 40
				}
			}
		}
		covering := candIsCovering(
			tbl, idxDef, scan, upstreamNeed, conjuncts, cand.subsumedConjs, orderBy, cand.sortMatches,
		)
		if cand.score > 0 {
			if covering {
				cand.score += 8
			}
			candidates = append(candidates, cand)
		} else if covering {
			// Unbounded covering scan beats full TableScan while yielding to any bounded or sorted scan.
			narrow := max(1, 7-len(idxDef.Keys)-len(idxDef.Include))
			fixedBonus := 0
			if indexIsFixedWidthCovering(tbl, idxDef) {
				fixedBonus = 1
			}
			cand.score = 8 + narrow + fixedBonus
			candidates = append(candidates, cand)
		}
	}
	candidates = addTrigramAccessCandidates(tbl, conjuncts, pctx.opts.Folder, candidates)
	return candidates, -1
}

func materializeAccessCand(
	scan *LogicalScan,
	best accessCand,
	conjuncts []ir.Expr,
	orderBy []ir.SortField,
) PhysicalNode {
	var root PhysicalNode
	if best.isTable {
		root = &PhysicalTableScan{
			Table:         scan.Table,
			Alias:         scan.Alias,
			Columns:       cloneColumns(scan.Columns),
			ProjectedCols: slices.Clone(scan.ProjectedCols),
			RowKeyRange:   best.pkRange,
			Reverse:       best.reverse,
		}
	} else if best.isTrigram {
		root = &PhysicalTrigramScan{
			Table:         scan.Table,
			TextIndex:     best.textIndex,
			Alias:         scan.Alias,
			Trigrams:      slices.Clone(best.trigrams),
			PatternExpr:   best.triPatternExpr,
			IsRegex:       best.triIsRegex,
			Columns:       cloneColumns(scan.Columns),
			ProjectedCols: slices.Clone(scan.ProjectedCols),
		}
	} else {
		root = &PhysicalIndexScan{
			Table:         scan.Table,
			Index:         best.index,
			Alias:         scan.Alias,
			Columns:       cloneColumns(scan.Columns),
			ProjectedCols: slices.Clone(scan.ProjectedCols),
			KeyBounds:     best.keyBounds,
			Reverse:       best.reverse,
			Unordered:     !best.sortMatches && !best.reverse,
		}
	}

	var residual []ir.Expr
	for i, conj := range conjuncts {
		if !best.subsumedConjs[i] {
			residual = append(residual, conj)
		}
	}
	if len(residual) > 0 {
		root = &PhysicalFilter{
			Input:     root,
			Predicate: joinConjuncts(residual),
		}
	}
	if len(orderBy) > 0 && !best.sortMatches {
		root = &PhysicalSort{
			Input:   root,
			OrderBy: slices.Clone(orderBy),
		}
	}
	return root
}

func tryPlanIndexUnion(
	scan *LogicalScan,
	conjuncts []ir.Expr,
	orderBy []ir.SortField,
	bestSingleScore int,
	pctx physCtx,
) (PhysicalNode, bool, bool) {
	var bestNode PhysicalNode
	bestScore := bestSingleScore
	found := false

	for ci, conj := range conjuncts {
		disjuncts := splitDisjuncts(conj)
		if len(disjuncts) < 2 {
			continue
		}

		var branches []PhysicalNode
		minBranchScore := math.MaxInt
		allBranchesSubsumed := true
		allErrorFree := true
		aborted := false

		for _, d := range disjuncts {
			if !isPureErrorFreeExpr(d) {
				allErrorFree = false
			}
			dConjs := splitConjuncts(d)
			cands, emptyIdx := buildAccessCandidates(scan, dConjs, nil, nil, pctx)
			if emptyIdx >= 0 {
				if allErrorFreeExprs(dConjs) && allErrorFreeExprs(conjuncts) {
					continue
				}
				aborted = true
				break
			}
			bestBr := cands[0]
			for _, c := range cands[1:] {
				if c.score > bestBr.score || (c.score == bestBr.score && c.tieName < bestBr.tieName) {
					bestBr = c
				}
			}
			isBoundedPK := bestBr.isTable && bestBr.pkRange != nil
			isBoundedIdx := !bestBr.isTable && len(bestBr.keyBounds) > 0
			isBoundedTri := bestBr.isTrigram
			if !isBoundedPK && !isBoundedIdx && !isBoundedTri {
				aborted = true
				break
			}
			if len(bestBr.subsumedConjs) < len(dConjs) || !allErrorFreeExprs(dConjs) {
				allBranchesSubsumed = false
			}

			var brNode PhysicalNode
			if bestBr.isTable {
				brNode = &PhysicalTableScan{
					Table:         scan.Table,
					Alias:         scan.Alias,
					Columns:       cloneColumns(scan.Columns),
					ProjectedCols: slices.Clone(scan.ProjectedCols),
					RowKeyRange:   bestBr.pkRange,
				}
			} else if bestBr.isTrigram {
				brNode = &PhysicalTrigramScan{
					Table:         scan.Table,
					TextIndex:     bestBr.textIndex,
					Alias:         scan.Alias,
					Trigrams:      slices.Clone(bestBr.trigrams),
					PatternExpr:   bestBr.triPatternExpr,
					IsRegex:       bestBr.triIsRegex,
					Columns:       cloneColumns(scan.Columns),
					ProjectedCols: slices.Clone(scan.ProjectedCols),
				}
			} else {
				brNode = &PhysicalIndexScan{
					Table:         scan.Table,
					Index:         bestBr.index,
					Alias:         scan.Alias,
					Columns:       cloneColumns(scan.Columns),
					ProjectedCols: slices.Clone(scan.ProjectedCols),
					KeyBounds:     bestBr.keyBounds,
				}
			}

			dup := false
			for _, existing := range branches {
				if sameBranchScan(brNode, existing) {
					dup = true
					break
				}
			}
			if !dup {
				branches = append(branches, brNode)
			}
			if bestBr.score < minBranchScore {
				minBranchScore = bestBr.score
			}
		}

		if aborted {
			continue
		}
		if len(branches) == 0 {
			if allErrorFreeExprs(conjuncts) {
				return nil, true, true
			}
			continue
		}

		var unionScore int
		var core PhysicalNode
		if len(branches) == 1 {
			unionScore = minBranchScore
			core = branches[0]
		} else {
			unionScore = minBranchScore - 10
			core = &PhysicalIndexUnion{
				Table:         scan.Table,
				Alias:         scan.Alias,
				Branches:      branches,
				Columns:       cloneColumns(scan.Columns),
				ProjectedCols: slices.Clone(scan.ProjectedCols),
			}
		}
		if unionScore <= bestScore {
			continue
		}

		var residual []ir.Expr
		for j, other := range conjuncts {
			if j == ci {
				if !allBranchesSubsumed || !allErrorFree {
					residual = append(residual, other)
				}
				continue
			}
			residual = append(residual, other)
		}
		root := core
		if len(residual) > 0 {
			root = &PhysicalFilter{
				Input:     root,
				Predicate: joinConjuncts(residual),
			}
		}
		if len(orderBy) > 0 {
			root = &PhysicalSort{
				Input:   root,
				OrderBy: slices.Clone(orderBy),
			}
		}
		bestScore = unionScore
		bestNode = root
		found = true
	}
	return bestNode, false, found
}

func sameBranchScan(a, b PhysicalNode) bool {
	switch ax := a.(type) {
	case *PhysicalTrigramScan:
		bx, ok := b.(*PhysicalTrigramScan)
		if !ok || ax.TextIndex == nil || bx.TextIndex == nil {
			return false
		}
		if ax.TextIndex.Name != bx.TextIndex.Name || ax.IsRegex != bx.IsRegex {
			return false
		}
		if len(ax.Trigrams) > 0 || len(bx.Trigrams) > 0 {
			return slices.Equal(ax.Trigrams, bx.Trigrams)
		}
		return exprEqual(ax.PatternExpr, bx.PatternExpr)
	case *PhysicalTableScan:
		bx, ok := b.(*PhysicalTableScan)
		if !ok || ax.Reverse != bx.Reverse {
			return false
		}
		if ax.Table != bx.Table {
			return false
		}
		return sameColumnRangePtr(ax.RowKeyRange, bx.RowKeyRange)
	case *PhysicalIndexScan:
		bx, ok := b.(*PhysicalIndexScan)
		if !ok || ax.Reverse != bx.Reverse || ax.Table != bx.Table || ax.Index != bx.Index {
			return false
		}
		if len(ax.KeyBounds) != len(bx.KeyBounds) {
			return false
		}
		for i := range ax.KeyBounds {
			if !sameColumnRange(ax.KeyBounds[i], bx.KeyBounds[i]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func sameColumnRangePtr(a, b *ColumnRange) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameColumnRange(*a, *b)
}

func sameColumnRange(a, b ColumnRange) bool {
	return a.ColumnIdx == b.ColumnIdx &&
		a.Type == b.Type &&
		a.IsExact == b.IsExact &&
		sameBoundEndpoint(a.Lower, b.Lower) &&
		sameBoundEndpoint(a.Upper, b.Upper)
}

func sameBoundEndpoint(a, b BoundEndpoint) bool {
	if a.IsSet != b.IsSet {
		return false
	}
	if !a.IsSet {
		return true
	}
	if a.Inclusive != b.Inclusive {
		return false
	}
	if a.Expr != nil || b.Expr != nil {
		return exprEqual(a.Expr, b.Expr)
	}
	if a.Value.Type() != b.Value.Type() {
		return false
	}
	c, err := valcmp.CompareOrder(a.Value, b.Value, valcmp.OrderOptions{})
	return err == nil && c == 0
}

func scoreRangeCand(isClusteredPK, isPK bool, cr *ColumnRange) int {
	if cr == nil {
		return 0
	}
	isStatic := cr.Lower.Expr == nil && cr.Upper.Expr == nil
	if cr.IsExact && cr.Lower.IsSet && cr.Upper.IsSet {
		if isClusteredPK && isStatic {
			return 1000
		}
		if isClusteredPK && cr.Lower.Expr != nil && cr.Upper.Expr != nil {
			return 800
		}
		if isPK && cr.Lower.Expr != nil && cr.Upper.Expr != nil {
			return 400
		}
	}
	bothBounded := cr.Lower.IsSet && cr.Upper.IsSet
	base := 150
	if isClusteredPK {
		base = 200
	}
	if !isStatic {
		base = 100
		if isClusteredPK {
			base = 120
		}
	}
	if bothBounded {
		base += 50
	}
	return base
}

func scoreIndexCand(
	fullUniqueStaticExact, fullUniqueParamExact, isUnique bool,
	staticExact, paramExact int,
	hasRange bool,
	bounds []ColumnRange,
) int {
	if fullUniqueStaticExact {
		return 900
	}
	if fullUniqueParamExact {
		return 700
	}
	if staticExact > 0 {
		score := 500 + 100*staticExact + 50*paramExact
		if hasRange {
			score += 25
		}
		if isUnique {
			score += 5
		}
		return score
	}
	if paramExact > 0 {
		score := 300 + 50*paramExact
		if hasRange {
			score += 25
		}
		if isUnique {
			score += 5
		}
		return score
	}
	if len(bounds) == 1 {
		b := bounds[0]
		isStatic := b.Lower.Expr == nil && b.Upper.Expr == nil
		score := 150
		if !isStatic {
			score = 100
		}
		if b.Lower.IsSet && b.Upper.IsSet {
			score += 50
		}
		if isUnique {
			score += 5
		}
		return score
	}
	return 0
}

func resolveSimpleIndexKeys(tbl *catalog.TableDef, idx *catalog.IndexDef) ([]int, bool) {
	out := make([]int, len(idx.Keys))
	for i, k := range idx.Keys {
		if k.Expr != nil || k.ExprText != "" || len(k.Segments) > 1 {
			return nil, false
		}
		name := k.ColumnName
		if len(k.Segments) == 1 {
			name = k.Segments[0]
		}
		_, colIdx, ok := tbl.Column(name)
		if !ok {
			return nil, false
		}
		out[i] = colIdx
	}
	return out, true
}

func resolveIndexKeys(
	tbl *catalog.TableDef,
	scanCols []ir.Column,
	idx *catalog.IndexDef,
	cat *catalog.Catalog,
) ([]resolvedIndexKey, bool) {
	out := make([]resolvedIndexKey, len(idx.Keys))
	for i, k := range idx.Keys {
		if k.Expr != nil {
			typ, _, enumID, _ := exprTypeIdentity(k.Expr, scanCols)
			isDynamic := typ == ir.TypeUnknown
			var recType record.Type
			if !isDynamic {
				var ok bool
				recType, ok = prqlTypeToRecordType(typ)
				if !ok || !recType.KeyOrderable() {
					return nil, false
				}
			}
			name := k.ExprText
			if name == "" {
				name = formatExprSafe(k.Expr)
			}
			out[i] = resolvedIndexKey{
				name:      name,
				expr:      k.Expr,
				colIdx:    -1,
				recType:   recType,
				enumID:    enumID,
				nullable:  true,
				isDynamic: isDynamic,
			}
			continue
		}
		if k.ExprText != "" {
			return nil, false
		}
		segs := k.Segments
		if len(segs) == 0 && k.ColumnName != "" {
			if _, _, ok := tbl.Column(k.ColumnName); ok {
				segs = []string{k.ColumnName}
			} else if strings.Contains(k.ColumnName, ".") {
				segs = strings.Split(k.ColumnName, ".")
			} else {
				segs = []string{k.ColumnName}
			}
		}
		if len(segs) == 0 {
			return nil, false
		}
		colDef, colIdx, ok := tbl.Column(segs[0])
		if !ok {
			return nil, false
		}
		if len(segs) == 1 {
			recType, ok := prqlTypeToRecordType(colDef.Type)
			if !ok || !recType.KeyOrderable() {
				return nil, false
			}
			out[i] = resolvedIndexKey{
				name:     colDef.Name,
				expr:     &ir.ColumnRef{Index: colIdx, Type: colDef.Type, EnumID: colDef.EnumID},
				colIdx:   colIdx,
				recType:  recType,
				enumID:   colDef.EnumID,
				nullable: colDef.Nullable,
			}
			continue
		}

		// Composite subfield path (e.g. location.zip).
		var fields []ir.Column
		if colIdx >= 0 && colIdx < len(scanCols) && len(scanCols[colIdx].Fields) > 0 {
			fields = scanCols[colIdx].Fields
		} else if cat != nil && colDef.TypeName != "" {
			if cf, ok := cat.Composite(colDef.TypeName); ok {
				fields = cf
			}
		}
		fieldPath, leafType, leafEnumID, ok := resolveCompositeKeyPath(fields, segs[1:])
		if !ok {
			return nil, false
		}
		recType, ok := prqlTypeToRecordType(leafType)
		if !ok || !recType.KeyOrderable() {
			return nil, false
		}
		out[i] = resolvedIndexKey{
			name:     strings.Join(segs, "."),
			expr:     &ir.ColumnRef{Index: colIdx, Path: fieldPath, Type: leafType, EnumID: leafEnumID},
			colIdx:   colIdx,
			path:     fieldPath,
			recType:  recType,
			enumID:   leafEnumID,
			nullable: true,
		}
	}
	return out, true
}

func resolveCompositeKeyPath(fields []ir.Column, rest []string) ([]int, ir.Type, int, bool) {
	if len(rest) == 0 {
		return nil, ir.TypeUnknown, 0, false
	}
	path := make([]int, 0, len(rest))
	curFields := fields
	var leafType ir.Type
	var leafEnumID int
	for i, seg := range rest {
		found := false
		for fi, f := range curFields {
			if strings.EqualFold(f.Name, seg) {
				fid := f.FieldID
				if fid == 0 {
					fid = fi + 1
				}
				path = append(path, fid)
				leafType = f.Type
				leafEnumID = f.EnumID
				curFields = f.Fields
				found = true
				break
			}
		}
		if !found {
			return nil, ir.TypeUnknown, 0, false
		}
		if i == len(rest)-1 {
			return path, leafType, leafEnumID, true
		}
	}
	return nil, ir.TypeUnknown, 0, false
}

func matchClusteredPKSort(orderBy []ir.SortField, pkIdx int) (reverse, matched bool) {
	if len(orderBy) != 1 {
		return false, false
	}
	ref, ok := orderBy[0].Expr.(*ir.ColumnRef)
	if !ok || len(ref.Path) > 0 || ref.Index != pkIdx {
		return false, false
	}
	return orderBy[0].Desc, true
}

func matchIndexSort(
	orderBy []ir.SortField,
	keys []resolvedIndexKey,
	exactPrefixLen int,
	keyStates []*colBoundState,
) (reverse, matched bool) {
	if len(orderBy) == 0 {
		return false, false
	}

	isExactKey := func(e ir.Expr) bool {
		for i := 0; i < exactPrefixLen && i < len(keys); i++ {
			if exprEqual(e, keys[i].expr) {
				return true
			}
		}
		return false
	}

	// Collect non-exact sort keys in order; skip leading exact-bound keys.
	var dirSet bool
	var wantDesc bool
	nextKeyPos := exactPrefixLen
	for _, sf := range orderBy {
		if isExactKey(sf.Expr) {
			continue
		}
		if nextKeyPos >= len(keys) || !exprEqual(sf.Expr, keys[nextKeyPos].expr) {
			return false, false
		}
		if keys[nextKeyPos].isDynamic {
			return false, false
		}
		if !dirSet {
			dirSet = true
			wantDesc = sf.Desc
		} else if sf.Desc != wantDesc {
			return false, false
		}
		if wantDesc && keys[nextKeyPos].nullable {
			// Reverse index scan places NULLs first if index is NullsFirst=false,
			// so only eliminate DESC sort on nullable columns if bounded non-null.
			var bs *colBoundState
			if nextKeyPos < len(keyStates) {
				bs = keyStates[nextKeyPos]
			}
			if bs == nil || (!bs.lower.IsSet && !bs.upper.IsSet) {
				return false, false
			}
		}
		nextKeyPos++
	}
	return wantDesc, true
}
