package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
)

const maxSubqueryDepth = 64

// MaxViewExpansionDepth bounds recursive persisted view expansion depth.
const MaxViewExpansionDepth = 16

// MaxTotalViewExpansions bounds total persisted view expansions per query plan.
const MaxTotalViewExpansions = 64

type lowerState struct {
	visited        map[*ir.Pipeline]bool
	depth          int
	viewStack      []string
	viewDepth      int
	viewExpansions *int
	compiledViews  map[string]*ir.Pipeline
}

func lowerPipeline(
	p *ir.Pipeline,
	opts OptimizeOptions,
	st lowerState,
) (LogicalNode, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: nil pipeline", ErrInvalidPlan)
	}
	if st.visited == nil {
		st.visited = make(map[*ir.Pipeline]bool)
	}
	if st.visited[p] {
		return nil, fmt.Errorf("%w: recursive pipeline reference", ErrCyclicPlan)
	}
	if st.depth > maxSubqueryDepth {
		return nil, fmt.Errorf("%w: subquery nesting exceeds %d", ErrCyclicPlan, maxSubqueryDepth)
	}
	st.visited[p] = true
	defer delete(st.visited, p)

	if opts.IncludeRowKey && pipelineBlocksRowKey(p) {
		opts.IncludeRowKey = false
	}

	var node LogicalNode
	var err error

	switch {
	case p.Relation != nil:
		cols := cloneColumns(p.Relation.Columns)
		projCols := make([]uint16, len(cols))
		for i := range projCols {
			projCols[i] = uint16(i)
		}
		node = &LogicalValues{
			Columns:       cols,
			Rows:          p.Relation.Rows,
			ProjectedCols: projCols,
		}
	case p.Subquery != nil:
		subSt := st
		subSt.depth++
		node, err = lowerPipeline(p.Subquery, opts, subSt)
		if err != nil {
			return nil, err
		}
	case p.Source != "":
		node, err = lowerNamedSource(p.Source, p.SourceAlias, opts, st)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: pipeline has no source", ErrInvalidPlan)
	}

	for _, t := range p.Transforms {
		node, err = lowerTransform(node, t, opts, st)
		if err != nil {
			return nil, err
		}
	}
	return node, nil
}

const rowKeyColName = "__ghala_row_key"

func baseOpts(opts OptimizeOptions) OptimizeOptions {
	opts.IncludeRowKey = false
	return opts
}

func pipelineBlocksRowKey(p *ir.Pipeline) bool {
	visited := make(map[*ir.Pipeline]bool)
	depth := 0
	for cur := p; cur != nil; cur = cur.Subquery {
		if visited[cur] || depth > maxSubqueryDepth {
			return true
		}
		visited[cur] = true
		depth++
		if cur.Relation != nil {
			return true
		}
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *ir.Join, *ir.SetOp, *ir.Aggregate:
				return true
			case *ir.Group:
				if _, isWin := t.Body.(*ir.Window); !isWin {
					return true
				}
			}
		}
	}
	return false
}

func lowerNamedSource(source, alias string, opts OptimizeOptions, st lowerState) (LogicalNode, error) {
	if vt, ok := catalog.LookupVirtualTable(source); ok {
		cols := cloneColumns(vt.Columns)
		projCols := make([]uint16, len(cols))
		for i := range projCols {
			projCols[i] = uint16(i)
		}
		return &LogicalVirtualScan{
			VirtualTable:  vt,
			Alias:         alias,
			Columns:       cols,
			ProjectedCols: projCols,
		}, nil
	}
	if opts.Catalog == nil {
		return nil, fmt.Errorf("%w: nil catalog for table %q", ErrInvalidPlan, source)
	}
	if tbl, ok := opts.Catalog.Table(source); ok {
		cols, err := opts.Catalog.Schema(source)
		if err != nil {
			return nil, err
		}
		projCols := make([]uint16, len(cols))
		for i := range projCols {
			projCols[i] = uint16(i)
		}
		cloned := cloneColumns(cols)
		if opts.IncludeRowKey {
			cloned = append(cloned, ir.Column{
				Name:     rowKeyColName,
				Segments: []string{rowKeyColName},
				Type:     ir.TypeInt,
			})
			projCols = append(projCols, RowKeyColumn)
		}
		return &LogicalScan{
			Table:         tbl,
			Alias:         alias,
			Columns:       cloned,
			ProjectedCols: projCols,
		}, nil
	}
	if v, isView := opts.Catalog.View(source); isView {
		return expandViewSource(v, alias, opts, st)
	}
	return nil, fmt.Errorf("%w: %w (%s)", ErrNotFound, catalog.ErrNotFound, source)
}

func expandViewSource(v *catalog.ViewDef, alias string, opts OptimizeOptions, st lowerState) (LogicalNode, error) {
	lowerName := strings.ToLower(v.Name)
	if slices.Contains(st.viewStack, lowerName) {
		return nil, fmt.Errorf("%w: cyclic view reference %q", ErrCyclicPlan, v.Name)
	}
	if st.viewDepth >= MaxViewExpansionDepth {
		return nil, fmt.Errorf("%w: view expansion depth exceeds %d", ErrCyclicPlan, MaxViewExpansionDepth)
	}
	if st.viewExpansions == nil {
		var count int
		st.viewExpansions = &count
	}
	if *st.viewExpansions >= MaxTotalViewExpansions {
		return nil, fmt.Errorf("%w: total view expansions exceed %d", ErrCyclicPlan, MaxTotalViewExpansions)
	}
	*st.viewExpansions++
	if st.compiledViews == nil {
		st.compiledViews = make(map[string]*ir.Pipeline)
	}
	vp, cached := st.compiledViews[lowerName]
	if !cached {
		var err error
		vp, err = prql.CompileQuery(v.CanonicalQuery, opts.Catalog)
		if err != nil {
			return nil, err
		}
		st.compiledViews[lowerName] = vp
	}
	nextStack := append(slices.Clone(st.viewStack), lowerName)
	subSt := lowerState{
		visited:        make(map[*ir.Pipeline]bool),
		depth:          0,
		viewStack:      nextStack,
		viewDepth:      st.viewDepth + 1,
		viewExpansions: st.viewExpansions,
		compiledViews:  st.compiledViews,
	}
	node, err := lowerPipeline(vp, baseOpts(opts), subSt)
	if err != nil {
		return nil, err
	}
	return alignExpandedViewNode(node, v, alias)
}

func alignExpandedViewNode(node LogicalNode, v *catalog.ViewDef, alias string) (LogicalNode, error) {
	if scan, ok := node.(*LogicalScan); ok && alias != "" {
		cp := *scan
		cp.Alias = alias
		node = &cp
	}
	if len(v.Columns) == 0 {
		return node, nil
	}
	schema := node.Schema()
	if len(schema) != len(v.Columns) {
		return nil, fmt.Errorf(
			"%w: view %q schema length %d != %d",
			ErrInvalidPlan,
			v.Name,
			len(schema),
			len(v.Columns),
		)
	}
	needsAlign := false
	for i := range schema {
		if !strings.EqualFold(schema[i].Name, v.Columns[i].Name) ||
			schema[i].Type != v.Columns[i].Type ||
			schema[i].TypeName != v.Columns[i].TypeName ||
			schema[i].EnumID != v.Columns[i].EnumID {
			needsAlign = true
			break
		}
	}
	if !needsAlign {
		return node, nil
	}
	aligned := cloneColumns(v.Columns)
	if proj, ok := node.(*LogicalProject); ok {
		cp := *proj
		cp.Columns = aligned
		cp.Names = make([]string, len(aligned))
		for i, c := range aligned {
			cp.Names[i] = c.Name
		}
		return &cp, nil
	}
	exprs := make([]ir.Expr, len(aligned))
	names := make([]string, len(aligned))
	for i, c := range aligned {
		exprs[i] = &ir.ColumnRef{
			Index:    i,
			Name:     c.Name,
			Segments: slices.Clone(c.Segments),
			Type:     c.Type,
			TypeName: c.TypeName,
			EnumID:   c.EnumID,
		}
		names[i] = c.Name
	}
	return &LogicalProject{
		Input:   node,
		Columns: aligned,
		Exprs:   exprs,
		Names:   names,
	}, nil
}

func lowerTransform(
	input LogicalNode,
	tr ir.Transform,
	opts OptimizeOptions,
	st lowerState,
) (LogicalNode, error) {
	switch t := tr.(type) {
	case *ir.Filter:
		return &LogicalFilter{
			Input:     input,
			Predicate: t.Predicate,
		}, nil
	case *ir.Select:
		if agg, isAgg := input.(*LogicalAggregate); isAgg {
			if fused, ok, err := fuseSelectIntoAggregate(agg, t); err != nil {
				return nil, err
			} else if ok {
				return fused, nil
			}
		}
		inCols := input.Schema()
		outCols := make([]ir.Column, len(t.Fields))
		exprs := slices.Clone(t.Fields)
		names := slices.Clone(t.Names)
		for i, f := range t.Fields {
			var segs []string
			if i < len(t.Segments) {
				segs = t.Segments[i]
			}
			var name string
			if i < len(t.Names) {
				name = t.Names[i]
			}
			outCols[i] = columnForExpr(f, name, segs, inCols)
		}
		if opts.IncludeRowKey && len(inCols) > 0 && inCols[len(inCols)-1].Name == rowKeyColName {
			rkIdx := len(inCols) - 1
			rkCol := cloneColumn(inCols[rkIdx])
			outCols = append(outCols, rkCol)
			exprs = append(exprs, &ir.ColumnRef{
				Index:    rkIdx,
				Name:     rowKeyColName,
				Segments: []string{rowKeyColName},
				Type:     ir.TypeInt,
			})
			names = append(names, rowKeyColName)
		}
		return &LogicalProject{
			Input:   input,
			Columns: outCols,
			Exprs:   exprs,
			Names:   names,
		}, nil
	case *ir.Derive:
		return lowerDerive(input, t, opts.IncludeRowKey)
	case *ir.Sort:
		return &LogicalSort{
			Input:   input,
			OrderBy: slices.Clone(t.Fields),
		}, nil
	case *ir.Take:
		return lowerTake(input, t, opts.Folder)
	case *ir.Join:
		return lowerJoin(input, t, baseOpts(opts), st)
	case *ir.Aggregate:
		return lowerAggregate(input, nil, t, false)
	case *ir.Group:
		switch body := t.Body.(type) {
		case *ir.Aggregate:
			return lowerAggregate(input, t.Keys, body, true)
		case *ir.Window:
			return lowerWindow(input, t.Keys, body, opts.IncludeRowKey)
		default:
			return nil, fmt.Errorf("%w: group body %T is not supported", ErrUnsupported, t.Body)
		}
	case *ir.Window:
		return lowerWindow(input, nil, t, opts.IncludeRowKey)
	case *ir.SetOp:
		return lowerSetOp(input, t, baseOpts(opts), st)
	case *ir.SearchTransform:
		return lowerSearchTransform(input, t)
	default:
		return nil, fmt.Errorf("%w: unsupported transform %T", ErrUnsupported, tr)
	}
}

func lowerDerive(input LogicalNode, d *ir.Derive, includeRowKey bool) (LogicalNode, error) {
	curNode := input
	curCols := cloneColumns(curNode.Schema())
	exprs, names, dirty := initProjectBatch(curCols)
	hasRK := includeRowKey && len(curCols) > 0 && curCols[len(curCols)-1].Name == rowKeyColName

	for _, a := range d.Assignments {
		if exprUsesDirtyOrRowRef(a.Value, dirty) {
			curNode = &LogicalProject{
				Input:   curNode,
				Columns: curCols,
				Exprs:   exprs,
				Names:   names,
			}
			curCols = cloneColumns(curCols)
			exprs, names, dirty = initProjectBatch(curCols)
		}

		segs := a.Segments
		if len(segs) == 0 && a.Name != "" {
			segs = []string{a.Name}
		}
		col := columnForExpr(a.Value, a.Name, segs, curCols)
		searchCols := curCols
		if hasRK {
			searchCols = curCols[:len(curCols)-1]
		}
		idx := findColumnBySegments(searchCols, segs)
		if idx >= 0 {
			exprs[idx] = a.Value
			curCols[idx] = col
			names[idx] = col.Name
			dirty[idx] = true
		} else if hasRK {
			pos := len(curCols) - 1
			exprs = slices.Insert(exprs, pos, a.Value)
			curCols = slices.Insert(curCols, pos, col)
			names = slices.Insert(names, pos, col.Name)
			dirty = slices.Insert(dirty, pos, true)
		} else {
			exprs = append(exprs, a.Value)
			curCols = append(curCols, col)
			names = append(names, col.Name)
			dirty = append(dirty, true)
		}
	}

	return &LogicalProject{
		Input:   curNode,
		Columns: curCols,
		Exprs:   exprs,
		Names:   names,
	}, nil
}

func initProjectBatch(cols []ir.Column) (exprs []ir.Expr, names []string, dirty []bool) {
	exprs = make([]ir.Expr, len(cols))
	names = make([]string, len(cols))
	dirty = make([]bool, len(cols))
	for i, c := range cols {
		exprs[i] = &ir.ColumnRef{
			Index:    i,
			Name:     c.Name,
			Segments: slices.Clone(c.Segments),
			Type:     c.Type,
			TypeName: c.TypeName,
			EnumID:   c.EnumID,
		}
		names[i] = c.Name
	}
	return exprs, names, dirty
}

func exprUsesDirtyOrRowRef(e ir.Expr, dirty []bool) bool {
	found := false
	hasDirty := slices.Contains(dirty, true)
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch ex := node.(type) {
		case *ir.ColumnRef:
			if ex.Index >= 0 && ex.Index < len(dirty) && dirty[ex.Index] {
				found = true
				return false
			}
		case *ir.RowRef:
			if hasDirty {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func findColumnBySegments(cols []ir.Column, segs []string) int {
	if len(segs) == 0 {
		return -1
	}
	for i, c := range cols {
		cSegs := c.Segments
		if len(cSegs) == 0 && c.Name != "" {
			cSegs = []string{c.Name}
		}
		if len(cSegs) != len(segs) {
			continue
		}
		match := true
		for j := range segs {
			if !strings.EqualFold(cSegs[j], segs[j]) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func lowerTake(input LogicalNode, t *ir.Take, folder ConstantFolder) (LogicalNode, error) {
	startVal, startConst, startNull, err := foldIntBound(t.Start, folder)
	if err != nil {
		return nil, err
	}
	endVal, endConst, endNull, err := foldIntBound(t.End, folder)
	if err != nil {
		return nil, err
	}
	if startNull || endNull {
		return &LogicalEmpty{Columns: cloneColumns(input.Schema())}, nil
	}

	if (t.Start == nil || startConst) && (t.End == nil || endConst) {
		if t.End != nil && endVal <= 0 {
			return &LogicalEmpty{Columns: cloneColumns(input.Schema())}, nil
		}
		startOneBased := int64(1)
		if t.Start != nil && startVal > 1 {
			startOneBased = startVal
		}
		offset := startOneBased - 1
		if t.End == nil {
			return &LogicalLimit{
				Input:    input,
				Offset:   offset,
				HasLimit: false,
			}, nil
		}
		if endVal < startOneBased {
			return &LogicalEmpty{Columns: cloneColumns(input.Schema())}, nil
		}
		diff := endVal - startOneBased
		if diff == math.MaxInt64 {
			return &LogicalLimit{
				Input:    input,
				Offset:   offset,
				HasLimit: false,
			}, nil
		}
		return &LogicalLimit{
			Input:    input,
			Offset:   offset,
			Limit:    diff + 1,
			HasLimit: true,
		}, nil
	}

	var startExpr ir.Expr
	var offset int64
	if t.Start != nil {
		if startConst {
			if startVal > 1 {
				offset = startVal - 1
			}
		} else {
			startExpr = t.Start
		}
	}
	return &LogicalLimit{
		Input:     input,
		Offset:    offset,
		StartExpr: startExpr,
		EndExpr:   t.End,
	}, nil
}
