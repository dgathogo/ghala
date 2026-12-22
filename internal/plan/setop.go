package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

const maxExactFloatInt float64 = 1 << 53

func isValidSetOpKind(kind string) bool {
	switch kind {
	case "append", "remove", "intersect":
		return true
	default:
		return false
	}
}

func findColumnIndexFold(cols []ir.Column, name string) int {
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

func reconcileSetOpColumn(lCol, rCol ir.Column, hasR bool) (ir.Column, error) {
	if !hasR {
		return cloneColumn(lCol), nil
	}
	preserveIdentity := func(src ir.Column) ir.Column {
		out := cloneColumn(src)
		if lCol.Name != "" {
			out.Name = lCol.Name
		}
		if len(lCol.Segments) > 0 {
			out.Segments = slices.Clone(lCol.Segments)
		}
		return out
	}

	lt, rt := lCol.Type, rCol.Type
	if lt == ir.TypeNull || lt == ir.TypeUnknown {
		return preserveIdentity(rCol), nil
	}
	if rt == ir.TypeNull || rt == ir.TypeUnknown {
		return preserveIdentity(lCol), nil
	}
	if (lt == ir.TypeInt && rt == ir.TypeFloat) || (lt == ir.TypeFloat && rt == ir.TypeInt) {
		out := preserveIdentity(lCol)
		out.Type = ir.TypeFloat
		out.TypeName = ""
		out.EnumID = 0
		out.Fields = nil
		return out, nil
	}
	if lt != rt {
		return ir.Column{}, fmt.Errorf("%w: setop column %q type mismatch (%s vs %s)",
			ErrInvalidPlan, lCol.Name, lt, rt)
	}
	if lt == ir.TypeEnum && lCol.EnumID != 0 && rCol.EnumID != 0 && lCol.EnumID != rCol.EnumID {
		return ir.Column{}, fmt.Errorf("%w: setop enum column %q mismatch (%d vs %d)",
			ErrInvalidPlan, lCol.Name, lCol.EnumID, rCol.EnumID)
	}
	if lt == ir.TypeEnum && lCol.EnumID == 0 && rCol.EnumID != 0 {
		out := cloneColumn(lCol)
		out.EnumID = rCol.EnumID
		if out.TypeName == "" && rCol.TypeName != "" {
			out.TypeName = rCol.TypeName
		}
		return out, nil
	}
	if (lt == ir.TypeComposite || lt == ir.TypeTuple) && (len(lCol.Fields) > 0 || len(rCol.Fields) > 0) {
		if len(lCol.Fields) != len(rCol.Fields) {
			return ir.Column{}, fmt.Errorf("%w: setop struct column %q field count %d != %d",
				ErrInvalidPlan, lCol.Name, len(lCol.Fields), len(rCol.Fields))
		}
		out := cloneColumn(lCol)
		for i := range lCol.Fields {
			f, err := reconcileSetOpColumn(lCol.Fields[i], rCol.Fields[i], true)
			if err != nil {
				return ir.Column{}, err
			}
			out.Fields[i] = f
		}
		return out, nil
	}
	return cloneColumn(lCol), nil
}

func alignSetOpSchemas(
	leftCols, rightCols []ir.Column,
	byName bool,
) (cols []ir.Column, leftMap, rightMap []int, err error) {
	if !byName {
		if len(leftCols) != len(rightCols) {
			return nil, nil, nil, fmt.Errorf("%w: setop requires equal column counts (%d vs %d)",
				ErrInvalidPlan, len(leftCols), len(rightCols))
		}
		cols = make([]ir.Column, len(leftCols))
		leftMap = make([]int, len(leftCols))
		rightMap = make([]int, len(leftCols))
		for i := range leftCols {
			aligned, err := reconcileSetOpColumn(leftCols[i], rightCols[i], true)
			if err != nil {
				return nil, nil, nil, err
			}
			cols[i] = aligned
			leftMap[i] = i
			rightMap[i] = i
		}
		return cols, leftMap, rightMap, nil
	}

	cols = make([]ir.Column, 0, len(leftCols)+len(rightCols))
	leftMap = make([]int, 0, len(leftCols)+len(rightCols))
	rightMap = make([]int, 0, len(leftCols)+len(rightCols))

	for li, lc := range leftCols {
		if findColumnIndexFold(cols, lc.Name) >= 0 {
			continue
		}
		ri := findColumnIndexFold(rightCols, lc.Name)
		var rc ir.Column
		hasR := ri >= 0
		if hasR {
			rc = rightCols[ri]
		}
		aligned, err := reconcileSetOpColumn(lc, rc, hasR)
		if err != nil {
			return nil, nil, nil, err
		}
		cols = append(cols, aligned)
		leftMap = append(leftMap, li)
		rightMap = append(rightMap, ri)
	}
	for ri, rc := range rightCols {
		if findColumnIndexFold(cols, rc.Name) >= 0 {
			continue
		}
		cols = append(cols, cloneColumn(rc))
		leftMap = append(leftMap, -1)
		rightMap = append(rightMap, ri)
	}
	return cols, leftMap, rightMap, nil
}

func lowerSetOp(
	left LogicalNode,
	s *ir.SetOp,
	opts OptimizeOptions,
	st lowerState,
) (LogicalNode, error) {
	if s == nil || s.Relation == nil || !isValidSetOpKind(s.Kind) {
		return nil, fmt.Errorf("%w: invalid setop node", ErrInvalidPlan)
	}
	if s.ByName && s.Kind != "append" {
		return nil, fmt.Errorf("%w: by:name is only supported on append", ErrInvalidPlan)
	}
	subSt := st
	subSt.depth++
	right, err := lowerPipeline(s.Relation, opts, subSt)
	if err != nil {
		return nil, err
	}
	cols, leftMap, rightMap, err := alignSetOpSchemas(left.Schema(), right.Schema(), s.ByName)
	if err != nil {
		return nil, err
	}
	return &LogicalSetOp{
		Kind:     s.Kind,
		ByName:   s.ByName,
		Left:     left,
		Right:    right,
		LeftMap:  leftMap,
		RightMap: rightMap,
		Columns:  cols,
	}, nil
}

func foldSetOp(n *LogicalSetOp, opts OptimizeOptions) (LogicalNode, error) {
	left, err := foldAndSimplify(n.Left, opts)
	if err != nil {
		return nil, err
	}
	right, err := foldAndSimplify(n.Right, opts)
	if err != nil {
		return nil, err
	}
	cp := *n
	cp.Left = left
	cp.Right = right
	cp.LeftMap = slices.Clone(n.LeftMap)
	cp.RightMap = slices.Clone(n.RightMap)
	cp.Columns = cloneColumns(n.Columns)
	return &cp, nil
}

func branchMatchesSetOpSchema(branchCols, outCols []ir.Column, colMap []int) bool {
	if len(branchCols) != len(outCols) || len(colMap) != len(outCols) {
		return false
	}
	for i, c := range outCols {
		if colMap[i] != i {
			return false
		}
		if !columnSchemasMatch(branchCols[i], c) {
			return false
		}
	}
	return true
}

func columnSchemasMatch(a, b ir.Column) bool {
	if a.Type != b.Type || !strings.EqualFold(a.Name, b.Name) || a.EnumID != b.EnumID || a.FieldID != b.FieldID {
		return false
	}
	if len(a.Fields) != len(b.Fields) {
		return false
	}
	for i := range a.Fields {
		if !columnSchemasMatch(a.Fields[i], b.Fields[i]) {
			return false
		}
	}
	return true
}

func buildBranchProjectionExprs(branchCols, outCols []ir.Column, colMap []int) (exprs []ir.Expr, names []string) {
	exprs = make([]ir.Expr, len(outCols))
	names = make([]string, len(outCols))
	for i, oc := range outCols {
		names[i] = oc.Name
		bIdx := colMap[i]
		if bIdx < 0 || bIdx >= len(branchCols) {
			exprs[i] = &ir.Literal{Type: ir.TypeNull, Value: nil}
			continue
		}
		bc := branchCols[bIdx]
		ref := &ir.ColumnRef{
			Index:    bIdx,
			Name:     bc.Name,
			Segments: slices.Clone(bc.Segments),
			Type:     bc.Type,
			TypeName: bc.TypeName,
			EnumID:   bc.EnumID,
		}
		if oc.Type == ir.TypeFloat && bc.Type == ir.TypeInt {
			exprs[i] = &ir.Call{
				Func: "std.as",
				Args: []ir.CallArg{{Value: ref}},
				Type: ir.TypeFloat,
			}
			continue
		}
		exprs[i] = ref
	}
	return exprs, names
}

func projectLogicalSetOpBranch(branch LogicalNode, colMap []int, outCols []ir.Column) LogicalNode {
	if branchMatchesSetOpSchema(branch.Schema(), outCols, colMap) {
		return branch
	}
	exprs, names := buildBranchProjectionExprs(branch.Schema(), outCols, colMap)
	return &LogicalProject{
		Input:   branch,
		Columns: cloneColumns(outCols),
		Exprs:   exprs,
		Names:   names,
	}
}

func projectPhysicalSetOpBranch(branch PhysicalNode, colMap []int, outCols []ir.Column) PhysicalNode {
	if branchMatchesSetOpSchema(branch.Schema(), outCols, colMap) {
		return branch
	}
	exprs, names := buildBranchProjectionExprs(branch.Schema(), outCols, colMap)
	return &PhysicalProject{
		Input:   branch,
		Columns: cloneColumns(outCols),
		Exprs:   exprs,
		Names:   names,
	}
}

func propagateEmptySetOp(n *LogicalSetOp) LogicalNode {
	left := propagateEmpty(n.Left)
	right := propagateEmpty(n.Right)

	_, leftEmpty := left.(*LogicalEmpty)
	_, rightEmpty := right.(*LogicalEmpty)

	switch n.Kind {
	case "append":
		if leftEmpty && rightEmpty {
			return &LogicalEmpty{Columns: cloneColumns(n.Columns)}
		}
		if leftEmpty {
			return projectLogicalSetOpBranch(right, n.RightMap, n.Columns)
		}
		if rightEmpty {
			return projectLogicalSetOpBranch(left, n.LeftMap, n.Columns)
		}
	case "remove":
		if leftEmpty {
			return &LogicalEmpty{Columns: cloneColumns(n.Columns)}
		}
		if rightEmpty {
			return projectLogicalSetOpBranch(left, n.LeftMap, n.Columns)
		}
	case "intersect":
		if leftEmpty || rightEmpty {
			return &LogicalEmpty{Columns: cloneColumns(n.Columns)}
		}
	}

	cp := *n
	cp.Left = left
	cp.Right = right
	cp.LeftMap = slices.Clone(n.LeftMap)
	cp.RightMap = slices.Clone(n.RightMap)
	cp.Columns = cloneColumns(n.Columns)
	return &cp
}

func pushFilterIntoSetOp(pred ir.Expr, s *LogicalSetOp) LogicalNode {
	conjuncts := splitConjuncts(pred)
	var leftPush, rightPush, stay []ir.Expr

	for _, c := range conjuncts {
		lExpr, lOK := rewriteFilterForSetOpBranch(c, s.Columns, s.LeftMap, s.Left.Schema())
		rExpr, rOK := rewriteFilterForSetOpBranch(c, s.Columns, s.RightMap, s.Right.Schema())

		canPush := false
		if lOK && rOK {
			switch s.Kind {
			case "append":
				canPush = len(stay) == 0 ||
					(isPureErrorFreeExpr(c) && isPureErrorFreeExpr(lExpr) && isPureErrorFreeExpr(rExpr))
			case "remove", "intersect":
				canPush = isPureErrorFreeExpr(c) && isPureErrorFreeExpr(lExpr) && isPureErrorFreeExpr(rExpr)
			}
		}

		if canPush {
			leftPush = append(leftPush, lExpr)
			rightPush = append(rightPush, rExpr)
		} else {
			stay = append(stay, c)
		}
	}

	optLeft := pushDownOperators(s.Left)
	if len(leftPush) > 0 {
		optLeft = applyPushedSetOpFilter(optLeft, leftPush)
	}
	optRight := pushDownOperators(s.Right)
	if len(rightPush) > 0 {
		optRight = applyPushedSetOpFilter(optRight, rightPush)
	}

	out := &LogicalSetOp{
		Kind:     s.Kind,
		ByName:   s.ByName,
		Left:     optLeft,
		Right:    optRight,
		LeftMap:  slices.Clone(s.LeftMap),
		RightMap: slices.Clone(s.RightMap),
		Columns:  cloneColumns(s.Columns),
	}
	if len(stay) == 0 {
		return out
	}
	return &LogicalFilter{
		Input:     out,
		Predicate: joinConjuncts(stay),
	}
}

func applyPushedSetOpFilter(branch LogicalNode, conjuncts []ir.Expr) LogicalNode {
	kept, empty := simplifyFilterConjuncts(conjuncts, branch, true)
	if empty {
		return &LogicalEmpty{Columns: cloneColumns(branch.Schema())}
	}
	if len(kept) == 0 {
		return branch
	}
	return pushFilterDown(joinConjuncts(kept), branch)
}

func isSafeWidenedIntComparison(conj ir.Expr, targetOutCol int) bool {
	if isNull, ok := conj.(*ir.IsNull); ok {
		if ref, ok := isNull.Expr.(*ir.ColumnRef); ok && ref.Index == targetOutCol {
			return true
		}
	}
	var op token.Type
	var lhs, rhs ir.Expr
	switch ex := conj.(type) {
	case *ir.Binary:
		op, lhs, rhs = ex.Op, ex.Left, ex.Right
	case *ir.Call:
		if tok, ok := ir.StdBinaryOp(ex.Func); ok && len(ex.Args) == 2 {
			op, lhs, rhs = tok, ex.Args[0].Value, ex.Args[1].Value
		}
	}
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return false
	}
	var other ir.Expr
	if ref, ok := lhs.(*ir.ColumnRef); ok && ref.Index == targetOutCol && len(ref.Path) == 0 {
		other = rhs
	} else if ref, ok := rhs.(*ir.ColumnRef); ok && ref.Index == targetOutCol && len(ref.Path) == 0 {
		other = lhs
	} else {
		return false
	}
	val, ok, err := exprToRecordValue(other, nil)
	if err != nil || !ok {
		return false
	}
	if val.IsNull() {
		return true
	}
	switch val.Type() {
	case record.TypeInt:
		i := val.Int64()
		return i > -(1<<53) && i < (1<<53)
	case record.TypeFloat:
		f := val.Float64()
		return !math.IsNaN(f) && !math.IsInf(f, 0) && math.Abs(f) < maxExactFloatInt
	default:
		return false
	}
}

func findFieldByID(fields []ir.Column, fieldID int) (ir.Column, bool) {
	if fieldID <= 0 {
		return ir.Column{}, false
	}
	found := false
	var match ir.Column
	for i := range fields {
		if fields[i].FieldID == fieldID {
			if found {
				return ir.Column{}, false
			}
			match = fields[i]
			found = true
		}
	}
	return match, found
}

func hasWidenedField(outCol, branchCol ir.Column, path []int) bool {
	if len(path) == 0 {
		if outCol.Type == ir.TypeFloat && branchCol.Type == ir.TypeInt {
			return true
		}
		if (outCol.Type == ir.TypeComposite || outCol.Type == ir.TypeTuple) &&
			(branchCol.Type == ir.TypeComposite || branchCol.Type == ir.TypeTuple) {
			if len(outCol.Fields) != len(branchCol.Fields) {
				return true
			}
			for i := range outCol.Fields {
				if hasWidenedField(outCol.Fields[i], branchCol.Fields[i], nil) {
					return true
				}
			}
		}
		return false
	}
	of, okOut := findFieldByID(outCol.Fields, path[0])
	bf, okBr := findFieldByID(branchCol.Fields, path[0])
	if !okOut || !okBr {
		return true
	}
	return hasWidenedField(of, bf, path[1:])
}

func rewriteFilterForSetOpBranch(
	c ir.Expr,
	outCols []ir.Column,
	colMap []int,
	branchCols []ir.Column,
) (ir.Expr, bool) {
	if c == nil {
		return nil, true
	}

	// Guard widened int -> float columns against 2^53 rounding / int64 overflow divergence.
	widenedBlocked := false
	ir.WalkExpr(c, func(node ir.Expr) bool {
		ref, ok := node.(*ir.ColumnRef)
		if !ok {
			return true
		}
		if ref.Index < 0 || ref.Index >= len(outCols) || ref.Index >= len(colMap) {
			widenedBlocked = true
			return false
		}
		bIdx := colMap[ref.Index]
		if bIdx >= 0 && bIdx < len(branchCols) &&
			hasWidenedField(outCols[ref.Index], branchCols[bIdx], ref.Path) {
			if len(ref.Path) > 0 || !isSafeWidenedIntComparison(c, ref.Index) {
				widenedBlocked = true
				return false
			}
		}
		return true
	})
	if widenedBlocked {
		return nil, false
	}

	var rewrite func(ir.Expr) (ir.Expr, bool)
	rewrite = func(e ir.Expr) (ir.Expr, bool) {
		if e == nil {
			return nil, true
		}
		switch ex := e.(type) {
		case *ir.ColumnRef:
			if ex.Index < 0 || ex.Index >= len(colMap) {
				return nil, false
			}
			bIdx := colMap[ex.Index]
			if bIdx < 0 {
				if len(ex.Path) > 0 {
					return nil, false
				}
				return &ir.Literal{Type: ir.TypeNull, Value: nil}, true
			}
			if bIdx >= len(branchCols) {
				return nil, false
			}
			bc := branchCols[bIdx]
			cp := *ex
			cp.Index = bIdx
			cp.Name = bc.Name
			cp.Segments = slices.Clone(bc.Segments)
			cp.Type = bc.Type
			cp.TypeName = bc.TypeName
			cp.EnumID = bc.EnumID
			return &cp, true
		case *ir.RowRef, *ir.ExcludedRef:
			return nil, false
		case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
			return e, true
		default:
			okAll := true
			out, _ := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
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
	return rewrite(c)
}

func planSetOpNode(n *LogicalSetOp, pctx physCtx) (PhysicalNode, error) {
	leftPhys, err := toPhysical(n.Left, pctx)
	if err != nil {
		return nil, err
	}
	rightPhys, err := toPhysical(n.Right, pctx)
	if err != nil {
		return nil, err
	}

	_, leftEmpty := leftPhys.(*PhysicalEmpty)
	_, rightEmpty := rightPhys.(*PhysicalEmpty)

	switch n.Kind {
	case "append":
		if leftEmpty && rightEmpty {
			return &PhysicalEmpty{Columns: cloneColumns(n.Columns)}, nil
		}
		if leftEmpty {
			return projectPhysicalSetOpBranch(rightPhys, n.RightMap, n.Columns), nil
		}
		if rightEmpty {
			return projectPhysicalSetOpBranch(leftPhys, n.LeftMap, n.Columns), nil
		}
	case "remove":
		if leftEmpty {
			return &PhysicalEmpty{Columns: cloneColumns(n.Columns)}, nil
		}
		if rightEmpty {
			return projectPhysicalSetOpBranch(leftPhys, n.LeftMap, n.Columns), nil
		}
	case "intersect":
		if leftEmpty || rightEmpty {
			return &PhysicalEmpty{Columns: cloneColumns(n.Columns)}, nil
		}
	}

	return &PhysicalSetOp{
		Kind:     n.Kind,
		ByName:   n.ByName,
		Left:     leftPhys,
		Right:    rightPhys,
		LeftMap:  slices.Clone(n.LeftMap),
		RightMap: slices.Clone(n.RightMap),
		Columns:  cloneColumns(n.Columns),
	}, nil
}

func pruneSetOpNode(n *PhysicalSetOp, needed []bool) (PhysicalNode, []int) {
	numOut := len(n.Columns)
	outNeed := make([]bool, numOut)
	if n.Kind == "remove" || n.Kind == "intersect" {
		// Remove and Intersect MUST retain all equality-determining columns on both branches.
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

	newLeft, leftMap := pruneAndReindex(n.Left, leftNeed)
	newRight, rightMap := pruneAndReindex(n.Right, rightNeed)

	outMap := make([]int, numOut)
	newLeftMap := make([]int, 0, numOut)
	newRightMap := make([]int, 0, numOut)
	newCols := make([]ir.Column, 0, numOut)

	for i := range numOut {
		if !outNeed[i] {
			outMap[i] = -1
			continue
		}
		outMap[i] = len(newCols)
		newCols = append(newCols, cloneColumn(n.Columns[i]))
		if n.LeftMap[i] >= 0 && n.LeftMap[i] < len(leftMap) {
			newLeftMap = append(newLeftMap, leftMap[n.LeftMap[i]])
		} else {
			newLeftMap = append(newLeftMap, -1)
		}
		if n.RightMap[i] >= 0 && n.RightMap[i] < len(rightMap) {
			newRightMap = append(newRightMap, rightMap[n.RightMap[i]])
		} else {
			newRightMap = append(newRightMap, -1)
		}
	}

	return &PhysicalSetOp{
		Kind:     n.Kind,
		ByName:   n.ByName,
		Left:     newLeft,
		Right:    newRight,
		LeftMap:  newLeftMap,
		RightMap: newRightMap,
		Columns:  newCols,
	}, outMap
}
