package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func optimizeLogical(node LogicalNode, opts OptimizeOptions) (LogicalNode, error) {
	folded, err := foldAndSimplify(node, opts)
	if err != nil {
		return nil, err
	}
	pushed := pushDownOperators(folded)
	propagated := propagateEmpty(pushed)
	return reorderInnerJoins(propagated, opts.Stats), nil
}

func foldAndSimplify(node LogicalNode, opts OptimizeOptions) (LogicalNode, error) {
	if node == nil {
		return nil, nil
	}
	switch n := node.(type) {
	case *LogicalScan, *LogicalVirtualScan, *LogicalEmpty:
		return n, nil
	case *LogicalFTSSearch:
		foldedQ, err := foldExpr(n.Query, opts.Folder, 0)
		if err != nil {
			return nil, err
		}
		cp := *n
		cp.Query = foldedQ
		return &cp, nil
	case *LogicalValues:
		rows := make([][]prql.Expr, len(n.Rows))
		for r, row := range n.Rows {
			newRow := make([]prql.Expr, len(row))
			for c, e := range row {
				fe, err := foldExpr(e, opts.Folder, 0)
				if err != nil {
					return nil, err
				}
				newRow[c] = fe
			}
			rows[r] = newRow
		}
		cp := *n
		cp.Rows = rows
		return &cp, nil
	case *LogicalFilter:
		in, err := foldAndSimplify(n.Input, opts)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
		}
		foldedPred, err := foldExpr(n.Predicate, opts.Folder, 0)
		if err != nil {
			return nil, err
		}
		conjuncts := splitConjuncts(foldedPred)
		kept := make([]prql.Expr, 0, len(conjuncts))
		for _, c := range conjuncts {
			b, isBool, isNull := evalBoolConst(c)
			if isNull || (isBool && !b) {
				if allErrorFreeExprs(kept) {
					return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
				}
				kept = append(kept, c)
				continue
			}
			if isBool && b {
				continue
			}
			if simplified, drop, empty := simplifyFilterAtom(c, in); empty {
				if allErrorFreeExprs(kept) {
					return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
				}
				kept = append(kept, simplified)
			} else if drop {
				continue
			} else {
				kept = append(kept, simplified)
			}
		}
		if len(kept) == 0 {
			return in, nil
		}
		return &LogicalFilter{
			Input:     in,
			Predicate: joinConjuncts(kept),
		}, nil
	case *LogicalProject:
		in, err := foldAndSimplify(n.Input, opts)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Columns)}, nil
		}
		exprs := make([]prql.Expr, len(n.Exprs))
		for i, e := range n.Exprs {
			fe, err := foldExpr(e, opts.Folder, 0)
			if err != nil {
				return nil, err
			}
			exprs[i] = fe
		}
		cp := *n
		cp.Input = in
		cp.Exprs = exprs
		return &cp, nil
	case *LogicalSort:
		in, err := foldAndSimplify(n.Input, opts)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
		}
		cp := *n
		cp.Input = in
		return &cp, nil
	case *LogicalLimit:
		in, err := foldAndSimplify(n.Input, opts)
		if err != nil {
			return nil, err
		}
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
		}
		if n.HasLimit && n.Limit == 0 && n.StartExpr == nil && n.EndExpr == nil {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
		}
		cp := *n
		cp.Input = in
		return &cp, nil
	case *LogicalJoin:
		return foldJoin(n, opts)
	case *LogicalAggregate:
		return foldAggregate(n, opts)
	case *LogicalWindow:
		return foldWindow(n, opts)
	case *LogicalSetOp:
		return foldSetOp(n, opts)
	default:
		return node, nil
	}
}

func simplifyFilterAtom(e prql.Expr, input LogicalNode) (out prql.Expr, drop, empty bool) {
	if isNull, ok := e.(*prql.IsNull); ok {
		if ref, ok := isNull.Expr.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
			if nullable, known := columnNullability(input, ref.Index); known && !nullable {
				if isNull.Not {
					return e, true, false
				}
				return e, false, true
			}
		}
	}
	if bin, ok := e.(*prql.Binary); ok {
		if (isNullLiteralExpr(bin.Left) || isNullLiteralExpr(bin.Right)) &&
			isPureErrorFreeExpr(bin.Left) && isPureErrorFreeExpr(bin.Right) {
			switch bin.Op {
			case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
				return e, false, true
			}
		}
	}
	return e, false, false
}

func isNullLiteralExpr(e prql.Expr) bool {
	lit, ok := e.(*prql.Literal)
	return ok && (lit.Type == prql.TypeNull || lit.Value == nil)
}

func columnNullability(node LogicalNode, colIdx int) (nullable, known bool) {
	switch n := node.(type) {
	case *LogicalScan:
		if n.Table != nil && colIdx >= 0 && colIdx < len(n.Table.Columns) {
			return n.Table.Columns[colIdx].Nullable, true
		}
	case *LogicalValues:
		if colIdx >= 0 && colIdx < len(n.Columns) {
			return valuesColNullability(n.Rows, colIdx)
		}
	case *LogicalProject:
		if colIdx >= 0 && colIdx < len(n.Exprs) {
			if ref, ok := n.Exprs[colIdx].(*prql.ColumnRef); ok && len(ref.Path) == 0 {
				return columnNullability(n.Input, ref.Index)
			}
		}
	case *LogicalFilter:
		return columnNullability(n.Input, colIdx)
	case *LogicalSort:
		return columnNullability(n.Input, colIdx)
	case *LogicalLimit:
		return columnNullability(n.Input, colIdx)
	case *LogicalJoin:
		return joinColNullability(n, colIdx)
	case *LogicalWindow:
		if colIdx >= 0 && colIdx < len(n.Outputs) && n.Outputs[colIdx].InputCol >= 0 {
			return columnNullability(n.Child, n.Outputs[colIdx].InputCol)
		}
	case *LogicalSetOp:
		if colIdx >= 0 && colIdx < len(n.Columns) {
			lIdx, rIdx := n.LeftMap[colIdx], n.RightMap[colIdx]
			if lIdx < 0 || rIdx < 0 {
				return true, true
			}
			ln, lk := columnNullability(n.Left, lIdx)
			rn, rk := columnNullability(n.Right, rIdx)
			if lk && rk && !ln && !rn {
				return false, true
			}
		}
	}
	return true, false
}

func pushDownOperators(node LogicalNode) LogicalNode {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *LogicalFilter:
		in := pushDownOperators(n.Input)
		return pushFilterDown(n.Predicate, in)
	case *LogicalProject:
		in := pushDownOperators(n.Input)
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalSort:
		in := pushDownOperators(n.Input)
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalLimit:
		in := pushDownOperators(n.Input)
		return pushLimitDown(n, in)
	case *LogicalJoin:
		return pushFilterIntoJoin(nil, n)
	case *LogicalAggregate:
		in := pushDownOperators(n.Child)
		cp := *n
		cp.Child = in
		return &cp
	case *LogicalWindow:
		in := pushDownOperators(n.Child)
		cp := *n
		cp.Child = in
		return &cp
	case *LogicalSetOp:
		l := pushDownOperators(n.Left)
		r := pushDownOperators(n.Right)
		cp := *n
		cp.Left = l
		cp.Right = r
		return &cp
	default:
		return n
	}
}

func pushFilterDown(pred prql.Expr, input LogicalNode) LogicalNode {
	if pred == nil {
		return input
	}
	switch in := input.(type) {
	case *LogicalEmpty:
		return in
	case *LogicalSort:
		pushed := pushFilterDown(pred, in.Input)
		cp := *in
		cp.Input = pushed
		return &cp
	case *LogicalFilter:
		merged := append(splitConjuncts(in.Predicate), splitConjuncts(pred)...)
		return pushFilterDown(joinConjuncts(merged), in.Input)
	case *LogicalProject:
		conjuncts := splitConjuncts(pred)
		var pushable, stay []prql.Expr
		for _, c := range conjuncts {
			if rewritten, ok := rewriteExprThroughProject(c, in.Exprs); ok {
				if len(stay) == 0 || (isPureErrorFreeExpr(c) && isPureErrorFreeExpr(rewritten)) {
					pushable = append(pushable, rewritten)
					continue
				}
			}
			stay = append(stay, c)
		}
		child := in.Input
		if len(pushable) > 0 {
			child = pushFilterDown(joinConjuncts(pushable), child)
		}
		proj := *in
		proj.Input = child
		if len(stay) == 0 {
			return &proj
		}
		return &LogicalFilter{
			Input:     &proj,
			Predicate: joinConjuncts(stay),
		}
	case *LogicalJoin:
		return pushFilterIntoJoin(splitConjuncts(pred), in)
	case *LogicalAggregate:
		return pushFilterIntoAggregate(pred, in)
	case *LogicalWindow:
		return pushFilterIntoWindow(pred, in)
	case *LogicalSetOp:
		return pushFilterIntoSetOp(pred, in)
	default:
		return &LogicalFilter{
			Input:     input,
			Predicate: pred,
		}
	}
}

func pushLimitDown(lim *LogicalLimit, input LogicalNode) LogicalNode {
	switch in := input.(type) {
	case *LogicalEmpty:
		return in
	case *LogicalLimit:
		if composed, ok := composeLimits(in, lim); ok {
			return composed
		}
	case *LogicalProject:
		// Project is 1-to-1 per row: pushing Limit below Project enables Limit+Sort -> TopN
		// and avoids computing projections on rows discarded by Offset/Limit.
		pushed := pushLimitDown(lim, in.Input)
		cp := *in
		cp.Input = pushed
		return &cp
	}
	cp := *lim
	cp.Input = input
	return &cp
}

func composeLimits(inner, outer *LogicalLimit) (LogicalNode, bool) {
	if inner.StartExpr != nil || inner.EndExpr != nil || outer.StartExpr != nil || outer.EndExpr != nil {
		return nil, false
	}
	if inner.Offset > math.MaxInt64-outer.Offset {
		return nil, false
	}
	newOff := inner.Offset + outer.Offset
	if !inner.HasLimit {
		return &LogicalLimit{
			Input:    inner.Input,
			Offset:   newOff,
			Limit:    outer.Limit,
			HasLimit: outer.HasLimit,
		}, true
	}
	if inner.Limit <= outer.Offset {
		return &LogicalEmpty{Columns: cloneColumns(inner.Schema())}, true
	}
	rem := inner.Limit - outer.Offset
	newLim := rem
	if outer.HasLimit && outer.Limit < rem {
		newLim = outer.Limit
	}
	if newLim <= 0 {
		return &LogicalEmpty{Columns: cloneColumns(inner.Schema())}, true
	}
	return &LogicalLimit{
		Input:    inner.Input,
		Offset:   newOff,
		Limit:    newLim,
		HasLimit: true,
	}, true
}

func propagateEmpty(node LogicalNode) LogicalNode {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *LogicalFilter:
		in := propagateEmpty(n.Input)
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}
		}
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalProject:
		in := propagateEmpty(n.Input)
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Columns)}
		}
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalSort:
		in := propagateEmpty(n.Input)
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}
		}
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalLimit:
		in := propagateEmpty(n.Input)
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}
		}
		if n.HasLimit && n.Limit == 0 && n.StartExpr == nil && n.EndExpr == nil {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}
		}
		cp := *n
		cp.Input = in
		return &cp
	case *LogicalJoin:
		return propagateEmptyJoin(n)
	case *LogicalAggregate:
		in := propagateEmpty(n.Child)
		if _, ok := in.(*LogicalEmpty); ok && len(n.GroupKeys) >= 1 {
			return &LogicalEmpty{Columns: cloneColumns(n.OutputCols)}
		}
		cp := *n
		cp.Child = in
		return &cp
	case *LogicalWindow:
		in := propagateEmpty(n.Child)
		if _, ok := in.(*LogicalEmpty); ok {
			return &LogicalEmpty{Columns: cloneColumns(n.OutputCols)}
		}
		cp := *n
		cp.Child = in
		return &cp
	case *LogicalSetOp:
		return propagateEmptySetOp(n)
	default:
		return n
	}
}

// ---------------------------------------------------------------------------
// Access path selection, range bound narrowing, Sort elimination & TopN fusion
// ---------------------------------------------------------------------------

type predComparison struct {
	conjIdx    int
	colIdx     int
	op         valcmp.CompareOp
	rhs        prql.Expr
	rhsVal     record.Value
	hasVal     bool
	isParam    bool
	subsumable bool
	groupParts int
	enumID     int
}

type resolvedIndexKey struct {
	name      string
	expr      prql.Expr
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
	triPatternExpr prql.Expr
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
	typ      prql.Type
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
	origOrder []prql.SortField,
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

func mapSortThroughProject(fields []prql.SortField, proj *LogicalProject) ([]prql.SortField, bool) {
	out := make([]prql.SortField, len(fields))
	for i, f := range fields {
		rewritten, ok := rewriteExprThroughProject(f.Expr, proj.Exprs)
		if !ok {
			return nil, false
		}
		out[i] = prql.SortField{Expr: rewritten, Desc: f.Desc}
	}
	return out, true
}

func planFilterStack(f *LogicalFilter, orderBy []prql.SortField, pctx physCtx) (PhysicalNode, error) {
	switch in := f.Input.(type) {
	case *LogicalScan:
		return planTableAccess(in, f, orderBy, pctx)
	case *LogicalVirtualScan, *LogicalValues:
		metas := metasFromColumns(in.Schema(), in)
		conjuncts := splitConjuncts(f.Predicate)
		_, emptyIdx := buildColumnBounds(conjuncts, metas, pctx.opts.Folder)
		if emptyIdx >= 0 && allErrorFreeExprs(conjuncts[:emptyIdx+1]) {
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

func metasFromColumns(cols []prql.Column, node LogicalNode) []colMeta {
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
	orderBy []prql.SortField,
	pctx physCtx,
) (PhysicalNode, error) {
	var conjuncts []prql.Expr
	if filter != nil {
		conjuncts = splitConjuncts(filter.Predicate)
	}

	upstreamNeed := pctx.scanNeeded[scan]
	candidates, emptyIdx := buildAccessCandidates(scan, conjuncts, orderBy, upstreamNeed, pctx)
	if emptyIdx >= 0 && allErrorFreeExprs(conjuncts[:emptyIdx+1]) {
		return &PhysicalEmpty{Columns: cloneColumns(scan.Columns)}, nil
	}

	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.score > best.score || (c.score == best.score && c.tieName < best.tieName) {
			best = c
		}
	}

	if len(conjuncts) > 0 {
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
	conjuncts []prql.Expr,
	orderBy []prql.SortField,
	upstreamNeed []bool,
	pctx physCtx,
) ([]accessCand, int) {
	tbl := scan.Table
	metas := metasFromColumns(scan.Columns, scan)

	boundsByCol, emptyIdx := buildColumnBounds(conjuncts, metas, pctx.opts.Folder)
	if emptyIdx >= 0 && allErrorFreeExprs(conjuncts[:emptyIdx+1]) {
		return nil, emptyIdx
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
				if exprEmptyIdx >= 0 && allErrorFreeExprs(conjuncts[:exprEmptyIdx+1]) && isPureErrorFreeExpr(rk.expr) {
					return nil, exprEmptyIdx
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
	conjuncts []prql.Expr,
	orderBy []prql.SortField,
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

	var residual []prql.Expr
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
	conjuncts []prql.Expr,
	orderBy []prql.SortField,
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
				if allErrorFreeExprs(dConjs) {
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
			if allErrorFreeExprs(conjuncts[:ci+1]) {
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

		var residual []prql.Expr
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
	scanCols []prql.Column,
	idx *catalog.IndexDef,
	cat *catalog.Catalog,
) ([]resolvedIndexKey, bool) {
	out := make([]resolvedIndexKey, len(idx.Keys))
	for i, k := range idx.Keys {
		if k.Expr != nil {
			typ, _, enumID, _ := exprTypeIdentity(k.Expr, scanCols)
			isDynamic := typ == prql.TypeUnknown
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
				expr:     &prql.ColumnRef{Index: colIdx, Type: colDef.Type, EnumID: colDef.EnumID},
				colIdx:   colIdx,
				recType:  recType,
				enumID:   colDef.EnumID,
				nullable: colDef.Nullable,
			}
			continue
		}

		// Composite subfield path (e.g. location.zip).
		var fields []prql.Column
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
			expr:     &prql.ColumnRef{Index: colIdx, Path: fieldPath, Type: leafType, EnumID: leafEnumID},
			colIdx:   colIdx,
			path:     fieldPath,
			recType:  recType,
			enumID:   leafEnumID,
			nullable: true,
		}
	}
	return out, true
}

func resolveCompositeKeyPath(fields []prql.Column, rest []string) ([]int, prql.Type, int, bool) {
	if len(rest) == 0 {
		return nil, prql.TypeUnknown, 0, false
	}
	path := make([]int, 0, len(rest))
	curFields := fields
	var leafType prql.Type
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
			return nil, prql.TypeUnknown, 0, false
		}
		if i == len(rest)-1 {
			return path, leafType, leafEnumID, true
		}
	}
	return nil, prql.TypeUnknown, 0, false
}

func matchClusteredPKSort(orderBy []prql.SortField, pkIdx int) (reverse, matched bool) {
	if len(orderBy) != 1 {
		return false, false
	}
	ref, ok := orderBy[0].Expr.(*prql.ColumnRef)
	if !ok || len(ref.Path) > 0 || ref.Index != pkIdx {
		return false, false
	}
	return orderBy[0].Desc, true
}

func matchIndexSort(
	orderBy []prql.SortField,
	keys []resolvedIndexKey,
	exactPrefixLen int,
	keyStates []*colBoundState,
) (reverse, matched bool) {
	if len(orderBy) == 0 {
		return false, false
	}

	isExactKey := func(e prql.Expr) bool {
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

func buildExprKeyBound(
	conjuncts []prql.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
) (*colBoundState, int) {
	bs := &colBoundState{
		colIdx:            key.colIdx,
		colName:           key.name,
		recType:           key.recType,
		nullable:          key.nullable,
		isDynamic:         key.isDynamic,
		lowerParamConjIdx: -1,
		upperParamConjIdx: -1,
		appliedParts:      make(map[int]int),
		requiredParts:     make(map[int]int),
	}
	for ci, conj := range conjuncts {
		atoms := extractComparisonsForKey(ci, conj, key, folder)
		for _, atom := range atoms {
			if key.isDynamic {
				if atom.op == valcmp.OpNeq {
					if atom.hasVal && atom.rhsVal.IsNull() {
						bs.empty = true
					}
					continue
				}
				if atom.isParam {
					if p, ok := atom.rhs.(*prql.Param); ok && p.Type != prql.TypeUnknown {
						if pt, ok := prqlTypeToRecordType(p.Type); ok && pt.KeyOrderable() {
							if bs.recType == record.TypeNull {
								bs.recType = pt
							} else if !boundFamilyMatch(bs.recType, pt) {
								continue
							} else if bs.recType != pt {
								bs.recType = record.TypeFloat
							}
						}
					}
					atom.subsumable = false
				} else if atom.hasVal {
					if atom.rhsVal.IsNull() {
						bs.empty = true
						return nil, ci
					}
					vt := atom.rhsVal.Type()
					if !vt.KeyOrderable() {
						continue
					}
					if bs.recType == record.TypeNull {
						bs.recType = vt
					} else if !boundFamilyMatch(bs.recType, vt) {
						continue
					} else if bs.recType != vt {
						bs.recType = record.TypeFloat
					}
					atom.subsumable = false
				}
			}
			if atom.conjIdx >= 0 && atom.groupParts > 0 {
				bs.requiredParts[atom.conjIdx] = atom.groupParts
			}
			applyComparisonToBound(bs, atom)
			if bs.empty {
				return nil, ci
			}
		}
	}
	if !bs.lower.IsSet && !bs.upper.IsSet {
		return nil, -1
	}
	return bs, -1
}

func extractComparisonsForKey(
	conjIdx int,
	e prql.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
) []predComparison {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *prql.Binary:
		op, isCmp := tokenToCompareOp(ex.Op)
		if !isCmp {
			return nil
		}
		return makeKeyComparisonPair(conjIdx, op, ex.Left, ex.Right, key, folder, 1)
	case *prql.Call:
		if tok, ok := stdBinaryOpMap[ex.Func]; ok && len(ex.Args) == 2 {
			if op, isCmp := tokenToCompareOp(tok); isCmp {
				return makeKeyComparisonPair(conjIdx, op, ex.Args[0].Value, ex.Args[1].Value, key, folder, 1)
			}
		}
		if ex.Func == "std.text.starts_with" && len(ex.Args) == 2 &&
			!key.isDynamic && key.recType == record.TypeText &&
			exprEqual(ex.Args[1].Value, key.expr) {
			return extractStartsWithAtoms(conjIdx, key.colIdx, ex.Args[0].Value, folder, true)
		}
		if ex.Func == "std.in" && len(ex.Args) == 2 {
			if rng, ok := ex.Args[0].Value.(*prql.Range); ok && exprEqual(ex.Args[1].Value, key.expr) {
				var parts []predComparison
				reqParts := 0
				if rng.Start != nil {
					reqParts++
					if cmp, ok := buildKeySingleComparison(conjIdx, valcmp.OpGte, rng.Start, key, folder, 0); ok {
						parts = append(parts, cmp)
					}
				}
				if rng.End != nil {
					reqParts++
					if cmp, ok := buildKeySingleComparison(conjIdx, valcmp.OpLte, rng.End, key, folder, 0); ok {
						parts = append(parts, cmp)
					}
				}
				allStatic := reqParts > 0 && len(parts) == reqParts
				for _, p := range parts {
					if p.isParam || !p.hasVal {
						allStatic = false
						break
					}
				}
				for i := range parts {
					parts[i].groupParts = reqParts
					parts[i].subsumable = allStatic && !key.isDynamic
				}
				return parts
			}
		}
	}
	return nil
}

func makeKeyComparisonPair(
	conjIdx int,
	op valcmp.CompareOp,
	left, right prql.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
	groupParts int,
) []predComparison {
	if exprEqual(left, key.expr) {
		if cmp, ok := buildKeySingleComparison(conjIdx, op, right, key, folder, groupParts); ok {
			return []predComparison{cmp}
		}
	}
	if exprEqual(right, key.expr) {
		if cmp, ok := buildKeySingleComparison(conjIdx, flipCompareOp(op), left, key, folder, groupParts); ok {
			return []predComparison{cmp}
		}
	}
	return nil
}

func buildKeySingleComparison(
	conjIdx int,
	op valcmp.CompareOp,
	rhs prql.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
	groupParts int,
) (predComparison, bool) {
	if _, isParam := rhs.(*prql.Param); isParam {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     key.colIdx,
			op:         op,
			rhs:        rhs,
			isParam:    true,
			subsumable: false,
			groupParts: groupParts,
			enumID:     key.enumID,
		}, true
	}
	if val, ok, err := exprToRecordValue(rhs, folder); err == nil && ok {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     key.colIdx,
			op:         op,
			rhs:        rhs,
			rhsVal:     val,
			hasVal:     true,
			subsumable: !key.isDynamic,
			groupParts: groupParts,
			enumID:     key.enumID,
		}, true
	}
	return predComparison{}, false
}

func buildColumnBounds(
	conjuncts []prql.Expr,
	metas []colMeta,
	folder ConstantFolder,
) (map[int]*colBoundState, int) {
	bounds := make(map[int]*colBoundState)
	for ci, conj := range conjuncts {
		atoms := extractComparisons(ci, conj, metas, folder)
		for _, atom := range atoms {
			if atom.colIdx < 0 || atom.colIdx >= len(metas) {
				continue
			}
			recType, ok := prqlTypeToRecordType(metas[atom.colIdx].typ)
			if !ok || !recType.KeyOrderable() {
				continue
			}
			bs := bounds[atom.colIdx]
			if bs == nil {
				bs = &colBoundState{
					colIdx:            atom.colIdx,
					colName:           metas[atom.colIdx].name,
					recType:           recType,
					nullable:          metas[atom.colIdx].nullable,
					lowerParamConjIdx: -1,
					upperParamConjIdx: -1,
					appliedParts:      make(map[int]int),
					requiredParts:     make(map[int]int),
				}
				bounds[atom.colIdx] = bs
			}
			if atom.conjIdx >= 0 && atom.groupParts > 0 {
				bs.requiredParts[atom.conjIdx] = atom.groupParts
			}
			applyComparisonToBound(bs, atom)
			if bs.empty {
				return nil, ci
			}
		}
	}
	return bounds, -1
}

func extractComparisons(conjIdx int, e prql.Expr, metas []colMeta, folder ConstantFolder) []predComparison {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *prql.Binary:
		op, isCmp := tokenToCompareOp(ex.Op)
		if !isCmp {
			return nil
		}
		return makeComparisonPair(conjIdx, op, ex.Left, ex.Right, metas, folder, 1)
	case *prql.Call:
		if tok, ok := stdBinaryOpMap[ex.Func]; ok && len(ex.Args) == 2 {
			if op, isCmp := tokenToCompareOp(tok); isCmp {
				return makeComparisonPair(conjIdx, op, ex.Args[0].Value, ex.Args[1].Value, metas, folder, 1)
			}
		}
		if ex.Func == "std.text.starts_with" && len(ex.Args) == 2 {
			if ref, ok := ex.Args[1].Value.(*prql.ColumnRef); ok && len(ref.Path) == 0 &&
				ref.Index >= 0 && ref.Index < len(metas) {
				if rt, ok := prqlTypeToRecordType(metas[ref.Index].typ); ok && rt == record.TypeText {
					return extractStartsWithAtoms(conjIdx, ref.Index, ex.Args[0].Value, folder, true)
				}
			}
		}
		if ex.Func == "std.in" && len(ex.Args) == 2 {
			if rng, ok := ex.Args[0].Value.(*prql.Range); ok {
				if ref, ok := ex.Args[1].Value.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
					var parts []predComparison
					reqParts := 0
					if rng.Start != nil {
						reqParts++
						parts = append(
							parts,
							makeComparisonPair(conjIdx, valcmp.OpGte, ref, rng.Start, metas, folder, 0)...)
					}
					if rng.End != nil {
						reqParts++
						parts = append(
							parts,
							makeComparisonPair(conjIdx, valcmp.OpLte, ref, rng.End, metas, folder, 0)...)
					}
					allStatic := reqParts > 0 && len(parts) == reqParts
					for _, p := range parts {
						if p.isParam || !p.hasVal {
							allStatic = false
							break
						}
					}
					for i := range parts {
						parts[i].groupParts = reqParts
						parts[i].subsumable = allStatic
					}
					return parts
				}
			}
		}
	}
	return nil
}

func nextUTF8Prefix(prefix string) (string, bool) {
	end := len(prefix)
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(prefix[:end])
		if r == utf8.RuneError && size <= 1 {
			return "", false
		}
		if r < utf8.MaxRune {
			next := r + 1
			if next >= 0xD800 && next <= 0xDFFF {
				next = 0xE000
			}
			return prefix[:end-size] + string(next), true
		}
		end -= size
	}
	return "", false
}

func extractStartsWithAtoms(
	conjIdx, colIdx int,
	prefixExpr prql.Expr,
	folder ConstantFolder,
	allowSubsumable bool,
) []predComparison {
	val, ok, err := exprToRecordValue(prefixExpr, folder)
	if err != nil || !ok || val.IsNull() || val.Type() != record.TypeText {
		return nil
	}
	prefix := val.Text()
	if len(prefix) == 0 || !utf8.ValidString(prefix) {
		return nil
	}
	lo := predComparison{
		conjIdx: conjIdx,
		colIdx:  colIdx,
		op:      valcmp.OpGte,
		rhsVal:  val,
		hasVal:  true,
	}
	if upper, hasUpper := nextUTF8Prefix(prefix); hasUpper {
		lo.subsumable = allowSubsumable
		lo.groupParts = 2
		hi := predComparison{
			conjIdx:    conjIdx,
			colIdx:     colIdx,
			op:         valcmp.OpLt,
			rhsVal:     record.TextValue(upper),
			hasVal:     true,
			subsumable: allowSubsumable,
			groupParts: 2,
		}
		return []predComparison{lo, hi}
	}
	lo.groupParts = 1
	lo.subsumable = false
	return []predComparison{lo}
}

func makeComparisonPair(
	conjIdx int,
	op valcmp.CompareOp,
	left, right prql.Expr,
	metas []colMeta,
	folder ConstantFolder,
	groupParts int,
) []predComparison {
	if ref, ok := left.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
		if cmp, ok := buildSingleComparison(conjIdx, ref.Index, op, right, metas, folder, groupParts); ok {
			return []predComparison{cmp}
		}
	}
	if ref, ok := right.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
		if cmp, ok := buildSingleComparison(
			conjIdx,
			ref.Index,
			flipCompareOp(op),
			left,
			metas,
			folder,
			groupParts,
		); ok {
			return []predComparison{cmp}
		}
	}
	return nil
}

func buildSingleComparison(
	conjIdx, colIdx int,
	op valcmp.CompareOp,
	rhs prql.Expr,
	metas []colMeta,
	folder ConstantFolder,
	groupParts int,
) (predComparison, bool) {
	if colIdx < 0 || colIdx >= len(metas) {
		return predComparison{}, false
	}
	if _, isParam := rhs.(*prql.Param); isParam {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     colIdx,
			op:         op,
			rhs:        rhs,
			isParam:    true,
			subsumable: groupParts == 1,
			groupParts: groupParts,
			enumID:     metas[colIdx].enumID,
		}, true
	}
	if val, ok, err := exprToRecordValue(rhs, folder); err == nil && ok {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     colIdx,
			op:         op,
			rhs:        rhs,
			rhsVal:     val,
			hasVal:     true,
			subsumable: true,
			groupParts: groupParts,
			enumID:     metas[colIdx].enumID,
		}, true
	}
	return predComparison{}, false
}

func tokenToCompareOp(tok token.Type) (valcmp.CompareOp, bool) {
	switch tok {
	case token.TokenEq:
		return valcmp.OpEq, true
	case token.TokenNeq:
		return valcmp.OpNeq, true
	case token.TokenLt:
		return valcmp.OpLt, true
	case token.TokenLte:
		return valcmp.OpLte, true
	case token.TokenGt:
		return valcmp.OpGt, true
	case token.TokenGte:
		return valcmp.OpGte, true
	default:
		return 0, false
	}
}

func flipCompareOp(op valcmp.CompareOp) valcmp.CompareOp {
	switch op {
	case valcmp.OpLt:
		return valcmp.OpGt
	case valcmp.OpLte:
		return valcmp.OpGte
	case valcmp.OpGt:
		return valcmp.OpLt
	case valcmp.OpGte:
		return valcmp.OpLte
	default:
		return op
	}
}

func applyComparisonToBound(bs *colBoundState, cmp predComparison) {
	if cmp.op == valcmp.OpNeq {
		if cmp.hasVal && cmp.rhsVal.IsNull() {
			bs.empty = true
		}
		return
	}
	if cmp.isParam {
		applyParamBound(bs, cmp)
		return
	}
	if !cmp.hasVal {
		return
	}
	if cmp.rhsVal.IsNull() {
		// Any SQL comparison (=, <, <=, >, >=) against NULL yields UNKNOWN -> empty filter.
		bs.empty = true
		return
	}

	if !bs.isDynamic && bs.recType == record.TypeInt {
		nb, err := valcmp.NarrowNumericBound(cmp.op, cmp.rhsVal)
		if err != nil {
			return
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			bs.empty = true
		case valcmp.BoundAll:
			return
		case valcmp.BoundExact:
			v := record.IntValue(*nb.Lower)
			okL := tightenStaticBound(bs, true, v, true, cmp.conjIdx, cmp.subsumable)
			okU := tightenStaticBound(bs, false, v, true, cmp.conjIdx, false)
			if cmp.subsumable && (okL || okU) && cmp.conjIdx >= 0 {
				bs.appliedParts[cmp.conjIdx]++
			}
		case valcmp.BoundRange:
			applied := false
			if nb.Lower != nil {
				if tightenStaticBound(
					bs,
					true,
					record.IntValue(*nb.Lower),
					nb.LowerInclusive,
					cmp.conjIdx,
					cmp.subsumable,
				) {
					applied = true
				}
			}
			if nb.Upper != nil {
				if tightenStaticBound(
					bs,
					false,
					record.IntValue(*nb.Upper),
					nb.UpperInclusive,
					cmp.conjIdx,
					cmp.subsumable,
				) {
					applied = true
				}
			}
			if cmp.subsumable && applied && cmp.conjIdx >= 0 {
				bs.appliedParts[cmp.conjIdx]++
			}
		}
		checkStaticBoundConsistency(bs)
		return
	}

	val := cmp.rhsVal
	if bs.isDynamic {
		if !boundFamilyMatch(bs.recType, val.Type()) {
			return
		}
	} else {
		if bs.recType == record.TypeFloat && val.Type() == record.TypeInt {
			i := val.Int64()
			f := float64(i)
			if f >= -0x1p63 && f < 0x1p63 && int64(f) == i {
				val = record.FloatValue(f)
			} else if cmp.op == valcmp.OpEq {
				bs.empty = true
				return
			} else {
				// Outside exact float64 integers: do not risk rounding drift.
				return
			}
		}
		if val.Type() != bs.recType {
			return
		}
	}

	switch cmp.op {
	case valcmp.OpEq:
		okL := tightenStaticBound(bs, true, val, true, cmp.conjIdx, cmp.subsumable)
		okU := tightenStaticBound(bs, false, val, true, cmp.conjIdx, false)
		if cmp.subsumable && (okL || okU) && cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	case valcmp.OpGt, valcmp.OpGte:
		if tightenStaticBound(bs, true, val, cmp.op == valcmp.OpGte, cmp.conjIdx, cmp.subsumable) && cmp.subsumable &&
			cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	case valcmp.OpLt, valcmp.OpLte:
		if tightenStaticBound(bs, false, val, cmp.op == valcmp.OpLte, cmp.conjIdx, cmp.subsumable) && cmp.subsumable &&
			cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	}
	checkStaticBoundConsistency(bs)
}

func applyParamBound(bs *colBoundState, cmp predComparison) {
	// Retain residual filters for float widening, enums (EnumID validation), dynamic keys,
	// multi-part predicates, and secondary same-column predicates that do not win the bound slot.
	canSubsume := cmp.subsumable && cmp.conjIdx >= 0 &&
		!bs.isDynamic && bs.recType != record.TypeFloat && bs.recType != record.TypeEnum
	switch cmp.op {
	case valcmp.OpEq:
		if !bs.lower.IsSet && !bs.upper.IsSet {
			bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
			bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
			bs.isExact = true
			if canSubsume {
				bs.lowerParamConjIdx = cmp.conjIdx
				bs.upperParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 2
			}
		} else {
			if !bs.lower.IsSet {
				bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
				bs.isExact = false
			}
			if !bs.upper.IsSet {
				bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
				bs.isExact = false
			}
		}
	case valcmp.OpGt, valcmp.OpGte:
		if !bs.lower.IsSet {
			bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: cmp.op == valcmp.OpGte, IsSet: true}
			bs.isExact = false
			if canSubsume {
				bs.lowerParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 1
			}
		}
	case valcmp.OpLt, valcmp.OpLte:
		if !bs.upper.IsSet {
			bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: cmp.op == valcmp.OpLte, IsSet: true}
			bs.isExact = false
			if canSubsume {
				bs.upperParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 1
			}
		}
	}
}

func tightenStaticBound(
	bs *colBoundState,
	isLower bool,
	val record.Value,
	incl bool,
	conjIdx int,
	recordSubsumed bool,
) bool {
	ep := &bs.upper
	if isLower {
		ep = &bs.lower
	}
	if !ep.IsSet || ep.Expr != nil {
		*ep = BoundEndpoint{Value: val, Inclusive: incl, IsSet: true}
		if isLower {
			bs.lowerParamConjIdx = -1
		} else {
			bs.upperParamConjIdx = -1
		}
		bs.isExact = false
		if recordSubsumed && conjIdx >= 0 {
			bs.subsumedConjs = append(bs.subsumedConjs, conjIdx)
		}
		return true
	}
	c, err := valcmp.CompareOrder(val, ep.Value, valcmp.OrderOptions{})
	if err != nil {
		return false
	}
	if recordSubsumed && conjIdx >= 0 {
		bs.subsumedConjs = append(bs.subsumedConjs, conjIdx)
	}
	tighter := (isLower && c > 0) || (!isLower && c < 0) || (c == 0 && !incl && ep.Inclusive)
	if tighter {
		*ep = BoundEndpoint{Value: val, Inclusive: incl, IsSet: true}
		bs.isExact = false
	}
	return true
}

func (bs *colBoundState) resolvedSubsumedConjs() []int {
	var out []int
	for _, ci := range bs.subsumedConjs {
		req := bs.requiredParts[ci]
		if req > 0 && bs.appliedParts[ci] < req {
			continue
		}
		out = append(out, ci)
	}
	if bs.lower.IsSet && bs.lower.Expr != nil && bs.lowerParamConjIdx >= 0 &&
		bs.upper.IsSet && bs.upper.Expr != nil && bs.upperParamConjIdx == bs.lowerParamConjIdx {
		if !slices.Contains(out, bs.lowerParamConjIdx) {
			out = append(out, bs.lowerParamConjIdx)
		}
		return out
	}
	if bs.lower.IsSet && bs.lower.Expr != nil && bs.lowerParamConjIdx >= 0 &&
		bs.requiredParts[bs.lowerParamConjIdx] == 1 && !slices.Contains(out, bs.lowerParamConjIdx) {
		out = append(out, bs.lowerParamConjIdx)
	}
	if bs.upper.IsSet && bs.upper.Expr != nil && bs.upperParamConjIdx >= 0 &&
		bs.requiredParts[bs.upperParamConjIdx] == 1 && !slices.Contains(out, bs.upperParamConjIdx) {
		out = append(out, bs.upperParamConjIdx)
	}
	return out
}

func checkStaticBoundConsistency(bs *colBoundState) {
	if !bs.lower.IsSet || !bs.upper.IsSet || bs.lower.Expr != nil || bs.upper.Expr != nil {
		bs.isExact = false
		return
	}
	c, err := valcmp.CompareOrder(bs.lower.Value, bs.upper.Value, valcmp.OrderOptions{})
	if err != nil {
		return
	}
	if c > 0 || (c == 0 && (!bs.lower.Inclusive || !bs.upper.Inclusive)) {
		bs.empty = true
		return
	}
	if c == 0 && bs.lower.Inclusive && bs.upper.Inclusive {
		bs.isExact = true
	}
}

func (bs *colBoundState) toColumnRange() ColumnRange {
	return ColumnRange{
		ColumnName: bs.colName,
		ColumnIdx:  bs.colIdx,
		Type:       bs.recType,
		Lower:      bs.lower,
		Upper:      bs.upper,
		IsExact:    bs.isExact,
	}
}

// ---------------------------------------------------------------------------
// Top-down Column Pruning (TOAST-skipping) & Index Reindexing
// ---------------------------------------------------------------------------

func pruneAndReindex(node PhysicalNode, needed []bool) (PhysicalNode, []int) {
	if node == nil {
		return nil, nil
	}
	switch n := node.(type) {
	case *PhysicalEmpty:
		return n, identityMap(len(n.Columns))

	case *PhysicalTableScan:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		return &cp, colMap

	case *PhysicalTrigramScan:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		return &cp, colMap

	case *PhysicalFTSSearch:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		cp.ScoreColIdx = physicalFTSToSortedCols(n, keptCols, projOrdinals)
		return &cp, colMap

	case *PhysicalIndexScan:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		return &cp, colMap

	case *PhysicalIndexUnion:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		rkCols := []prql.Column{{
			Name:     rowKeyColName,
			Segments: []string{rowKeyColName},
			Type:     prql.TypeInt,
		}}
		rkProj := []uint16{RowKeyColumn}
		newBranches := make([]PhysicalNode, len(n.Branches))
		for i, br := range n.Branches {
			switch b := br.(type) {
			case *PhysicalTableScan:
				cpB := *b
				cpB.Columns = cloneColumns(rkCols)
				cpB.ProjectedCols = slices.Clone(rkProj)
				newBranches[i] = &cpB
			case *PhysicalTrigramScan:
				cpB := *b
				cpB.Columns = cloneColumns(rkCols)
				cpB.ProjectedCols = slices.Clone(rkProj)
				newBranches[i] = &cpB
			case *PhysicalIndexScan:
				cpB := *b
				cpB.Columns = cloneColumns(rkCols)
				cpB.ProjectedCols = slices.Clone(rkProj)
				newBranches[i] = &cpB
			default:
				newBranches[i] = br
			}
		}
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		cp.Branches = newBranches
		return &cp, colMap

	case *PhysicalVirtualScan:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		cp := *n
		cp.Columns = keptCols
		cp.ProjectedCols = projOrdinals
		return &cp, colMap

	case *PhysicalValues:
		keptCols, projOrdinals, colMap := pruneScanCols(n.Columns, n.ProjectedCols, needed)
		newRows := make([][]prql.Expr, len(n.Rows))
		for ri, row := range n.Rows {
			prunedRow := make([]prql.Expr, len(projOrdinals))
			for ci, origOrd := range projOrdinals {
				if int(origOrd) < len(row) {
					prunedRow[ci] = row[origOrd]
				}
			}
			newRows[ri] = prunedRow
		}
		cp := *n
		cp.Columns = keptCols
		cp.Rows = newRows
		cp.ProjectedCols = projOrdinals
		return &cp, colMap

	case *PhysicalFilter:
		inCols := len(n.Input.Schema())
		childNeed := make([]bool, inCols)
		copy(childNeed, needed)
		collectExprColRefs(n.Predicate, childNeed)
		newIn, childMap := pruneAndReindex(n.Input, childNeed)
		return &PhysicalFilter{
			Input:     newIn,
			Predicate: remapExprCols(n.Predicate, childMap),
		}, childMap

	case *PhysicalSort:
		inCols := len(n.Input.Schema())
		childNeed := make([]bool, inCols)
		copy(childNeed, needed)
		for _, sf := range n.OrderBy {
			collectExprColRefs(sf.Expr, childNeed)
		}
		newIn, childMap := pruneAndReindex(n.Input, childNeed)
		newOrder := make([]prql.SortField, len(n.OrderBy))
		for i, sf := range n.OrderBy {
			newOrder[i] = prql.SortField{
				Expr: remapExprCols(sf.Expr, childMap),
				Desc: sf.Desc,
			}
		}
		return &PhysicalSort{
			Input:   newIn,
			OrderBy: newOrder,
		}, childMap

	case *PhysicalTopN:
		inCols := len(n.Input.Schema())
		childNeed := make([]bool, inCols)
		copy(childNeed, needed)
		for _, sf := range n.OrderBy {
			collectExprColRefs(sf.Expr, childNeed)
		}
		newIn, childMap := pruneAndReindex(n.Input, childNeed)
		newOrder := make([]prql.SortField, len(n.OrderBy))
		for i, sf := range n.OrderBy {
			newOrder[i] = prql.SortField{
				Expr: remapExprCols(sf.Expr, childMap),
				Desc: sf.Desc,
			}
		}
		return &PhysicalTopN{
			Input:   newIn,
			OrderBy: newOrder,
			Offset:  n.Offset,
			Limit:   n.Limit,
		}, childMap

	case *PhysicalLimit:
		newIn, childMap := pruneAndReindex(n.Input, needed)
		return &PhysicalLimit{
			Input:     newIn,
			Offset:    n.Offset,
			Limit:     n.Limit,
			HasLimit:  n.HasLimit,
			StartExpr: n.StartExpr,
			EndExpr:   n.EndExpr,
		}, childMap

	case *PhysicalProject:
		inCols := len(n.Input.Schema())
		childNeed := make([]bool, inCols)
		for i, e := range n.Exprs {
			if i < len(needed) && needed[i] {
				collectExprColRefs(e, childNeed)
			}
		}
		newIn, childMap := pruneAndReindex(n.Input, childNeed)

		// Narrow Project outputs to only what upstream needed.
		outMap := make([]int, len(n.Columns))
		for i := range outMap {
			outMap[i] = -1
		}
		var outCols []prql.Column
		var outExprs []prql.Expr
		var outNames []string
		for i := range n.Columns {
			if i < len(needed) && !needed[i] {
				continue
			}
			outMap[i] = len(outCols)
			outCols = append(outCols, cloneColumn(n.Columns[i]))
			outExprs = append(outExprs, remapExprCols(n.Exprs[i], childMap))
			if i < len(n.Names) {
				outNames = append(outNames, n.Names[i])
			} else {
				outNames = append(outNames, n.Columns[i].Name)
			}
		}
		proj := &PhysicalProject{
			Input:   newIn,
			Columns: outCols,
			Exprs:   outExprs,
			Names:   outNames,
		}
		if isIdentityProject(proj) {
			return newIn, outMap
		}
		return proj, outMap

	case *PhysicalHashJoin:
		return pruneHashJoin(n, needed)
	case *PhysicalIndexNestedLoopJoin:
		return pruneIndexNestedLoopJoin(n, needed)
	case *PhysicalNestedLoopJoin:
		return pruneNestedLoopJoin(n, needed)
	case *PhysicalSimpleAggregate:
		newIn, _, newAggs, newPost, newCols, outMap := pruneAggregateNode(
			n.Input, nil, n.Aggs, n.PostExprs, n.OutputCols, needed,
		)
		return &PhysicalSimpleAggregate{
			Input:      newIn,
			Aggs:       newAggs,
			PostExprs:  newPost,
			OutputCols: newCols,
		}, outMap
	case *PhysicalHashAggregate:
		newIn, newKeys, newAggs, newPost, newCols, outMap := pruneAggregateNode(
			n.Input, n.GroupKeys, n.Aggs, n.PostExprs, n.OutputCols, needed,
		)
		return &PhysicalHashAggregate{
			Input:      newIn,
			GroupKeys:  newKeys,
			Aggs:       newAggs,
			PostExprs:  newPost,
			OutputCols: newCols,
		}, outMap
	case *PhysicalWindow:
		return pruneWindowNode(n, needed)
	case *PhysicalSetOp:
		return pruneSetOpNode(n, needed)

	default:
		return node, identityMap(len(node.Schema()))
	}
}

func pruneScanCols(cols []prql.Column, origProj []uint16, needed []bool) ([]prql.Column, []uint16, []int) {
	colMap := make([]int, len(cols))
	for i := range colMap {
		colMap[i] = -1
	}
	keptCols := make([]prql.Column, 0, len(cols))
	projOrdinals := make([]uint16, 0, len(cols))
	for i, c := range cols {
		if i < len(needed) && !needed[i] {
			continue
		}
		colMap[i] = len(keptCols)
		keptCols = append(keptCols, cloneColumn(c))
		if i < len(origProj) {
			projOrdinals = append(projOrdinals, origProj[i])
		} else {
			projOrdinals = append(projOrdinals, uint16(i))
		}
	}
	return keptCols, projOrdinals, colMap
}

func identityMap(n int) []int {
	m := make([]int, n)
	for i := range n {
		m[i] = i
	}
	return m
}

func isIdentityProject(p *PhysicalProject) bool {
	inCols := p.Input.Schema()
	if len(p.Exprs) != len(inCols) || len(p.Columns) != len(inCols) {
		return false
	}
	for i, e := range p.Exprs {
		ref, ok := e.(*prql.ColumnRef)
		if !ok || len(ref.Path) > 0 || ref.Index != i {
			return false
		}
		if !strings.EqualFold(p.Columns[i].Name, inCols[i].Name) {
			return false
		}
	}
	return true
}

func isFixedWidthPRQLType(t prql.Type) bool {
	switch t {
	case prql.TypeBool, prql.TypeInt, prql.TypeFloat,
		prql.TypeDate, prql.TypeTime, prql.TypeTimestamp, prql.TypeUUID, prql.TypeEnum:
		return true
	default:
		return false
	}
}

func indexIsFixedWidthCovering(tbl *catalog.TableDef, idx *catalog.IndexDef) bool {
	if tbl == nil || idx == nil {
		return false
	}
	for _, k := range idx.Keys {
		colIdx, ok := indexKeyColIndex(tbl, k)
		if !ok || colIdx < 0 || colIdx >= len(tbl.Columns) || !isFixedWidthPRQLType(tbl.Columns[colIdx].Type) {
			return false
		}
	}
	for _, inc := range idx.Include {
		col, _, ok := tbl.Column(inc)
		if !ok || !isFixedWidthPRQLType(col.Type) {
			return false
		}
	}
	return true
}

func candIsCovering(
	tbl *catalog.TableDef,
	idx *catalog.IndexDef,
	scan *LogicalScan,
	upstreamNeed []bool,
	conjuncts []prql.Expr,
	subsumed map[int]bool,
	orderBy []prql.SortField,
	sortMatches bool,
) bool {
	if len(upstreamNeed) != len(scan.Columns) {
		return isIndexCovering(tbl, idx, scan.ProjectedCols)
	}
	candNeed := slices.Clone(upstreamNeed)
	for ci, conj := range conjuncts {
		if !subsumed[ci] {
			collectExprColRefs(conj, candNeed)
		}
	}
	if len(orderBy) > 0 && !sortMatches {
		for _, sf := range orderBy {
			collectExprColRefs(sf.Expr, candNeed)
		}
	}
	candProj := filterProjectedCols(scan.ProjectedCols, candNeed)
	return isIndexCovering(tbl, idx, candProj)
}

func filterProjectedCols(origProj []uint16, needed []bool) []uint16 {
	var out []uint16
	for i, ord := range origProj {
		if i >= len(needed) || needed[i] {
			out = append(out, ord)
		}
	}
	slices.Sort(out)
	return out
}

func isLosslessIndexKeyType(t prql.Type) bool {
	switch t {
	case prql.TypeBool,
		prql.TypeInt,
		prql.TypeText,
		prql.TypeBlob,
		prql.TypeDate,
		prql.TypeTime,
		prql.TypeTimestamp,
		prql.TypeUUID,
		prql.TypeEnum:
		return true
	default:
		return false
	}
}

func indexKeyColIndex(tbl *catalog.TableDef, k catalog.IndexKeyDef) (int, bool) {
	if tbl == nil || k.Expr != nil || k.ExprText != "" || len(k.Segments) > 1 {
		return -1, false
	}
	name := k.ColumnName
	if len(k.Segments) == 1 {
		name = k.Segments[0]
	}
	_, colIdx, ok := tbl.Column(name)
	return colIdx, ok
}

func isIndexCovering(tbl *catalog.TableDef, idx *catalog.IndexDef, projCols []uint16) bool {
	if tbl == nil || idx == nil {
		return false
	}
	for _, ord := range projCols {
		if ord == RowKeyColumn {
			continue
		}
		if int(ord) >= len(tbl.Columns) {
			return false
		}
		col := tbl.Columns[ord]
		if tbl.ClusteredPK && len(tbl.PKColumns) == 1 && col.Type == prql.TypeInt &&
			strings.EqualFold(col.Name, tbl.PKColumns[0]) {
			continue
		}
		covered := false
		for _, inc := range idx.Include {
			if strings.EqualFold(inc, col.Name) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if isLosslessIndexKeyType(col.Type) {
			for _, k := range idx.Keys {
				if keyColIdx, ok := indexKeyColIndex(tbl, k); ok && keyColIdx == int(ord) {
					covered = true
					break
				}
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func markCoveringIndexScans(node PhysicalNode) {
	if node == nil {
		return
	}
	if iscan, ok := node.(*PhysicalIndexScan); ok {
		iscan.IndexOnly = isIndexCovering(iscan.Table, iscan.Index, iscan.ProjectedCols)
		return
	}
	for _, ch := range node.Children() {
		markCoveringIndexScans(ch)
	}
}

func collectLogicalScanNeeded(root LogicalNode) map[*LogicalScan][]bool {
	out := make(map[*LogicalScan][]bool)
	if root == nil {
		return out
	}
	rootCols := len(root.Schema())
	rootNeed := make([]bool, rootCols)
	for i := range rootNeed {
		rootNeed[i] = true
	}
	collectLogicalScanNeededRec(root, rootNeed, out)
	return out
}

func recordScanNeed(out map[*LogicalScan][]bool, scan *LogicalScan, needed []bool) {
	existing, ok := out[scan]
	if !ok {
		cp := make([]bool, len(scan.Columns))
		copy(cp, needed)
		out[scan] = cp
		return
	}
	for i := 0; i < len(existing) && i < len(needed); i++ {
		if needed[i] {
			existing[i] = true
		}
	}
}

func collectLogicalScanNeededRec(node LogicalNode, needed []bool, out map[*LogicalScan][]bool) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *LogicalScan:
		recordScanNeed(out, n, needed)
	case *LogicalFilter:
		if scan, ok := n.Input.(*LogicalScan); ok {
			recordScanNeed(out, scan, needed)
			return
		}
		childNeed := make([]bool, len(n.Input.Schema()))
		copy(childNeed, needed)
		collectExprColRefs(n.Predicate, childNeed)
		collectLogicalScanNeededRec(n.Input, childNeed, out)
	case *LogicalSort:
		switch in := n.Input.(type) {
		case *LogicalScan:
			recordScanNeed(out, in, needed)
			return
		case *LogicalFilter:
			if scan, ok := in.Input.(*LogicalScan); ok {
				recordScanNeed(out, scan, needed)
				return
			}
		}
		childNeed := make([]bool, len(n.Input.Schema()))
		copy(childNeed, needed)
		for _, sf := range n.OrderBy {
			collectExprColRefs(sf.Expr, childNeed)
		}
		collectLogicalScanNeededRec(n.Input, childNeed, out)
	case *LogicalLimit:
		collectLogicalScanNeededRec(n.Input, needed, out)
	case *LogicalProject:
		childNeed := make([]bool, len(n.Input.Schema()))
		for i, e := range n.Exprs {
			if i < len(needed) && needed[i] {
				collectExprColRefs(e, childNeed)
			}
		}
		collectLogicalScanNeededRec(n.Input, childNeed, out)
	case *LogicalJoin:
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
		collectExprColRefsSplit(n.On, lLen, leftNeed, rightNeed)
		collectLogicalScanNeededRec(n.Left, leftNeed, out)
		collectLogicalScanNeededRec(n.Right, rightNeed, out)
	case *LogicalAggregate:
		childNeed := make([]bool, len(n.Child.Schema()))
		for _, gk := range n.GroupKeys {
			collectExprColRefs(gk.Value, childNeed)
		}
		intermNeed := make([]bool, len(n.GroupKeys)+len(n.Aggs))
		if len(n.PostExprs) > 0 {
			for i, e := range n.PostExprs {
				if i < len(needed) && !needed[i] {
					continue
				}
				collectExprColRefs(e, intermNeed)
			}
		} else {
			for i := range intermNeed {
				if i >= len(needed) || needed[i] {
					intermNeed[i] = true
				}
			}
		}
		for aIdx, agg := range n.Aggs {
			if !intermNeed[len(n.GroupKeys)+aIdx] || isRowCountAgg(agg) {
				continue
			}
			for _, arg := range agg.Args {
				collectExprColRefs(arg.Value, childNeed)
			}
		}
		collectLogicalScanNeededRec(n.Child, childNeed, out)
	case *LogicalWindow:
		inCols := len(n.Child.Schema())
		childNeed := make([]bool, inCols)
		for _, pk := range n.PartitionKeys {
			collectExprColRefs(pk.Value, childNeed)
		}
		for _, sf := range n.OrderBy {
			collectExprColRefs(sf.Expr, childNeed)
		}
		callNeed := make([]bool, len(n.Calls))
		for i, wout := range n.Outputs {
			if i < len(needed) && !needed[i] {
				continue
			}
			if wout.InputCol >= 0 && wout.InputCol < inCols {
				childNeed[wout.InputCol] = true
			}
			if wout.CallIdx >= 0 && wout.CallIdx < len(n.Calls) {
				callNeed[wout.CallIdx] = true
			}
			if wout.ScalarExpr != nil {
				collectExprColRefs(wout.ScalarExpr, childNeed)
			}
		}
		for cIdx, c := range n.Calls {
			if !callNeed[cIdx] || isRowCountWindowCall(c) {
				continue
			}
			for _, arg := range c.Args {
				collectExprColRefs(arg.Value, childNeed)
			}
		}
		collectLogicalScanNeededRec(n.Child, childNeed, out)
	case *LogicalSetOp:
		numOut := len(n.Columns)
		outNeed := make([]bool, numOut)
		if n.Kind == "remove" || n.Kind == "intersect" {
			for i := range outNeed {
				outNeed[i] = true
			}
		} else {
			for i := range outNeed {
				if i < len(needed) && needed[i] {
					outNeed[i] = true
				}
			}
		}
		leftNeed := make([]bool, len(n.Left.Schema()))
		rightNeed := make([]bool, len(n.Right.Schema()))
		for i := range numOut {
			if !outNeed[i] {
				continue
			}
			if n.LeftMap[i] >= 0 && n.LeftMap[i] < len(leftNeed) {
				leftNeed[n.LeftMap[i]] = true
			}
			if n.RightMap[i] >= 0 && n.RightMap[i] < len(rightNeed) {
				rightNeed[n.RightMap[i]] = true
			}
		}
		collectLogicalScanNeededRec(n.Left, leftNeed, out)
		collectLogicalScanNeededRec(n.Right, rightNeed, out)
	}
}

func propagateLimitHints(node PhysicalNode) {
	propagateLimitHintsRec(node, 0, 0)
}

func propagateLimitHintsRec(node PhysicalNode, limitHint int64, batchHint int) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *PhysicalLimit:
		if n.HasLimit && n.StartExpr == nil && n.EndExpr == nil && n.Offset >= 0 && n.Limit > 0 {
			effLimit := n.Limit
			if limitHint > 0 && limitHint < effLimit {
				effLimit = limitHint
			}
			if n.Offset <= math.MaxInt64-effLimit {
				propagateLimitHintsRec(n.Input, n.Offset+effLimit, 0)
				return
			}
		}
		propagateLimitHintsRec(n.Input, 0, 0)
	case *PhysicalProject:
		propagateLimitHintsRec(n.Input, limitHint, batchHint)
	case *PhysicalFilter:
		nextBatch := batchHint
		if limitHint > 0 {
			cand := int(max(min(limitHint, 64)*4, 32))
			if nextBatch == 0 || cand < nextBatch {
				nextBatch = cand
			}
		}
		propagateLimitHintsRec(n.Input, 0, nextBatch)
	case *PhysicalTableScan:
		n.LimitHint = limitHint
		n.BatchSizeHint = batchHint
	case *PhysicalIndexScan:
		n.LimitHint = limitHint
		n.BatchSizeHint = batchHint
	default:
		for _, ch := range node.Children() {
			propagateLimitHintsRec(ch, 0, 0)
		}
	}
}
