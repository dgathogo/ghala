package plan

import (
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
)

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
		rkCols := []ir.Column{{
			Name:     rowKeyColName,
			Segments: []string{rowKeyColName},
			Type:     ir.TypeInt,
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
		newRows := make([][]ir.Expr, len(n.Rows))
		for ri, row := range n.Rows {
			prunedRow := make([]ir.Expr, len(projOrdinals))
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
		newOrder := make([]ir.SortField, len(n.OrderBy))
		for i, sf := range n.OrderBy {
			newOrder[i] = ir.SortField{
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
		newOrder := make([]ir.SortField, len(n.OrderBy))
		for i, sf := range n.OrderBy {
			newOrder[i] = ir.SortField{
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
		var outCols []ir.Column
		var outExprs []ir.Expr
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

func pruneScanCols(cols []ir.Column, origProj []uint16, needed []bool) ([]ir.Column, []uint16, []int) {
	colMap := make([]int, len(cols))
	for i := range colMap {
		colMap[i] = -1
	}
	keptCols := make([]ir.Column, 0, len(cols))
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
		ref, ok := e.(*ir.ColumnRef)
		if !ok || len(ref.Path) > 0 || ref.Index != i {
			return false
		}
		if !strings.EqualFold(p.Columns[i].Name, inCols[i].Name) {
			return false
		}
	}
	return true
}

func isFixedWidthPRQLType(t ir.Type) bool {
	switch t {
	case ir.TypeBool, ir.TypeInt, ir.TypeFloat,
		ir.TypeDate, ir.TypeTime, ir.TypeTimestamp, ir.TypeUUID, ir.TypeEnum:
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
	conjuncts []ir.Expr,
	subsumed map[int]bool,
	orderBy []ir.SortField,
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

func isLosslessIndexKeyType(t ir.Type) bool {
	switch t {
	case ir.TypeBool,
		ir.TypeInt,
		ir.TypeText,
		ir.TypeBlob,
		ir.TypeDate,
		ir.TypeTime,
		ir.TypeTimestamp,
		ir.TypeUUID,
		ir.TypeEnum:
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
		if tbl.ClusteredPK && len(tbl.PKColumns) == 1 && col.Type == ir.TypeInt &&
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
		if n.Side != ir.JoinSemi && n.Side != ir.JoinAnti {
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
