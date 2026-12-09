package plan

import (
	"fmt"
	"math"
	"slices"

	"ghala.dev/internal/prql"
)

func isValidWindowFunc(fn string) (arityMin, arityMax int, isAgg, ok bool) {
	switch fn {
	case "std.row_number", "std.rank", "std.rank_dense":
		return 0, 0, false, true
	case "std.first", "std.last":
		return 1, 1, false, true
	case "std.lag", "std.lead":
		return 1, 3, false, true
	default:
		minA, maxA, valid := isValidAggFunc(fn)
		return minA, maxA, valid, valid
	}
}

func isRowCountWindowCall(call WindowCall) bool {
	if call.Func != "std.count" {
		return false
	}
	if len(call.Args) == 0 {
		return true
	}
	_, isRow := call.Args[0].Value.(*prql.RowRef)
	return isRow
}

func cloneWindowFrame(f *prql.WindowFrame) *prql.WindowFrame {
	if f == nil {
		return nil
	}
	cp := &prql.WindowFrame{Kind: f.Kind}
	if f.Start != nil {
		v := *f.Start
		cp.Start = &v
	}
	if f.End != nil {
		v := *f.End
		cp.End = &v
	}
	return cp
}

func cloneWindowCall(c WindowCall) WindowCall {
	cp := c
	cp.Segments = slices.Clone(c.Segments)
	cp.Fields = cloneColumns(c.Fields)
	if len(c.Args) > 0 {
		cp.Args = make([]prql.CallArg, len(c.Args))
		copy(cp.Args, c.Args)
	}
	return cp
}

func cloneWindowCalls(calls []WindowCall) []WindowCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]WindowCall, len(calls))
	for i, c := range calls {
		out[i] = cloneWindowCall(c)
	}
	return out
}

func cloneWindowOutputs(outs []WindowOutput) []WindowOutput {
	if len(outs) == 0 {
		return nil
	}
	out := make([]WindowOutput, len(outs))
	for i, o := range outs {
		out[i] = WindowOutput{
			Column:     cloneColumn(o.Column),
			InputCol:   o.InputCol,
			CallIdx:    o.CallIdx,
			ScalarExpr: o.ScalarExpr,
		}
	}
	return out
}

func cloneSortFields(fields []prql.SortField) []prql.SortField {
	if len(fields) == 0 {
		return nil
	}
	out := make([]prql.SortField, len(fields))
	copy(out, fields)
	return out
}

func validateWindowFrame(f *prql.WindowFrame, orderLen int) error {
	if f == nil {
		return nil
	}
	switch f.Kind {
	case prql.FrameRows:
		for _, bound := range []*float64{f.Start, f.End} {
			if bound == nil {
				continue
			}
			if math.IsNaN(*bound) || math.IsInf(*bound, 0) || *bound != math.Trunc(*bound) {
				return fmt.Errorf("%w: rows window frame bound %v must be a finite integer", ErrInvalidPlan, *bound)
			}
		}
	case prql.FrameRange:
		hasNonZero := false
		for _, bound := range []*float64{f.Start, f.End} {
			if bound == nil {
				continue
			}
			if math.IsNaN(*bound) || math.IsInf(*bound, 0) {
				return fmt.Errorf("%w: range window frame bound %v must be finite", ErrInvalidPlan, *bound)
			}
			if *bound != 0 {
				hasNonZero = true
			}
		}
		if hasNonZero && orderLen != 1 {
			return fmt.Errorf("%w: range window frame with non-zero offset requires 1 order field, got %d",
				ErrInvalidPlan, orderLen)
		}
	default:
		return fmt.Errorf("%w: unsupported window frame kind %d", ErrInvalidPlan, f.Kind)
	}
	return nil
}

func findWindowOutputBySegments(outputs []WindowOutput, segs []string) int {
	if len(segs) == 0 {
		return -1
	}
	cols := make([]prql.Column, len(outputs))
	for i, o := range outputs {
		cols[i] = o.Column
	}
	return findColumnBySegments(cols, segs)
}

func lowerWindow(
	input LogicalNode,
	keys []prql.Assignment,
	win *prql.Window,
	includeRowKey bool,
) (*LogicalWindow, error) {
	if win == nil || len(win.Assignments) == 0 {
		return nil, fmt.Errorf("%w: window requires at least one assignment", ErrInvalidPlan)
	}
	if err := validateWindowFrame(win.Frame, len(win.Order)); err != nil {
		return nil, err
	}

	inSchema := input.Schema()
	hasRK := includeRowKey && len(inSchema) > 0 && inSchema[len(inSchema)-1].Name == rowKeyColName
	keyAssigns := make([]prql.Assignment, len(keys))
	for i, k := range keys {
		if k.Value == nil {
			return nil, fmt.Errorf("%w: window partition key %d has nil expression", ErrInvalidPlan, i)
		}
		segs := k.Segments
		if len(segs) == 0 && k.Name != "" {
			segs = []string{k.Name}
		}
		keyAssigns[i] = prql.Assignment{
			Name:     k.Name,
			Segments: slices.Clone(segs),
			Value:    k.Value,
		}
	}

	for i, sf := range win.Order {
		if sf.Expr == nil {
			return nil, fmt.Errorf("%w: window order field %d has nil expression", ErrInvalidPlan, i)
		}
	}

	outputs := make([]WindowOutput, len(inSchema))
	for i, c := range inSchema {
		outputs[i] = WindowOutput{
			Column:   cloneColumn(c),
			InputCol: i,
			CallIdx:  -1,
		}
	}

	var calls []WindowCall
	for _, a := range win.Assignments {
		if a.Value == nil {
			return nil, fmt.Errorf("%w: window assignment %q has nil value", ErrInvalidPlan, a.Name)
		}
		segs := a.Segments
		if len(segs) == 0 && a.Name != "" {
			segs = []string{a.Name}
		}

		var outEntry WindowOutput
		if call, isCall := a.Value.(*prql.Call); isCall {
			if minA, maxA, _, valid := isValidWindowFunc(call.Func); valid {
				if len(call.Args) < minA || len(call.Args) > maxA {
					return nil, fmt.Errorf("%w: window function %q expects %d..%d arguments, got %d",
						ErrInvalidPlan, call.Func, minA, maxA, len(call.Args))
				}
				for j, arg := range call.Args {
					if arg.Value == nil {
						return nil, fmt.Errorf("%w: window function %q argument %d is nil",
							ErrInvalidPlan, call.Func, j)
					}
				}
				if (call.Func == "std.lag" || call.Func == "std.lead") && len(call.Args) >= 2 {
					if offVal, isConst, isNull, err := foldIntBound(call.Args[1].Value, nil); err != nil {
						return nil, err
					} else if isConst && (isNull || offVal < 0) {
						return nil, fmt.Errorf("%w: %s offset must be a non-negative integer",
							ErrInvalidPlan, call.Func)
					}
				}
				col := columnForExpr(call, a.Name, segs, inSchema)
				if (call.Func == "std.lag" || call.Func == "std.lead") && len(call.Args) == 3 {
					defCol := columnForExpr(call.Args[2].Value, a.Name, segs, inSchema)
					aligned, err := reconcileSetOpColumn(col, defCol, true)
					if err != nil {
						return nil, err
					}
					col = aligned
				}
				callIdx := len(calls)
				calls = append(calls, WindowCall{
					Name:     a.Name,
					Segments: slices.Clone(segs),
					Func:     call.Func,
					Args:     slices.Clone(call.Args),
					Type:     col.Type,
					TypeName: col.TypeName,
					EnumID:   col.EnumID,
					Fields:   cloneColumns(col.Fields),
				})
				outEntry = WindowOutput{
					Column:   col,
					InputCol: -1,
					CallIdx:  callIdx,
				}
				goto placeOutput
			}
		}

		outEntry = WindowOutput{
			Column:     columnForExpr(a.Value, a.Name, segs, inSchema),
			InputCol:   -1,
			CallIdx:    -1,
			ScalarExpr: a.Value,
		}

	placeOutput:
		searchEnd := len(outputs)
		if hasRK && searchEnd > 0 {
			searchEnd--
		}
		if idx := findWindowOutputBySegments(outputs[:searchEnd], segs); idx >= 0 {
			outputs[idx] = outEntry
		} else if hasRK && len(outputs) > 0 {
			outputs = slices.Insert(outputs, len(outputs)-1, outEntry)
		} else {
			outputs = append(outputs, outEntry)
		}
	}

	outCols := make([]prql.Column, len(outputs))
	for i, o := range outputs {
		outCols[i] = cloneColumn(o.Column)
	}

	return &LogicalWindow{
		Child:         input,
		PartitionKeys: keyAssigns,
		OrderBy:       cloneSortFields(win.Order),
		Frame:         cloneWindowFrame(win.Frame),
		Calls:         calls,
		Outputs:       outputs,
		OutputCols:    outCols,
	}, nil
}

func foldWindow(n *LogicalWindow, opts OptimizeOptions) (LogicalNode, error) {
	in, err := foldAndSimplify(n.Child, opts)
	if err != nil {
		return nil, err
	}
	if _, isEmpty := in.(*LogicalEmpty); isEmpty {
		return &LogicalEmpty{Columns: cloneColumns(n.OutputCols)}, nil
	}

	newKeys := make([]prql.Assignment, len(n.PartitionKeys))
	for i, k := range n.PartitionKeys {
		fk, err := foldExpr(k.Value, opts.Folder, 0)
		if err != nil {
			return nil, err
		}
		newKeys[i] = prql.Assignment{
			Name:     k.Name,
			Segments: slices.Clone(k.Segments),
			Value:    fk,
		}
	}

	newCalls := make([]WindowCall, len(n.Calls))
	for i, c := range n.Calls {
		cp := cloneWindowCall(c)
		for j := range cp.Args {
			fa, err := foldExpr(cp.Args[j].Value, opts.Folder, 0)
			if err != nil {
				return nil, err
			}
			cp.Args[j].Value = fa
		}
		newCalls[i] = cp
	}

	newOuts := cloneWindowOutputs(n.Outputs)
	for i := range newOuts {
		if newOuts[i].ScalarExpr != nil {
			fe, err := foldExpr(newOuts[i].ScalarExpr, opts.Folder, 0)
			if err != nil {
				return nil, err
			}
			newOuts[i].ScalarExpr = fe
		}
	}

	cp := *n
	cp.Child = in
	cp.PartitionKeys = newKeys
	cp.OrderBy = cloneSortFields(n.OrderBy)
	cp.Frame = cloneWindowFrame(n.Frame)
	cp.Calls = newCalls
	cp.Outputs = newOuts
	cp.OutputCols = cloneColumns(n.OutputCols)
	return &cp, nil
}

func pushFilterIntoWindow(pred prql.Expr, win *LogicalWindow) LogicalNode {
	conjuncts := splitConjuncts(pred)
	var pushable, stay []prql.Expr
	for _, c := range conjuncts {
		if rewritten, ok := rewriteFilterForWindow(c, win); ok {
			if len(stay) == 0 || (isPureErrorFreeExpr(c) && isPureErrorFreeExpr(rewritten)) {
				pushable = append(pushable, rewritten)
				continue
			}
		}
		stay = append(stay, c)
	}
	child := win.Child
	if len(pushable) > 0 {
		child = pushFilterDown(joinConjuncts(pushable), child)
	}
	cp := *win
	cp.Child = child
	if len(stay) == 0 {
		return &cp
	}
	return &LogicalFilter{
		Input:     &cp,
		Predicate: joinConjuncts(stay),
	}
}

func rewriteFilterForWindow(c prql.Expr, win *LogicalWindow) (prql.Expr, bool) {
	if c == nil || len(win.PartitionKeys) == 0 {
		return nil, false
	}

	var partRefs []*prql.ColumnRef
	for _, pk := range win.PartitionKeys {
		if ref, ok := pk.Value.(*prql.ColumnRef); ok {
			partRefs = append(partRefs, ref)
		}
	}
	if len(partRefs) == 0 {
		return nil, false
	}

	isPartKeyRef := func(inIdx int, path []int) bool {
		for _, pk := range partRefs {
			if pk.Index != inIdx {
				continue
			}
			if len(pk.Path) == 0 || slices.Equal(pk.Path, path) {
				return true
			}
		}
		return false
	}

	usesPartKey := false
	var rewrite func(prql.Expr) (prql.Expr, bool)
	rewrite = func(e prql.Expr) (prql.Expr, bool) {
		if e == nil {
			return nil, true
		}
		switch ex := e.(type) {
		case *prql.ColumnRef:
			if ex.Index < 0 || ex.Index >= len(win.Outputs) {
				return nil, false
			}
			out := win.Outputs[ex.Index]
			if out.InputCol < 0 {
				return nil, false
			}
			if !isPartKeyRef(out.InputCol, ex.Path) {
				return nil, false
			}
			usesPartKey = true
			cp := *ex
			cp.Index = out.InputCol
			return &cp, true
		case *prql.RowRef, *prql.ExcludedRef:
			return nil, false
		case *prql.Literal, *prql.BlobLit, *prql.EnumRef, *prql.Param:
			return e, true
		default:
			okAll := true
			out, _ := mapExprChildren(e, func(ch prql.Expr) (prql.Expr, error) {
				r, ok := rewrite(ch)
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

	rewritten, ok := rewrite(c)
	if !ok || !usesPartKey {
		return nil, false
	}
	return rewritten, true
}

func planWindowNode(n *LogicalWindow, opts OptimizeOptions) (PhysicalNode, error) {
	in, err := toPhysical(n.Child, opts)
	if err != nil {
		return nil, err
	}
	if _, isEmpty := in.(*PhysicalEmpty); isEmpty {
		return &PhysicalEmpty{Columns: cloneColumns(n.OutputCols)}, nil
	}
	return &PhysicalWindow{
		Input:         in,
		PartitionKeys: cloneAssignments(n.PartitionKeys),
		OrderBy:       cloneSortFields(n.OrderBy),
		Frame:         cloneWindowFrame(n.Frame),
		Calls:         cloneWindowCalls(n.Calls),
		Outputs:       cloneWindowOutputs(n.Outputs),
		OutputCols:    cloneColumns(n.OutputCols),
	}, nil
}

func pruneWindowNode(n *PhysicalWindow, needed []bool) (PhysicalNode, []int) {
	inCols := len(n.Input.Schema())
	childNeed := make([]bool, inCols)

	for _, pk := range n.PartitionKeys {
		collectExprColRefs(pk.Value, childNeed)
	}
	for _, sf := range n.OrderBy {
		collectExprColRefs(sf.Expr, childNeed)
	}

	callNeed := make([]bool, len(n.Calls))
	for i, out := range n.Outputs {
		if i < len(needed) && !needed[i] {
			continue
		}
		if out.InputCol >= 0 && out.InputCol < inCols {
			childNeed[out.InputCol] = true
		}
		if out.CallIdx >= 0 && out.CallIdx < len(n.Calls) {
			callNeed[out.CallIdx] = true
		}
		if out.ScalarExpr != nil {
			collectExprColRefs(out.ScalarExpr, childNeed)
		}
	}

	for cIdx, call := range n.Calls {
		if !callNeed[cIdx] {
			continue
		}
		if isRowCountWindowCall(call) {
			continue
		}
		for _, arg := range call.Args {
			collectExprColRefs(arg.Value, childNeed)
		}
	}

	newIn, childMap := pruneAndReindex(n.Input, childNeed)

	newKeys := make([]prql.Assignment, len(n.PartitionKeys))
	for i, pk := range n.PartitionKeys {
		newKeys[i] = prql.Assignment{
			Name:     pk.Name,
			Segments: slices.Clone(pk.Segments),
			Value:    remapExprCols(pk.Value, childMap),
		}
	}

	newOrder := make([]prql.SortField, len(n.OrderBy))
	for i, sf := range n.OrderBy {
		newOrder[i] = prql.SortField{
			Expr: remapExprCols(sf.Expr, childMap),
			Desc: sf.Desc,
		}
	}

	callMap := make([]int, len(n.Calls))
	newCalls := make([]WindowCall, 0, len(n.Calls))
	for i, call := range n.Calls {
		if !callNeed[i] {
			callMap[i] = -1
			continue
		}
		callMap[i] = len(newCalls)
		cp := cloneWindowCall(call)
		if !isRowCountWindowCall(cp) {
			for j := range cp.Args {
				cp.Args[j].Value = remapExprCols(cp.Args[j].Value, childMap)
			}
		}
		newCalls = append(newCalls, cp)
	}

	outMap := make([]int, len(n.Outputs))
	var newOuts []WindowOutput
	var newCols []prql.Column
	for i, out := range n.Outputs {
		if i < len(needed) && !needed[i] {
			outMap[i] = -1
			continue
		}
		outMap[i] = len(newOuts)
		newOut := WindowOutput{
			Column:   cloneColumn(out.Column),
			InputCol: -1,
			CallIdx:  -1,
		}
		if out.InputCol >= 0 && out.InputCol < len(childMap) {
			newOut.InputCol = childMap[out.InputCol]
		}
		if out.CallIdx >= 0 && out.CallIdx < len(callMap) {
			newOut.CallIdx = callMap[out.CallIdx]
		}
		if out.ScalarExpr != nil {
			newOut.ScalarExpr = remapExprCols(out.ScalarExpr, childMap)
		}
		newOuts = append(newOuts, newOut)
		newCols = append(newCols, cloneColumn(out.Column))
	}

	return &PhysicalWindow{
		Input:         newIn,
		PartitionKeys: newKeys,
		OrderBy:       newOrder,
		Frame:         cloneWindowFrame(n.Frame),
		Calls:         newCalls,
		Outputs:       newOuts,
		OutputCols:    newCols,
	}, outMap
}
