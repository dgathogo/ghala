package exec

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// joinReorderThreshold is the fractional cost gap a reordered inner-join chain
// must beat the written order by before the planner reorders it (T5.5's stability
// policy). Reordering inserts a projection that restores the written column
// order, so a marginal win is not worth the extra operator; the threshold keeps
// the written order unless the estimated saving is real.
const joinReorderThreshold = 0.1

// joinRunNode is one relation in a reorderable chain of inner joins. Node 0 is
// the source; node i (i >= 1) is the relation joined by joins[i-1].
type joinRunNode struct {
	width  int
	schema []string
	op     Operator
	rows   int
	offset int // offset of the node's columns in the written frame
}

// joinRun is a maximal chain of consecutive inner joins the planner may reorder.
// joins[i] joins node i+1 onto the accumulated left side, and its condition is
// resolved against the written frame [node0..node_{i+1}].
type joinRun struct {
	nodes    []joinRunNode
	joins    []*prql.Join
	sessions *table.SessionSet
}

// reorderInnerJoinRun reorders a run of consecutive inner joins when a cheaper
// left-deep order exists (T5.4). It returns the reordered operator, the number of
// transforms it consumed, and ok=false when the run is too short, a condition
// cannot be remapped, or the written order is already cheapest — in which case
// the caller keeps its per-join handling.
//
// The source relation stays the driving leaf; only the joined relations are
// reordered. The output frame is projected back to the written column order, so
// the transforms after the run (and the result's column order) are unaffected.
func reorderInnerJoinRun(
	currentOp Operator,
	rest []prql.Transform,
	provider table.Provider,
	projections planProjections,
	sessions *table.SessionSet,
	params []any,
) (Operator, int, bool, error) {
	run, err := collectInnerJoinRun(currentOp, rest, provider, projections, sessions)
	if err != nil {
		return nil, 0, false, err
	}
	if run == nil {
		return nil, 0, false, nil
	}
	order, ok := run.chooseOrder()
	if !ok {
		return nil, 0, false, nil
	}
	op, err := run.build(order, params)
	if err != nil {
		return nil, 0, false, err
	}
	return op, len(run.joins), true, nil
}

// collectInnerJoinRun gathers the maximal run of consecutive inner joins at the
// head of rest and the relation each joins, or nil when the run is shorter than
// two joins (nothing to reorder) or a condition cannot be remapped. Each joined
// relation is scanned once here, so the reordered tree reuses the scans.
func collectInnerJoinRun(
	currentOp Operator,
	rest []prql.Transform,
	provider table.Provider,
	projections planProjections,
	sessions *table.SessionSet,
) (*joinRun, error) {
	var joins []*prql.Join
	for _, t := range rest {
		j, ok := t.(*prql.Join)
		if !ok || j.On == nil || !isInnerJoinSide(j.Side) {
			break
		}
		joins = append(joins, j)
	}
	if len(joins) < 2 {
		return nil, nil
	}
	// A whole-row reference (`this`/`that`) names a contiguous run of columns that
	// a reorder can split, so a condition that uses one keeps the written order.
	for _, j := range joins {
		if containsRowRef(j.On) {
			return nil, nil
		}
	}

	rows, ok := estimateRows(currentOp)
	if !ok {
		return nil, nil
	}
	nodes := make([]joinRunNode, len(joins)+1)
	nodes[0] = joinRunNode{
		width:  len(currentOp.Schema()),
		schema: currentOp.Schema(),
		op:     currentOp,
		rows:   rows,
	}
	offset := nodes[0].width
	for i, j := range joins {
		view, err := provider.GetTable(j.Table)
		if err != nil {
			return nil, err
		}
		scan := NewTableScanOperator(j.Table, view)
		scan.Project = projections.innerProjection(j.Table)
		scan.Sessions = sessions
		nodes[i+1] = joinRunNode{
			width:  len(j.Columns),
			schema: joinFrameNames(j),
			op:     scan,
			rows:   view.RowCount(),
			offset: offset,
		}
		offset += nodes[i+1].width
	}
	return &joinRun{nodes: nodes, joins: joins, sessions: sessions}, nil
}

// chooseOrder returns the left-deep order the greedy picks, or ok=false when the
// written order is already within the reorder threshold. The source (node 0) is
// always the driving leaf; the greedy adds, at each step, the cheapest relation
// whose condition references only relations already placed, so every step's
// condition is valid against the frame it is applied to.
func (jr *joinRun) chooseOrder() ([]int, bool) {
	n := len(jr.nodes)
	dep := make([]map[int]bool, n)
	for r := 1; r < n; r++ {
		dep[r] = jr.dependencies(r)
	}

	order := make([]int, 0, n)
	order = append(order, 0)
	placed := map[int]bool{0: true}
	treeRows := jr.nodes[0].rows
	for len(order) < n {
		best := -1
		bestCost := math.MaxInt
		for r := 1; r < n; r++ {
			if placed[r] || !subset(dep[r], placed) {
				continue
			}
			if cost := jr.stepRows(treeRows, r, placed); cost < bestCost {
				best, bestCost = r, cost
			}
		}
		if best < 0 {
			return nil, false
		}
		order = append(order, best)
		placed[best] = true
		treeRows = bestCost
	}

	greedy := jr.orderCost(order)
	written := jr.orderCost(writtenOrder(n))
	if float64(greedy) >= float64(written)*(1-joinReorderThreshold) {
		return nil, false
	}
	return order, true
}

// dependencies returns the nodes the condition of join r-1 references, other than
// node r itself: the relations that must already be placed before r can be added.
func (jr *joinRun) dependencies(r int) map[int]bool {
	dep := map[int]bool{}
	collectRefs(jr.joins[r-1].On, func(idx int) {
		if node, _, ok := jr.locate(idx); ok && node != r {
			dep[node] = true
		}
	})
	return dep
}

// orderCost estimates the total cost of a left-deep order: the sum of the
// intermediate result sizes, each the product of the two sides' estimates divided
// by the join's distinct-key divisor.
func (jr *joinRun) orderCost(order []int) int {
	placed := make(map[int]bool, len(order))
	treeRows := 0
	total := 0
	for p, r := range order {
		if p == 0 {
			placed[r] = true
			treeRows = jr.nodes[r].rows
			continue
		}
		step := jr.stepRows(treeRows, r, placed)
		total = cappedAdd(total, step)
		treeRows = step
		placed[r] = true
	}
	return total
}

// stepRows estimates the rows joining node r onto the placed tree emits: the
// product of the two sides' estimates, divided by the condition's distinct-key
// divisor when its equality keys are indexed (T5.3's estimate, applied to a
// candidate step).
func (jr *joinRun) stepRows(treeRows, r int, placed map[int]bool) int {
	product := cappedMul(treeRows, jr.nodes[r].rows)
	if product == 0 {
		return 0
	}
	if div := jr.stepDivisor(r, placed); div > 1 {
		return max(1, product/div)
	}
	return product
}

// stepDivisor returns the divisor for joining node r onto placed: the product
// over the condition's cross-side equalities between node r and a placed node of
// max(distinct), for keys whose two columns are each served by a single-column
// index. It is 1 when no key qualifies, so the step keeps the product bound.
func (jr *joinRun) stepDivisor(r int, placed map[int]bool) int {
	div := 1
	for _, c := range flattenAnd(jr.joins[r-1].On) {
		bin, ok := c.(*prql.Binary)
		if !ok || bin.Op != token.TokenEq {
			continue
		}
		lref, lok := columnRefKey(bin.Left)
		rref, rok := columnRefKey(bin.Right)
		if !lok || !rok {
			continue
		}
		ln, ll, lok2 := jr.locate(lref.Index)
		rn, rl, rok2 := jr.locate(rref.Index)
		if !lok2 || !rok2 {
			continue
		}
		var rLocal, pNode, pLocal int
		switch {
		case ln == r && placed[rn]:
			rLocal, pNode, pLocal = ll, rn, rl
		case rn == r && placed[ln]:
			rLocal, pNode, pLocal = rl, ln, ll
		default:
			continue
		}
		rd, ok := columnDistinct(jr.nodes[r].op, rLocal)
		if !ok {
			continue
		}
		pd, ok := columnDistinct(jr.nodes[pNode].op, pLocal)
		if !ok {
			continue
		}
		if d := max(rd, pd); d > 1 {
			div = cappedMul(div, d)
		}
	}
	return div
}

// build assembles the reordered left-deep tree and projects its frame back to the
// written column order. Each join's condition is remapped from the written frame
// to the reordered frame the join is applied against.
func (jr *joinRun) build(order []int, params []any) (Operator, error) {
	n := len(jr.nodes)
	roff := make([]int, n)
	totalWidth := 0
	for _, r := range order {
		roff[r] = totalWidth
		totalWidth += jr.nodes[r].width
	}
	remap := func(idx int) int {
		node, local, ok := jr.locate(idx)
		if !ok {
			return idx
		}
		return roff[node] + local
	}

	tree := jr.nodes[order[0]].op
	for p := 1; p < n; p++ {
		r := order[p]
		j := jr.joins[r-1]
		scan, ok := jr.nodes[r].op.(*TableScanOperator)
		if !ok {
			return nil, fmt.Errorf("join run node %d is not a scan", r)
		}
		prefix := j.Table
		if j.Alias != "" {
			prefix = j.Alias
		}
		joinOp, err := buildJoinOperator(tree, scan, prefix, remapExpr(j.On, remap), j.Side, params)
		if err != nil {
			return nil, err
		}
		applySessions(joinOp, jr.sessions)
		tree = joinOp
	}

	fields := make([]prql.Expr, totalWidth)
	names := make([]string, totalWidth)
	for wp := range totalWidth {
		node, local, ok := jr.locate(wp)
		if !ok {
			return nil, fmt.Errorf("join run frame index %d is out of range", wp)
		}
		name := jr.nodes[node].schema[local]
		fields[wp] = &prql.ColumnRef{Index: roff[node] + local, Name: name}
		names[wp] = name
	}
	return NewProjectOperator(tree, fields, names, params), nil
}

// locate returns the node whose written-frame columns contain idx and the
// column's index within that node.
func (jr *joinRun) locate(idx int) (node, local int, ok bool) {
	for r, n := range slices.Backward(jr.nodes) {
		if idx >= n.offset {
			local := idx - n.offset
			if local < n.width {
				return r, local, true
			}
			return 0, 0, false
		}
	}
	return 0, 0, false
}

// isInnerJoinSide reports whether a join side may be reordered: only an inner
// join preserves no side, so only its order is free.
func isInnerJoinSide(side string) bool {
	switch strings.ToLower(side) {
	case "", "inner":
		return true
	default:
		return false
	}
}

// joinFrameNames returns the frame names a join appends: the joined relation's
// columns in the resolver's prefixed order.
func joinFrameNames(j *prql.Join) []string {
	names := make([]string, len(j.Columns))
	for i, c := range j.Columns {
		names[i] = c.Name
	}
	return names
}

// subset reports whether every key of dep is in set.
func subset(dep, set map[int]bool) bool {
	for k := range dep {
		if !set[k] {
			return false
		}
	}
	return true
}

// writtenOrder returns the identity order [0, 1, ..., n-1].
func writtenOrder(n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return order
}

// containsRowRef reports whether e references a whole row (`this`/`that`).
func containsRowRef(e prql.Expr) bool {
	switch ex := e.(type) {
	case nil:
		return false
	case *prql.RowRef:
		return true
	case *prql.Unary:
		return containsRowRef(ex.Expr)
	case *prql.Binary:
		return containsRowRef(ex.Left) || containsRowRef(ex.Right)
	case *prql.IsNull:
		return containsRowRef(ex.Expr)
	case *prql.Call:
		for _, a := range ex.Args {
			if containsRowRef(a.Value) {
				return true
			}
		}
	case *prql.FString:
		for _, p := range ex.Parts {
			if containsRowRef(p.Expr) {
				return true
			}
		}
	case *prql.Array:
		return slices.ContainsFunc(ex.Items, containsRowRef)
	case *prql.Tuple:
		for _, f := range ex.Fields {
			if containsRowRef(f.Value) {
				return true
			}
		}
	case *prql.Range:
		return containsRowRef(ex.Start) || containsRowRef(ex.End)
	case *prql.Case:
		for _, b := range ex.Branches {
			if containsRowRef(b.Condition) || containsRowRef(b.Value) {
				return true
			}
		}
	}
	return false
}

// remapExpr returns a copy of e with every column reference's frame index passed
// through remap. It is the reorder's frame translation: the condition is resolved
// against the written frame, and the reordered tree applies it against a
// permutation of that frame.
func remapExpr(e prql.Expr, remap func(int) int) prql.Expr {
	switch ex := e.(type) {
	case nil:
		return nil
	case *prql.ColumnRef:
		c := *ex
		c.Index = remap(ex.Index)
		return &c
	case *prql.Unary:
		return &prql.Unary{Expr: remapExpr(ex.Expr, remap), Op: ex.Op, Type: ex.Type}
	case *prql.Binary:
		return &prql.Binary{
			Left:  remapExpr(ex.Left, remap),
			Right: remapExpr(ex.Right, remap),
			Op:    ex.Op,
			Type:  ex.Type,
		}
	case *prql.IsNull:
		return &prql.IsNull{Expr: remapExpr(ex.Expr, remap), Not: ex.Not}
	case *prql.Call:
		args := make([]prql.CallArg, len(ex.Args))
		for i, a := range ex.Args {
			args[i] = prql.CallArg{Name: a.Name, Value: remapExpr(a.Value, remap)}
		}
		return &prql.Call{Func: ex.Func, Args: args, Type: ex.Type}
	case *prql.FString:
		parts := make([]prql.FStringPart, len(ex.Parts))
		for i, p := range ex.Parts {
			parts[i] = prql.FStringPart{Text: p.Text, Expr: remapExpr(p.Expr, remap)}
		}
		return &prql.FString{Parts: parts, Type: ex.Type}
	case *prql.Array:
		items := make([]prql.Expr, len(ex.Items))
		for i, it := range ex.Items {
			items[i] = remapExpr(it, remap)
		}
		return &prql.Array{Items: items, Type: ex.Type}
	case *prql.Tuple:
		fields := make([]prql.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			fields[i] = prql.TupleField{Name: f.Name, Value: remapExpr(f.Value, remap)}
		}
		return &prql.Tuple{Fields: fields, Type: ex.Type}
	case *prql.Range:
		return &prql.Range{
			Start: remapExpr(ex.Start, remap),
			End:   remapExpr(ex.End, remap),
			Type:  ex.Type,
		}
	case *prql.Case:
		branches := make([]prql.CaseBranch, len(ex.Branches))
		for i, b := range ex.Branches {
			branches[i] = prql.CaseBranch{
				Condition: remapExpr(b.Condition, remap),
				Value:     remapExpr(b.Value, remap),
			}
		}
		return &prql.Case{Branches: branches, Type: ex.Type}
	default:
		// Literal, Param, EnumRef, RowRef (excluded earlier), ExcludedRef: no
		// frame index to remap.
		return e
	}
}
