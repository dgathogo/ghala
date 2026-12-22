package plan

import (
	"fmt"
	"slices"

	"ghala.dev/internal/prql/ir"
)

func isValidAggFunc(fn string) (arityMin, arityMax int, ok bool) {
	switch fn {
	case "std.count":
		return 0, 1, true
	case "std.count_distinct", "std.sum", "std.min", "std.max",
		"std.average", "std.stddev", "std.any", "std.all", "std.every",
		"std.concat_array":
		return 1, 1, true
	default:
		return 0, 0, false
	}
}

func isRowCountAgg(agg AggregateCall) bool {
	if agg.Func != "std.count" {
		return false
	}
	if len(agg.Args) == 0 {
		return true
	}
	_, isRow := agg.Args[0].Value.(*ir.RowRef)
	return isRow
}

func cloneAggregateCall(a AggregateCall) AggregateCall {
	cp := a
	cp.Segments = slices.Clone(a.Segments)
	cp.Fields = cloneColumns(a.Fields)
	if len(a.Args) > 0 {
		cp.Args = make([]ir.CallArg, len(a.Args))
		copy(cp.Args, a.Args)
	}
	return cp
}

func cloneAggregateCalls(aggs []AggregateCall) []AggregateCall {
	if len(aggs) == 0 {
		return nil
	}
	out := make([]AggregateCall, len(aggs))
	for i, a := range aggs {
		out[i] = cloneAggregateCall(a)
	}
	return out
}

func cloneAssignments(assigns []ir.Assignment) []ir.Assignment {
	if len(assigns) == 0 {
		return nil
	}
	out := make([]ir.Assignment, len(assigns))
	for i, a := range assigns {
		out[i] = ir.Assignment{
			Name:     a.Name,
			Segments: slices.Clone(a.Segments),
			Value:    a.Value,
		}
	}
	return out
}

func lowerAggregate(
	input LogicalNode,
	keys []ir.Assignment,
	agg *ir.Aggregate,
	grouped bool,
) (*LogicalAggregate, error) {
	if grouped && len(keys) == 0 {
		return nil, fmt.Errorf("%w: group requires at least one key", ErrInvalidPlan)
	}
	if agg == nil || len(agg.Assignments) == 0 {
		return nil, fmt.Errorf("%w: aggregate requires at least one assignment", ErrInvalidPlan)
	}

	inSchema := input.Schema()
	keyAssigns := make([]ir.Assignment, len(keys))
	intermCols := make([]ir.Column, 0, len(keys)+len(agg.Assignments))

	for i, k := range keys {
		if k.Value == nil {
			return nil, fmt.Errorf("%w: group key %d has nil expression", ErrInvalidPlan, i)
		}
		segs := k.Segments
		if len(segs) == 0 && k.Name != "" {
			segs = []string{k.Name}
		}
		keyAssigns[i] = ir.Assignment{
			Name:     k.Name,
			Segments: slices.Clone(segs),
			Value:    k.Value,
		}
		intermCols = append(intermCols, columnForExpr(k.Value, k.Name, segs, inSchema))
	}

	aggs := make([]AggregateCall, len(agg.Assignments))
	for i, a := range agg.Assignments {
		call, ok := a.Value.(*ir.Call)
		if !ok {
			return nil, fmt.Errorf(
				"%w: aggregate assignment %q must be a call, got %T",
				ErrInvalidPlan,
				a.Name,
				a.Value,
			)
		}
		minArgs, maxArgs, valid := isValidAggFunc(call.Func)
		if !valid {
			return nil, fmt.Errorf("%w: unsupported aggregate function %q", ErrInvalidPlan, call.Func)
		}
		if len(call.Args) < minArgs || len(call.Args) > maxArgs {
			return nil, fmt.Errorf(
				"%w: aggregate %q expects %d..%d arguments, got %d",
				ErrInvalidPlan, call.Func, minArgs, maxArgs, len(call.Args),
			)
		}
		for j, arg := range call.Args {
			if arg.Value == nil {
				return nil, fmt.Errorf("%w: aggregate %q argument %d is nil", ErrInvalidPlan, call.Func, j)
			}
		}

		col := columnForExpr(call, a.Name, a.Segments, inSchema)
		segs := a.Segments
		if len(segs) == 0 && a.Name != "" {
			segs = []string{a.Name}
		}
		aggs[i] = AggregateCall{
			Name:     a.Name,
			Segments: slices.Clone(segs),
			Func:     call.Func,
			Args:     slices.Clone(call.Args),
			Type:     col.Type,
			TypeName: col.TypeName,
			EnumID:   col.EnumID,
			Fields:   cloneColumns(col.Fields),
		}
		intermCols = append(intermCols, col)
	}

	postExprs := make([]ir.Expr, len(intermCols))
	for i, c := range intermCols {
		postExprs[i] = &ir.ColumnRef{
			Index:    i,
			Name:     c.Name,
			Segments: slices.Clone(c.Segments),
			Type:     c.Type,
			TypeName: c.TypeName,
			EnumID:   c.EnumID,
		}
	}

	return &LogicalAggregate{
		Child:      input,
		GroupKeys:  keyAssigns,
		Aggs:       aggs,
		PostExprs:  postExprs,
		OutputCols: intermCols,
	}, nil
}

// IsIdentityAggPostExprs reports whether postExprs are identity references to columns 0..numGroupKeys+numAggs-1.
func IsIdentityAggPostExprs(postExprs []ir.Expr, numGroupKeys, numAggs int) bool {
	total := numGroupKeys + numAggs
	if len(postExprs) != total {
		return false
	}
	for i, e := range postExprs {
		ref, ok := e.(*ir.ColumnRef)
		if !ok || len(ref.Path) > 0 || ref.Index != i {
			return false
		}
	}
	return true
}

func fuseSelectIntoAggregate(agg *LogicalAggregate, sel *ir.Select) (*LogicalAggregate, bool, error) {
	if !IsIdentityAggPostExprs(agg.PostExprs, len(agg.GroupKeys), len(agg.Aggs)) {
		return nil, false, nil
	}
	if slices.ContainsFunc(sel.Fields, exprHasRowRef) {
		return nil, false, nil
	}
	intermSchema := agg.Schema()
	numInterm := len(intermSchema)
	outCols := make([]ir.Column, len(sel.Fields))
	for i, f := range sel.Fields {
		var validErr error
		ir.WalkExpr(f, func(node ir.Expr) bool {
			if ref, ok := node.(*ir.ColumnRef); ok {
				if ref.Index < 0 || ref.Index >= numInterm {
					validErr = fmt.Errorf("%w: aggregate post-expression column index %d out of bounds [0..%d)",
						ErrInvalidPlan, ref.Index, numInterm)
					return false
				}
			}
			return true
		})
		if validErr != nil {
			return nil, false, validErr
		}
		var segs []string
		if i < len(sel.Segments) {
			segs = sel.Segments[i]
		}
		var name string
		if i < len(sel.Names) {
			name = sel.Names[i]
		}
		outCols[i] = columnForExpr(f, name, segs, intermSchema)
	}

	cp := *agg
	cp.PostExprs = slices.Clone(sel.Fields)
	cp.OutputCols = outCols
	return &cp, true, nil
}

func foldAggregate(n *LogicalAggregate, opts OptimizeOptions) (LogicalNode, error) {
	in, err := foldAndSimplify(n.Child, opts)
	if err != nil {
		return nil, err
	}
	if _, isEmpty := in.(*LogicalEmpty); isEmpty && len(n.GroupKeys) >= 1 {
		return &LogicalEmpty{Columns: cloneColumns(n.OutputCols)}, nil
	}

	newKeys := make([]ir.Assignment, len(n.GroupKeys))
	for i, k := range n.GroupKeys {
		fk, err := foldExpr(k.Value, opts.Folder, 0)
		if err != nil {
			return nil, err
		}
		newKeys[i] = ir.Assignment{
			Name:     k.Name,
			Segments: slices.Clone(k.Segments),
			Value:    fk,
		}
	}

	newAggs := make([]AggregateCall, len(n.Aggs))
	for i, a := range n.Aggs {
		cp := cloneAggregateCall(a)
		for j := range cp.Args {
			fa, err := foldExpr(cp.Args[j].Value, opts.Folder, 0)
			if err != nil {
				return nil, err
			}
			cp.Args[j].Value = fa
		}
		newAggs[i] = cp
	}

	newPost := make([]ir.Expr, len(n.PostExprs))
	for i, e := range n.PostExprs {
		fe, err := foldExpr(e, opts.Folder, 0)
		if err != nil {
			return nil, err
		}
		newPost[i] = fe
	}

	cp := *n
	cp.Child = in
	cp.GroupKeys = newKeys
	cp.Aggs = newAggs
	cp.PostExprs = newPost
	cp.OutputCols = cloneColumns(n.OutputCols)
	return &cp, nil
}

func pushFilterIntoAggregate(pred ir.Expr, agg *LogicalAggregate) LogicalNode {
	conjuncts := splitConjuncts(pred)
	var pushable, stay []ir.Expr
	for _, c := range conjuncts {
		if rewritten, ok := rewriteFilterForAggregate(c, agg); ok {
			if len(stay) == 0 || (isPureErrorFreeExpr(c) && isPureErrorFreeExpr(rewritten)) {
				pushable = append(pushable, rewritten)
				continue
			}
		}
		stay = append(stay, c)
	}
	child := agg.Child
	if len(pushable) > 0 {
		child = pushFilterDown(joinConjuncts(pushable), child)
	}
	cp := *agg
	cp.Child = child
	if len(stay) == 0 {
		return &cp
	}
	return &LogicalFilter{
		Input:     &cp,
		Predicate: joinConjuncts(stay),
	}
}

const maxAggFilterRewriteNodes = 512

func rewriteFilterForAggregate(c ir.Expr, agg *LogicalAggregate) (ir.Expr, bool) {
	if c == nil || len(agg.GroupKeys) == 0 {
		return nil, false
	}
	numKeys := len(agg.GroupKeys)
	budget := maxAggFilterRewriteNodes

	// Step 1: expand output ColumnRefs through PostExprs into (GroupKeys ++ Aggs) space.
	var expandPost func(ir.Expr, int) (ir.Expr, bool)
	expandPost = func(e ir.Expr, depth int) (ir.Expr, bool) {
		if e == nil {
			return nil, true
		}
		if depth > maxExprWalkDepth || budget <= 0 {
			return nil, false
		}
		budget--
		switch ex := e.(type) {
		case *ir.ColumnRef:
			if ex.Index < 0 || ex.Index >= len(agg.OutputCols) {
				return nil, false
			}
			if len(agg.PostExprs) == 0 {
				return ex, true
			}
			if ex.Index >= len(agg.PostExprs) {
				return nil, false
			}
			post := agg.PostExprs[ex.Index]
			if len(ex.Path) > 0 {
				target, ok := post.(*ir.ColumnRef)
				if !ok {
					return nil, false
				}
				cp := *ex
				cp.Index = target.Index
				combined := make([]int, 0, len(target.Path)+len(ex.Path))
				combined = append(combined, target.Path...)
				combined = append(combined, ex.Path...)
				cp.Path = combined
				return &cp, true
			}
			return post, true
		case *ir.RowRef, *ir.ExcludedRef:
			return nil, false
		case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
			return e, true
		default:
			okAll := true
			out, _ := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
				r, ok := expandPost(ch, depth+1)
				if !ok {
					okAll = false
					return ch, nil
				}
				return r, nil
			})
			if !okAll {
				return nil, false
			}
			return out, true
		}
	}

	mid, ok := expandPost(c, 0)
	if !ok {
		return nil, false
	}

	// Step 2: ensure mid references at least one group key and zero aggregate slots.
	usesGroupKey := false
	valid := true
	walkBudget := maxAggFilterRewriteNodes
	ir.WalkExpr(mid, func(node ir.Expr) bool {
		if walkBudget <= 0 {
			valid = false
			return false
		}
		walkBudget--
		switch ex := node.(type) {
		case *ir.ColumnRef:
			if ex.Index < 0 || ex.Index >= numKeys {
				valid = false
				return false
			}
			usesGroupKey = true
		case *ir.RowRef, *ir.ExcludedRef:
			valid = false
			return false
		}
		return true
	})
	if !valid || !usesGroupKey {
		return nil, false
	}

	// Step 3: expand group key ColumnRefs into agg.Child schema space.
	var expandKeys func(ir.Expr, int) (ir.Expr, bool)
	expandKeys = func(e ir.Expr, depth int) (ir.Expr, bool) {
		if e == nil {
			return nil, true
		}
		if depth > maxExprWalkDepth || budget <= 0 {
			return nil, false
		}
		budget--
		switch ex := e.(type) {
		case *ir.ColumnRef:
			if ex.Index < 0 || ex.Index >= numKeys {
				return nil, false
			}
			keyVal := agg.GroupKeys[ex.Index].Value
			if exprHasRowRef(keyVal) {
				return nil, false
			}
			if len(ex.Path) > 0 {
				target, ok := keyVal.(*ir.ColumnRef)
				if !ok {
					return nil, false
				}
				cp := *ex
				cp.Index = target.Index
				combined := make([]int, 0, len(target.Path)+len(ex.Path))
				combined = append(combined, target.Path...)
				combined = append(combined, ex.Path...)
				cp.Path = combined
				return &cp, true
			}
			return keyVal, true
		case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
			return e, true
		default:
			okAll := true
			out, _ := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
				r, ok := expandKeys(ch, depth+1)
				if !ok {
					okAll = false
					return ch, nil
				}
				return r, nil
			})
			if !okAll {
				return nil, false
			}
			return out, true
		}
	}

	return expandKeys(mid, 0)
}

func planAggregateNode(n *LogicalAggregate, pctx physCtx) (PhysicalNode, error) {
	in, err := toPhysical(n.Child, pctx)
	if err != nil {
		return nil, err
	}
	if _, isEmpty := in.(*PhysicalEmpty); isEmpty && len(n.GroupKeys) >= 1 {
		return &PhysicalEmpty{Columns: cloneColumns(n.OutputCols)}, nil
	}
	if len(n.GroupKeys) == 0 {
		return &PhysicalSimpleAggregate{
			Input:      in,
			Aggs:       cloneAggregateCalls(n.Aggs),
			PostExprs:  slices.Clone(n.PostExprs),
			OutputCols: cloneColumns(n.OutputCols),
		}, nil
	}
	return &PhysicalHashAggregate{
		Input:      in,
		GroupKeys:  cloneAssignments(n.GroupKeys),
		Aggs:       cloneAggregateCalls(n.Aggs),
		PostExprs:  slices.Clone(n.PostExprs),
		OutputCols: cloneColumns(n.OutputCols),
	}, nil
}

func pruneAggregateNode(
	input PhysicalNode,
	groupKeys []ir.Assignment,
	aggs []AggregateCall,
	postExprs []ir.Expr,
	outputCols []ir.Column,
	needed []bool,
) (
	newIn PhysicalNode,
	newKeys []ir.Assignment,
	newAggs []AggregateCall,
	newPost []ir.Expr,
	newCols []ir.Column,
	outMap []int,
) {
	inCols := len(input.Schema())
	childNeed := make([]bool, inCols)

	for _, gk := range groupKeys {
		collectExprColRefs(gk.Value, childNeed)
	}

	intermNeed := make([]bool, len(groupKeys)+len(aggs))
	if len(postExprs) > 0 {
		for i, e := range postExprs {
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

	for aIdx, agg := range aggs {
		if !intermNeed[len(groupKeys)+aIdx] {
			continue
		}
		if isRowCountAgg(agg) {
			continue
		}
		for _, arg := range agg.Args {
			collectExprColRefs(arg.Value, childNeed)
		}
	}

	newIn, childMap := pruneAndReindex(input, childNeed)

	newKeys = make([]ir.Assignment, len(groupKeys))
	for i, gk := range groupKeys {
		newKeys[i] = ir.Assignment{
			Name:     gk.Name,
			Segments: slices.Clone(gk.Segments),
			Value:    remapExprCols(gk.Value, childMap),
		}
	}

	intermMap := make([]int, len(groupKeys)+len(aggs))
	for k := range groupKeys {
		intermMap[k] = k
	}
	newAggs = make([]AggregateCall, 0, len(aggs))
	for aIdx, agg := range aggs {
		if !intermNeed[len(groupKeys)+aIdx] {
			intermMap[len(groupKeys)+aIdx] = -1
			continue
		}
		intermMap[len(groupKeys)+aIdx] = len(groupKeys) + len(newAggs)
		cp := cloneAggregateCall(agg)
		if !isRowCountAgg(cp) {
			for j := range cp.Args {
				cp.Args[j].Value = remapExprCols(cp.Args[j].Value, childMap)
			}
		}
		newAggs = append(newAggs, cp)
	}

	outMap = make([]int, len(outputCols))
	for i := range outMap {
		outMap[i] = -1
	}
	for i := range outputCols {
		if i < len(needed) && !needed[i] {
			continue
		}
		outMap[i] = len(newCols)
		newCols = append(newCols, cloneColumn(outputCols[i]))
		if i < len(postExprs) {
			newPost = append(newPost, remapExprCols(postExprs[i], intermMap))
		} else {
			newPost = append(newPost, &ir.ColumnRef{
				Index:    intermMap[i],
				Name:     outputCols[i].Name,
				Segments: slices.Clone(outputCols[i].Segments),
				Type:     outputCols[i].Type,
				TypeName: outputCols[i].TypeName,
				EnumID:   outputCols[i].EnumID,
			})
		}
	}
	return newIn, newKeys, newAggs, newPost, newCols, outMap
}
