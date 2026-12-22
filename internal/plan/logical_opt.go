package plan

import (
	"math"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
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
		rows := make([][]ir.Expr, len(n.Rows))
		for r, row := range n.Rows {
			newRow := make([]ir.Expr, len(row))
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
		kept, empty := simplifyFilterConjuncts(splitConjuncts(foldedPred), in, false)
		if empty {
			return &LogicalEmpty{Columns: cloneColumns(n.Schema())}, nil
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
		exprs := make([]ir.Expr, len(n.Exprs))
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

func simplifyFilterConjuncts(conjuncts []ir.Expr, input LogicalNode, foldEach bool) ([]ir.Expr, bool) {
	kept := make([]ir.Expr, 0, len(conjuncts))
	for i, c := range conjuncts {
		fc := c
		if foldEach {
			folded, err := foldExpr(c, nil, 0)
			if err != nil {
				kept = append(kept, c)
				continue
			}
			fc = folded
		}
		b, isBool, isNull := evalBoolConst(fc)
		if isBool && !b {
			if allErrorFreeExprs(kept) {
				return nil, true
			}
			kept = append(kept, fc)
			continue
		}
		if isNull {
			if allErrorFreeExprs(kept) && allErrorFreeExprs(conjuncts[i+1:]) {
				return nil, true
			}
			kept = append(kept, fc)
			continue
		}
		if isBool && b {
			continue
		}
		simplified, drop, isFalse, isUnknown := simplifyFilterAtom(fc, input)
		if isFalse {
			if allErrorFreeExprs(kept) {
				return nil, true
			}
			kept = append(kept, simplified)
		} else if isUnknown {
			if allErrorFreeExprs(kept) && allErrorFreeExprs(conjuncts[i+1:]) {
				return nil, true
			}
			kept = append(kept, simplified)
		} else if drop {
			continue
		} else {
			kept = append(kept, simplified)
		}
	}
	return kept, false
}

func simplifyFilterAtom(e ir.Expr, input LogicalNode) (out ir.Expr, drop, isFalse, isUnknown bool) {
	if isNull, ok := e.(*ir.IsNull); ok {
		if ref, ok := isNull.Expr.(*ir.ColumnRef); ok && len(ref.Path) == 0 {
			if nullable, known := columnNullability(input, ref.Index); known && !nullable {
				if isNull.Not {
					return e, true, false, false
				}
				return e, false, true, false
			}
		}
	}
	if bin, ok := e.(*ir.Binary); ok {
		if (isNullLiteralExpr(bin.Left) || isNullLiteralExpr(bin.Right)) &&
			isPureErrorFreeExpr(bin.Left) && isPureErrorFreeExpr(bin.Right) {
			switch bin.Op {
			case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
				return e, false, false, true
			}
		}
	}
	return e, false, false, false
}

func isNullLiteralExpr(e ir.Expr) bool {
	lit, ok := e.(*ir.Literal)
	return ok && (lit.Type == ir.TypeNull || lit.Value == nil)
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
			if ref, ok := n.Exprs[colIdx].(*ir.ColumnRef); ok && len(ref.Path) == 0 {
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

func pushFilterDown(pred ir.Expr, input LogicalNode) LogicalNode {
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
		if allErrorFreeExprs(splitConjuncts(pred)) {
			merged := append(splitConjuncts(in.Predicate), splitConjuncts(pred)...)
			return pushFilterDown(joinConjuncts(merged), in.Input)
		}
		return &LogicalFilter{
			Input:     in,
			Predicate: pred,
		}
	case *LogicalProject:
		conjuncts := splitConjuncts(pred)
		var pushable, stay []ir.Expr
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
