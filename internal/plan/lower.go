package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
)

const maxSubqueryDepth = 64

func lowerPipeline(
	p *prql.Pipeline,
	opts OptimizeOptions,
	visited map[*prql.Pipeline]bool,
	depth int,
) (LogicalNode, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: nil pipeline", ErrInvalidPlan)
	}
	if visited[p] {
		return nil, fmt.Errorf("%w: recursive pipeline reference", ErrCyclicPlan)
	}
	if depth > maxSubqueryDepth {
		return nil, fmt.Errorf("%w: subquery nesting exceeds %d", ErrCyclicPlan, maxSubqueryDepth)
	}
	visited[p] = true
	defer delete(visited, p)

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
		node, err = lowerPipeline(p.Subquery, opts, visited, depth+1)
		if err != nil {
			return nil, err
		}
	case p.Source != "":
		node, err = lowerNamedSource(p.Source, p.SourceAlias, opts)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: pipeline has no source", ErrInvalidPlan)
	}

	for _, t := range p.Transforms {
		node, err = lowerTransform(node, t, opts, visited, depth)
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

func pipelineBlocksRowKey(p *prql.Pipeline) bool {
	for cur := p; cur != nil; cur = cur.Subquery {
		if cur.Relation != nil {
			return true
		}
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *prql.Join, *prql.SetOp, *prql.Aggregate:
				return true
			case *prql.Group:
				if _, isWin := t.Body.(*prql.Window); !isWin {
					return true
				}
			}
		}
	}
	return false
}

func lowerNamedSource(source, alias string, opts OptimizeOptions) (LogicalNode, error) {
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
			cloned = append(cloned, prql.Column{
				Name:     rowKeyColName,
				Segments: []string{rowKeyColName},
				Type:     prql.TypeInt,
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
	if _, isView := opts.Catalog.View(source); isView {
		return nil, fmt.Errorf("%w: view %q expansion is not yet supported", ErrUnsupported, source)
	}
	return nil, fmt.Errorf("%w: %w (%s)", ErrNotFound, catalog.ErrNotFound, source)
}

func lowerTransform(
	input LogicalNode,
	tr prql.Transform,
	opts OptimizeOptions,
	visited map[*prql.Pipeline]bool,
	depth int,
) (LogicalNode, error) {
	switch t := tr.(type) {
	case *prql.Filter:
		return &LogicalFilter{
			Input:     input,
			Predicate: t.Predicate,
		}, nil
	case *prql.Select:
		if agg, isAgg := input.(*LogicalAggregate); isAgg {
			if fused, ok, err := fuseSelectIntoAggregate(agg, t); err != nil {
				return nil, err
			} else if ok {
				return fused, nil
			}
		}
		inCols := input.Schema()
		outCols := make([]prql.Column, len(t.Fields))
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
			exprs = append(exprs, &prql.ColumnRef{
				Index:    rkIdx,
				Name:     rowKeyColName,
				Segments: []string{rowKeyColName},
				Type:     prql.TypeInt,
			})
			names = append(names, rowKeyColName)
		}
		return &LogicalProject{
			Input:   input,
			Columns: outCols,
			Exprs:   exprs,
			Names:   names,
		}, nil
	case *prql.Derive:
		return lowerDerive(input, t, opts.IncludeRowKey)
	case *prql.Sort:
		return &LogicalSort{
			Input:   input,
			OrderBy: slices.Clone(t.Fields),
		}, nil
	case *prql.Take:
		return lowerTake(input, t, opts.Folder)
	case *prql.Join:
		return lowerJoin(input, t, baseOpts(opts), visited, depth)
	case *prql.Aggregate:
		return lowerAggregate(input, nil, t, false)
	case *prql.Group:
		switch body := t.Body.(type) {
		case *prql.Aggregate:
			return lowerAggregate(input, t.Keys, body, true)
		case *prql.Window:
			return lowerWindow(input, t.Keys, body, opts.IncludeRowKey)
		default:
			return nil, fmt.Errorf("%w: group body %T is not supported", ErrUnsupported, t.Body)
		}
	case *prql.Window:
		return lowerWindow(input, nil, t, opts.IncludeRowKey)
	case *prql.SetOp:
		return lowerSetOp(input, t, baseOpts(opts), visited, depth)
	case *prql.SearchTransform:
		return nil, fmt.Errorf("%w: %T is not supported in single-table planner", ErrUnsupported, t)
	default:
		return nil, fmt.Errorf("%w: unsupported transform %T", ErrUnsupported, tr)
	}
}

func lowerDerive(input LogicalNode, d *prql.Derive, includeRowKey bool) (LogicalNode, error) {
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

func initProjectBatch(cols []prql.Column) (exprs []prql.Expr, names []string, dirty []bool) {
	exprs = make([]prql.Expr, len(cols))
	names = make([]string, len(cols))
	dirty = make([]bool, len(cols))
	for i, c := range cols {
		exprs[i] = &prql.ColumnRef{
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

func exprUsesDirtyOrRowRef(e prql.Expr, dirty []bool) bool {
	found := false
	hasDirty := slices.Contains(dirty, true)
	walkExpr(e, func(node prql.Expr) bool {
		switch ex := node.(type) {
		case *prql.ColumnRef:
			if ex.Index >= 0 && ex.Index < len(dirty) && dirty[ex.Index] {
				found = true
				return false
			}
		case *prql.RowRef:
			if hasDirty {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func findColumnBySegments(cols []prql.Column, segs []string) int {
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

func lowerTake(input LogicalNode, t *prql.Take, folder ConstantFolder) (LogicalNode, error) {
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

	var startExpr prql.Expr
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
