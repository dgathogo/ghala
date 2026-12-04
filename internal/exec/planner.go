package exec

import (
	"errors"
	"fmt"
	"strings"

	"ghala.dev/internal/encoding"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/table"
)

// BuildPlan constructs a Volcano physical operator tree from a resolved IR
// pipeline. Name resolution has already happened in sema, so the planner only
// maps resolved transforms onto operators.
func BuildPlan(p *prql.Pipeline, provider table.Provider, params []any) (Operator, error) {
	return buildPlanInternal(p, provider, params, nil, false)
}

// BuildRowIDPlan constructs an operator tree for callers that consume only
// matched RowIDs (such as DELETE without RETURNING or cascading FKs), so scans
// decode only columns referenced by predicates, joins, sorts, or aggregates.
func BuildRowIDPlan(p *prql.Pipeline, provider table.Provider, params []any) (Operator, error) {
	return buildPlanInternal(p, provider, params, nil, true)
}

// BuildPlanWithSessions builds p's operator tree, wiring sessions — the query's
// shared read-session set — into every operator that reads a table, so those
// operators take one read lock per table for the whole query instead of locking
// per read (see table.SessionSet). A nil set leaves every operator locking as
// before.
func BuildPlanWithSessions(
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
	sessions *table.SessionSet,
) (Operator, error) {
	return buildPlanInternal(p, provider, params, sessions, false)
}

func buildPlanInternal(
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
	sessions *table.SessionSet,
	rowIDOnly bool,
) (Operator, error) {
	if p == nil {
		return nil, errors.New("cannot build plan from nil pipeline")
	}
	if provider == nil {
		return nil, errors.New("cannot build plan without table provider")
	}

	var currentOp Operator
	var view table.View
	var projections planProjections
	switch {
	case p.Relation != nil:
		currentOp = NewValuesOperator(p.Relation.Columns, p.Relation.Rows, params)
	case p.Subquery != nil:
		inner, err := BuildPlanWithSessions(p.Subquery, provider, params, sessions)
		if err != nil {
			return nil, err
		}
		currentOp = NewMaterializeOperator(inner)
	default:
		v, err := provider.GetTable(p.Source)
		if err != nil {
			return nil, err
		}
		view = v
		projections = scanProjectionsWithMeta(p, view.Schema(), view.ColumnMeta(), rowIDOnly)
		scan := NewTableScanOperator(p.Source, view)
		scan.Project = projections.base
		scan.Sessions = sessions
		currentOp = scan
	}

	// Rules-based optimization: check for index scan candidates in leading filters.
	// Stop at any barrier that changes row membership or frame bindings (take,
	// derive, select, join, group, aggregate, window, setop); only filters and
	// sorts commute safely with pushing a base-table predicate to the scan.
	var indexOp Operator
	matchedFilterIdx := -1
	var residualPred prql.Expr

	for idx, transform := range p.Transforms {
		if view == nil {
			break // relation literals have no indexes
		}
		ft, ok := transform.(*prql.Filter)
		if !ok {
			if _, isSort := transform.(*prql.Sort); isSort {
				continue
			}
			break
		}
		pushed, residual, found, err := matchIndexConjunct(
			p.Source, ft.Predicate, view, params, projections.base,
		)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		indexOp = pushed
		matchedFilterIdx = idx
		residualPred = residual
		break
	}

	if indexOp != nil {
		currentOp = indexOp
		applySessions(indexOp, sessions)
	}

	consumed := make(map[int]bool)
	if orderScan, ok, err := matchStreamingOrderFilterSort(
		p, view, params, projections.base, indexOp, sessions,
	); err != nil {
		return nil, err
	} else if ok {
		currentOp = orderScan
		consumed[0] = true
		consumed[1] = true
	}

	for idx, transform := range p.Transforms {
		if consumed[idx] {
			continue
		}
		switch t := transform.(type) {
		case *prql.Filter:
			if t.Predicate == nil {
				return nil, errors.New("filter transform missing predicate")
			}
			// The pushed conjunct is applied by the index scan; the residual
			// conjuncts remain as a filter on top of it.
			if idx == matchedFilterIdx && indexOp != nil {
				if residualPred != nil {
					currentOp = NewFilterOperator(currentOp, residualPred, params)
				}
				continue
			}
			pred := t.Predicate
			if idx != matchedFilterIdx && view != nil {
				var err error
				pred, err = rewriteEnumLiterals(t.Predicate, view.ColumnMeta())
				if err != nil {
					return nil, err
				}
			}
			if scan, isScan := currentOp.(*TableScanOperator); isScan && scan.RawFilter == nil && view != nil {
				scan.RawFilter = matchRawScanFilter(pred, view, params)
			}
			currentOp = NewFilterOperator(currentOp, pred, params)

		case *prql.Select:
			if len(t.Fields) == 0 {
				return nil, errors.New("select transform requires at least one field")
			}
			if childProj, ok := currentOp.(*ProjectOperator); ok {
				if fused, fusedOK := fuseProjections(childProj, t.Fields, t.Names, params); fusedOK {
					currentOp = fused
					continue
				}
			}
			currentOp = NewProjectOperator(currentOp, t.Fields, t.Names, params)

		case *prql.Derive:
			if len(t.Assignments) == 0 {
				return nil, errors.New("derive transform requires at least one assignment")
			}
			// Derive is a sequence of let-bindings over the frame: each
			// assignment re-binds an existing column at its position or appends
			// a new one at the end. An assignment may reference columns bound by
			// earlier assignments of the same derive; those references index the
			// extended frame, which does not exist until the earlier bindings
			// materialize — so bindings group into stages, each a projection
			// over the previous stage's output.
			currentOp = buildDeriveOperators(currentOp, t.Assignments, params)

		case *prql.Sort:
			if len(t.Fields) == 0 {
				return nil, errors.New("sort transform requires at least one field")
			}
			if idOp, isDistinct := currentOp.(*IndexDistinctOperator); isDistinct &&
				len(t.Fields) == 1 && !idOp.ElidedSort {
				if ref, isRef := t.Fields[0].Expr.(*prql.ColumnRef); isRef &&
					len(ref.Path) == 0 && ref.Index == idOp.keyColIdx {
					idOp.Desc = t.Fields[0].Desc
					idOp.ElidedSort = true
					idOp.SortFields = t.Fields
					continue
				}
			}
			if isScan, ok := currentOp.(*IndexScanOperator); ok && isScan.table != nil && isScan.TextPrefix == nil &&
				len(isScan.OrderFields) == 0 &&
				!isScan.OrderedWithTies {
				if _, isOverlay := isScan.table.(table.IndexOverlay); !isOverlay {
					if idxMeta, eqCols, matched, desc, mok := matchIndexScanSort(isScan, t.Fields); mok {
						bound, hasBound, hasParam, err := lookaheadTakeBoundMeta(p.Transforms[idx+1:], params)
						if err != nil {
							return nil, err
						}
						if matched == len(t.Fields) {
							isScan.OrderDesc = desc
							isScan.OrderFields = t.Fields
							isScan.HasParamLimit = isScan.HasParamLimit || hasParam
							if hasBound && !desc {
								isScan.OrderedLimit = bound
							}
							continue
						}
						if hasBound && !desc && bound > 0 {
							isScan.OrderedLimit = bound
							isScan.OrderedWithTies = true
							isScan.OrderedPrefixCols = eqCols + matched
							isScan.OrderedTotalCols = len(idxMeta.Columns)
							isScan.HasParamLimit = isScan.HasParamLimit || hasParam
						}
					}
				}
			}
			if ts, isBase := currentOp.(*TableScanOperator); isBase && ts.table != nil {
				if idxMeta, k, desc, ok := matchIndexOrderSort(ts.table, t.Fields); ok {
					bound, hasBound, err := lookaheadTakeBound(p.Transforms[idx+1:], params)
					if err != nil {
						return nil, err
					}
					limitVal := int64(-1)
					if hasBound {
						limitVal = bound
					}
					if k == len(t.Fields) {
						orderScan := &IndexOrderScanOperator{
							TableName:      ts.TableName,
							IndexName:      idxMeta.Name,
							Desc:           desc,
							Limit:          limitVal,
							WithTies:       false,
							PrefixCols:     k,
							TotalIndexCols: len(idxMeta.Columns),
							SortFields:     t.Fields,
							Params:         params,
							Project:        ts.Project,
							table:          ts.table,
						}
						applySessions(orderScan, sessions)
						currentOp = orderScan
						continue
					}
					if hasBound {
						orderScan := &IndexOrderScanOperator{
							TableName:      ts.TableName,
							IndexName:      idxMeta.Name,
							Desc:           desc,
							Limit:          limitVal,
							WithTies:       true,
							PrefixCols:     k,
							TotalIndexCols: len(idxMeta.Columns),
							Project:        ts.Project,
							table:          ts.table,
						}
						applySessions(orderScan, sessions)
						currentOp = orderScan
					}
				}
			}
			sortOp := NewSortOperator(currentOp, t.Fields)
			sortOp.Params = params
			currentOp = sortOp

		case *prql.Take:
			limit, offset, err := takeBounds(t, params)
			if err != nil {
				return nil, err
			}
			if limit >= 0 {
				attachSortTopN(currentOp, offset+limit)
			}
			limOp := NewLimitOperator(currentOp, limit, offset)
			limOp.ParamBounds = hasNonLiteralTakeBound(t)
			currentOp = limOp

		case *prql.Join:
			if t.On == nil {
				return nil, errors.New("join transform missing a condition")
			}
			// T5.4: reorder a run of consecutive inner joins when a cheaper
			// left-deep order exists. The reordered tree projects its frame back to
			// the written column order, so the transforms after the run are
			// unaffected; the run's transforms are marked consumed.
			if isInnerJoinSide(t.Side) {
				reordered, runLen, ok, err := reorderInnerJoinRun(
					currentOp, p.Transforms[idx:], provider, projections, sessions, params,
				)
				if err != nil {
					return nil, err
				}
				if ok {
					if proj, isProj := reordered.(*ProjectOperator); isProj &&
						idx+runLen < len(p.Transforms) &&
						isZeroColAggregate(p.Transforms[idx+runLen]) {
						reordered = proj.Child
					}
					currentOp = reordered
					for j := idx; j < idx+runLen; j++ {
						consumed[j] = true
					}
					break
				}
			}
			// T5.6: push a run of filters that reference only the outer side below
			// the join, so the join's outer estimate is the filtered one and its
			// strategy sharpens. An outer column keeps its frame position in
			// [outer..., inner...], so the predicate's indices are unchanged by the
			// move. The matched index-scan filter is left to its own handling.
			if canPushOuterFilter(t.Side) {
				outerWidth := len(currentOp.Schema())
				for j := idx + 1; j < len(p.Transforms); j++ {
					if j == matchedFilterIdx {
						break
					}
					ft, ok := p.Transforms[j].(*prql.Filter)
					if !ok || ft.Predicate == nil || !refsOnlyOuter(ft.Predicate, outerWidth) {
						break
					}
					pred := ft.Predicate
					if view != nil {
						var err error
						pred, err = rewriteEnumLiterals(pred, view.ColumnMeta())
						if err != nil {
							return nil, err
						}
					}
					currentOp = NewFilterOperator(currentOp, pred, params)
					consumed[j] = true
				}
			}
			var innerOp Operator
			var innerView table.View
			if t.Relation != nil {
				subOp, err := BuildPlanWithSessions(t.Relation, provider, params, sessions)
				if err != nil {
					return nil, err
				}
				innerOp = subOp
			} else {
				iv, err := provider.GetTable(t.Table)
				if err != nil {
					return nil, err
				}
				innerView = iv
				innerScan := NewTableScanOperator(t.Table, innerView)
				innerScan.Project = projections.innerProjection(t.Table)
				innerScan.Sessions = sessions
				innerOp = innerScan
			}
			prefix := t.Table
			if t.Alias != "" {
				prefix = t.Alias
			}
			if antiOp, handled, err := tryBuildAntiJoin(
				currentOp, innerOp, innerView, prefix, t, idx, matchedFilterIdx,
				p.Transforms, consumed, view, params, sessions,
			); err != nil {
				return nil, err
			} else if handled {
				currentOp = antiOp
				break
			}
			joinOp, err := buildJoinOperator(
				currentOp,
				innerOp,
				prefix,
				t.On,
				t.Side,
				params,
			)
			if err != nil {
				return nil, err
			}
			applySessions(joinOp, sessions)
			currentOp = joinOp

		case *prql.Aggregate:
			if len(t.Assignments) == 0 {
				return nil, errors.New("aggregate transform requires at least one assignment")
			}
			if op, ok := rowCountOperator(currentOp, t.Assignments); ok {
				applySessions(op, sessions)
				currentOp = op
				break
			}
			aggOp, err := NewHashAggregateOperator(currentOp, nil, t.Assignments, params)
			if err != nil {
				return nil, err
			}
			currentOp = aggOp

		case *prql.Group:
			switch body := t.Body.(type) {
			case *prql.Aggregate:
				if len(body.Assignments) == 0 {
					return nil, errors.New("aggregate transform requires at least one assignment")
				}
				if op, ok := matchIndexGroupCount(currentOp, t.Keys, body.Assignments, params); ok {
					applySessions(op, sessions)
					currentOp = op
					break
				}
				aggOp, err := NewHashAggregateOperator(currentOp, t.Keys, body.Assignments, params)
				if err != nil {
					return nil, err
				}
				currentOp = aggOp

			case *prql.Take:
				// `group <keys> (take N)` retains the first N rows of each
				// partition; the take bounds are evaluated here so a
				// parameterized bound is checked once it is bound.
				limit, offset, err := takeBounds(body, params)
				if err != nil {
					return nil, err
				}
				if op, ok := matchIndexDistinct(currentOp, t.Keys, limit, offset, params); ok {
					applySessions(op, sessions)
					currentOp = op
					break
				}
				currentOp = NewGroupTakeOperator(currentOp, t.Keys, limit, offset, params)

			case *prql.Window:
				// `group <keys> (derive { … })` computes the window per
				// partition, preserving input row order.
				if len(body.Assignments) == 0 {
					return nil, errors.New("window transform requires at least one assignment")
				}
				win, err := NewWindowOperator(
					currentOp, t.Keys, body.Assignments, body.Order, body.Frame, params,
				)
				if err != nil {
					return nil, err
				}
				currentOp = win

			default:
				return nil, fmt.Errorf("unsupported group body %T", t.Body)
			}

		case *prql.Window:
			if len(t.Assignments) == 0 {
				return nil, errors.New("window transform requires at least one assignment")
			}
			win, err := NewWindowOperator(currentOp, nil, t.Assignments, t.Order, t.Frame, params)
			if err != nil {
				return nil, err
			}
			currentOp = win

		case *prql.SetOp:
			right, err := BuildPlanWithSessions(t.Relation, provider, params, sessions)
			if err != nil {
				return nil, err
			}
			switch t.Kind {
			case "append":
				if t.ByName {
					currentOp, right = alignByName(currentOp, right)
				}
				currentOp = NewAppendOperator(currentOp, right)
			case "remove":
				currentOp = NewSetOpOperator(currentOp, right, false)
			case "intersect":
				currentOp = NewSetOpOperator(currentOp, right, true)
			default:
				return nil, fmt.Errorf("unsupported set operation %q", t.Kind)
			}

		default:
			return nil, fmt.Errorf("unsupported transform type %T", transform)
		}
	}

	return currentOp, nil
}

// applySessions wires a query's read-session set into an operator that reads a
// table, so the operator shares that table's one read lock. Operators that read
// only through children (filters, projections, joins that stream) are left as
// they are; their children are wired where they are built.
func applySessions(op Operator, sessions *table.SessionSet) {
	if op == nil || sessions == nil {
		return
	}
	switch o := op.(type) {
	case *TableScanOperator:
		o.Sessions = sessions
	case *IndexScanOperator:
		o.Sessions = sessions
	case *IndexOrderScanOperator:
		o.Sessions = sessions
	case *TextScanOperator:
		o.Sessions = sessions
	case *TextSearchOperator:
		o.Sessions = sessions
	case *RowCountOperator:
		o.Sessions = sessions
	case *JoinCountOperator:
		o.Sessions = sessions
		if o.indexJoin != nil {
			o.indexJoin.Sessions = sessions
		}
	case *IndexGroupCountOperator:
		o.Sessions = sessions
		if o.AntiJoin != nil {
			applySessions(o.AntiJoin.Outer, sessions)
			applySessions(o.AntiJoin.Inner, sessions)
		}
	case *HashAntiJoinOperator:
		applySessions(o.Outer, sessions)
		applySessions(o.Inner, sessions)
	case *IndexDistinctOperator:
		o.Sessions = sessions
	case *IndexJoinOperator:
		o.Sessions = sessions
	}
}

// attachSortTopN walks through 1-to-1 projection layers above a SortOperator and
// bounds it to keep only the leading topN rows.
func attachSortTopN(op Operator, topN int64) {
	curr := op
	for {
		proj, ok := curr.(*ProjectOperator)
		if !ok {
			break
		}
		curr = proj.Child
	}
	if so, ok := curr.(*SortOperator); ok && !so.HasTopN {
		so.HasTopN = true
		so.TopN = topN
	}
}

// isZeroColAggregate reports whether tr is an ungrouped Aggregate whose
// assignments reference zero columns (e.g. `aggregate { n = count }`), so an
// upstream column-reordering projection can be safely discarded.
func isZeroColAggregate(tr prql.Transform) bool {
	agg, ok := tr.(*prql.Aggregate)
	if !ok {
		return false
	}
	for _, a := range agg.Assignments {
		hasRef := false
		collectRefs(a.Value, func(int) { hasRef = true })
		if hasRef {
			return false
		}
	}
	return true
}

// fuseProjections collapses an outer Select projection onto childProj when
// every referenced expression can be substituted without duplicating non-trivial
// child expressions or dereferencing composite paths into computed expressions.
func fuseProjections(
	childProj *ProjectOperator,
	fields []prql.Expr,
	names []string,
	params []any,
) (*ProjectOperator, bool) {
	childExprs := childProj.Projections
	counts := make([]int, len(childExprs))
	safe := true
	for _, f := range fields {
		if !checkFusible(f, childExprs, counts) {
			safe = false
			break
		}
	}
	if !safe {
		return nil, false
	}
	for i, n := range counts {
		if n > 1 && !isCheapReuseExpr(childExprs[i]) {
			return nil, false
		}
	}
	fused := make([]prql.Expr, len(fields))
	for i, f := range fields {
		fused[i] = substituteColumnRefs(f, childExprs)
	}
	return NewProjectOperator(childProj.Child, fused, names, params), true
}

func isCheapReuseExpr(e prql.Expr) bool {
	switch ex := e.(type) {
	case *prql.ColumnRef:
		return len(ex.Path) == 0
	case *prql.Literal, *prql.Param, *prql.EnumRef:
		return true
	default:
		return false
	}
}

func checkFusible(e prql.Expr, childExprs []prql.Expr, counts []int) bool {
	switch ex := e.(type) {
	case nil, *prql.Literal, *prql.Param, *prql.EnumRef:
		return true
	case *prql.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(childExprs) {
			return false
		}
		if len(ex.Path) > 0 {
			cRef, ok := childExprs[ex.Index].(*prql.ColumnRef)
			if !ok || len(cRef.Path) > 0 {
				return false
			}
		}
		counts[ex.Index]++
		return true
	case *prql.RowRef:
		return false
	case *prql.Unary:
		return checkFusible(ex.Expr, childExprs, counts)
	case *prql.Binary:
		return checkFusible(ex.Left, childExprs, counts) &&
			checkFusible(ex.Right, childExprs, counts)
	case *prql.IsNull:
		return checkFusible(ex.Expr, childExprs, counts)
	case *prql.Call:
		for _, a := range ex.Args {
			if !checkFusible(a.Value, childExprs, counts) {
				return false
			}
		}
		return true
	case *prql.FString:
		for _, p := range ex.Parts {
			if !checkFusible(p.Expr, childExprs, counts) {
				return false
			}
		}
		return true
	case *prql.Array:
		for _, it := range ex.Items {
			if !checkFusible(it, childExprs, counts) {
				return false
			}
		}
		return true
	case *prql.Tuple:
		for _, f := range ex.Fields {
			if !checkFusible(f.Value, childExprs, counts) {
				return false
			}
		}
		return true
	case *prql.Range:
		return checkFusible(ex.Start, childExprs, counts) &&
			checkFusible(ex.End, childExprs, counts)
	case *prql.Case:
		for _, b := range ex.Branches {
			if !checkFusible(b.Condition, childExprs, counts) ||
				!checkFusible(b.Value, childExprs, counts) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func substituteColumnRefs(e prql.Expr, childExprs []prql.Expr) prql.Expr {
	switch ex := e.(type) {
	case nil, *prql.Literal, *prql.Param, *prql.EnumRef:
		return e
	case *prql.ColumnRef:
		repl := childExprs[ex.Index]
		if len(ex.Path) > 0 {
			base := repl.(*prql.ColumnRef)
			return &prql.ColumnRef{Name: ex.Name, Index: base.Index, Path: ex.Path, Type: ex.Type}
		}
		return repl
	case *prql.Unary:
		return &prql.Unary{Op: ex.Op, Expr: substituteColumnRefs(ex.Expr, childExprs), Type: ex.Type}
	case *prql.Binary:
		return &prql.Binary{
			Op:    ex.Op,
			Left:  substituteColumnRefs(ex.Left, childExprs),
			Right: substituteColumnRefs(ex.Right, childExprs),
			Type:  ex.Type,
		}
	case *prql.IsNull:
		return &prql.IsNull{
			Expr: substituteColumnRefs(ex.Expr, childExprs),
			Not:  ex.Not,
		}
	case *prql.Call:
		args := make([]prql.CallArg, len(ex.Args))
		for i, a := range ex.Args {
			args[i] = prql.CallArg{Name: a.Name, Value: substituteColumnRefs(a.Value, childExprs)}
		}
		return &prql.Call{Func: ex.Func, Args: args, Type: ex.Type}
	case *prql.FString:
		parts := make([]prql.FStringPart, len(ex.Parts))
		for i, p := range ex.Parts {
			parts[i] = prql.FStringPart{Text: p.Text, Expr: substituteColumnRefs(p.Expr, childExprs)}
		}
		return &prql.FString{Parts: parts, Type: ex.Type}
	case *prql.Array:
		items := make([]prql.Expr, len(ex.Items))
		for i, it := range ex.Items {
			items[i] = substituteColumnRefs(it, childExprs)
		}
		return &prql.Array{Items: items, Type: ex.Type}
	case *prql.Tuple:
		fields := make([]prql.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			fields[i] = prql.TupleField{Name: f.Name, Value: substituteColumnRefs(f.Value, childExprs)}
		}
		return &prql.Tuple{Fields: fields, Type: ex.Type}
	case *prql.Range:
		return &prql.Range{
			Start: substituteColumnRefs(ex.Start, childExprs),
			End:   substituteColumnRefs(ex.End, childExprs),
			Type:  ex.Type,
		}
	case *prql.Case:
		branches := make([]prql.CaseBranch, len(ex.Branches))
		for i, b := range ex.Branches {
			branches[i] = prql.CaseBranch{
				Condition: substituteColumnRefs(b.Condition, childExprs),
				Value:     substituteColumnRefs(b.Value, childExprs),
			}
		}
		return &prql.Case{Branches: branches, Type: ex.Type}
	default:
		return e
	}
}

// lookaheadTakeBound inspects transforms following a Sort, skipping 1-to-1
// projections, and returns offset+limit if an immediate bounded Take follows.
func lookaheadTakeBound(after []prql.Transform, params []any) (int64, bool, error) {
	bound, hasBound, _, err := lookaheadTakeBoundMeta(after, params)
	return bound, hasBound, err
}

func lookaheadTakeBoundMeta(after []prql.Transform, params []any) (int64, bool, bool, error) {
	for _, tr := range after {
		switch t := tr.(type) {
		case *prql.Select, *prql.Derive:
			continue
		case *prql.Take:
			limit, offset, err := takeBounds(t, params)
			if err != nil {
				return 0, false, false, err
			}
			if limit < 0 {
				return 0, false, false, nil
			}
			return offset + limit, true, hasNonLiteralTakeBound(t), nil
		default:
			return 0, false, false, nil
		}
	}
	return 0, false, false, nil
}

// matchStreamingOrderFilterSort rewrites a leading `filter -> full-index sort -> bounded take`
// pipeline into a streaming IndexOrderScanOperator with a raw encoded pre-filter
// whenever scanning in index order avoids a full table scan or large range sort.
func matchStreamingOrderFilterSort(
	p *prql.Pipeline,
	view table.View,
	params []any,
	project []bool,
	indexOp Operator,
	sessions *table.SessionSet,
) (Operator, bool, error) {
	const maxStreamingOrderLimit = 500
	if view == nil || len(p.Transforms) < 2 {
		return nil, false, nil
	}
	ft, ok := p.Transforms[0].(*prql.Filter)
	if !ok || ft.Predicate == nil {
		return nil, false, nil
	}
	st, ok := p.Transforms[1].(*prql.Sort)
	if !ok || len(st.Fields) == 0 {
		return nil, false, nil
	}
	idxMeta, k, desc, ok := matchIndexOrderSort(view, st.Fields)
	if !ok || k != len(st.Fields) {
		return nil, false, nil
	}
	bound, hasBound, hasParam, err := lookaheadTakeBoundMeta(p.Transforms[2:], params)
	if err != nil || !hasBound || bound <= 0 || bound > maxStreamingOrderLimit {
		return nil, false, err
	}
	if view.RowCount() < int(bound)*2 {
		return nil, false, nil
	}
	pred, err := rewriteEnumLiterals(ft.Predicate, view.ColumnMeta())
	if err != nil {
		return nil, false, err
	}
	rawFilter := matchRawScanFilter(pred, view, params)
	if rawFilter == nil {
		return nil, false, nil
	}
	if indexOp != nil {
		iso, isIdx := indexOp.(*IndexScanOperator)
		if !isIdx {
			return nil, false, nil
		}
		est, estOK := estimateIndexScanRows(iso)
		if !estOK || est <= int(bound)*2 {
			return nil, false, nil
		}
	}
	orderScan := &IndexOrderScanOperator{
		TableName:      p.Source,
		IndexName:      idxMeta.Name,
		Desc:           desc,
		Limit:          bound,
		WithTies:       false,
		PrefixCols:     k,
		TotalIndexCols: len(idxMeta.Columns),
		SortFields:     st.Fields,
		Params:         params,
		Project:        project,
		RawFilter:      rawFilter,
		FilterPred:     pred,
		Streaming:      true,
		HasParamLimit:  hasParam,
		table:          view,
	}
	applySessions(orderScan, sessions)
	return orderScan, true, nil
}

// matchIndexOrderSort checks whether a leading non-empty prefix of sort fields
// shares a uniform direction and matches a live non-text index whose matched
// columns are non-null and order-preserving. Full matches are preferred over
// partial prefixes.
func matchIndexOrderSort(
	view table.View,
	fields []prql.SortField,
) (idxMeta table.IndexMeta, prefixCols int, desc, ok bool) {
	if len(fields) == 0 {
		return table.IndexMeta{}, 0, false, false
	}
	desc = fields[0].Desc
	colNames := make([]string, 0, len(fields))
	for _, sf := range fields {
		if sf.Desc != desc {
			break
		}
		ref, isRef := sf.Expr.(*prql.ColumnRef)
		if !isRef || len(ref.Path) > 0 {
			break
		}
		colNames = append(colNames, ref.Name)
	}
	if len(colNames) == 0 {
		return table.IndexMeta{}, 0, false, false
	}

	schema := view.Schema()
	metas := view.ColumnMeta()
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) == 0 || view.IndexTree(idx.Name) == nil {
			continue
		}
		matched := 0
		for matched < len(colNames) && matched < len(idx.Columns) {
			if !strings.EqualFold(idx.Columns[matched], colNames[matched]) {
				break
			}
			pos := indexOfColumn(schema, idx.Columns[matched])
			if pos < 0 || pos >= len(metas) {
				break
			}
			if metas[pos].IsNullable || !indexOrderSafeType(metas[pos].TypeID) {
				break
			}
			matched++
		}
		if matched > prefixCols || (matched == prefixCols && matched > 0 && len(idx.Columns) < len(idxMeta.Columns)) {
			idxMeta = idx
			prefixCols = matched
			ok = true
			if prefixCols == len(fields) && len(idx.Columns) == prefixCols {
				return idxMeta, prefixCols, desc, true
			}
		}
	}
	return idxMeta, prefixCols, desc, ok
}

func matchIndexScanSort(
	scan *IndexScanOperator,
	fields []prql.SortField,
) (idxMeta table.IndexMeta, eqCols, matched int, desc, ok bool) {
	if scan == nil || scan.table == nil || len(fields) == 0 || scan.TextPrefix != nil {
		return table.IndexMeta{}, 0, 0, false, false
	}
	var found bool
	for _, idx := range scan.table.Indexes() {
		if idx.Name == scan.IndexName && !idx.IsText {
			idxMeta = idx
			found = true
			break
		}
	}
	if !found {
		return table.IndexMeta{}, 0, 0, false, false
	}
	switch {
	case len(scan.PrefixRefs) > 0:
		eqCols = len(scan.PrefixRefs)
	case scan.Op == token.TokenEq:
		eqCols = 1
	default:
		eqCols = 0
	}
	if eqCols >= len(idxMeta.Columns) {
		return table.IndexMeta{}, 0, 0, false, false
	}
	desc = fields[0].Desc
	schema := scan.table.Schema()
	metas := scan.table.ColumnMeta()
	for i := range eqCols {
		pos := indexOfColumn(schema, idxMeta.Columns[i])
		if pos < 0 || pos >= len(metas) || !indexOrderSafeType(metas[pos].TypeID) {
			return table.IndexMeta{}, 0, 0, false, false
		}
	}
	for _, sf := range fields {
		if sf.Desc != desc {
			break
		}
		ref, isRef := sf.Expr.(*prql.ColumnRef)
		if !isRef || len(ref.Path) > 0 {
			break
		}
		colPos := eqCols + matched
		if colPos >= len(idxMeta.Columns) || !strings.EqualFold(idxMeta.Columns[colPos], ref.Name) {
			break
		}
		pos := indexOfColumn(schema, idxMeta.Columns[colPos])
		if pos < 0 || pos >= len(metas) || metas[pos].IsNullable || !indexOrderSafeType(metas[pos].TypeID) {
			break
		}
		matched++
	}
	return idxMeta, eqCols, matched, desc, matched > 0
}

func indexOrderSafeType(id encoding.TypeID) bool {
	switch id {
	case encoding.TypeInt, encoding.TypeDouble, encoding.TypeVarchar,
		encoding.TypeBoolean, encoding.TypeUUID,
		encoding.TypeDate, encoding.TypeTime, encoding.TypeTimestampTZ:
		return true
	default:
		return id >= encoding.FirstUserTypeID
	}
}

// canPushOuterFilter reports whether a filter on the outer side of a join may be
// pushed below it. The outer is the preserved side of an inner or left join, so
// removing outer rows before the join cannot change the result; a right or full
// join preserves the inner, so an outer-side filter must stay above it.
func canPushOuterFilter(side string) bool {
	switch strings.ToLower(side) {
	case "", "inner", "left":
		return true
	default:
		return false
	}
}

// tryBuildAntiJoin rewrites `join side:left R (on) | filter R.<col> == null`
// into a HashAntiJoinOperator when at least one inner-NULL conjunct checks an
// inner column that is proven non-NULL on matched rows (either an equi-join key
// or a NOT NULL base-table column). Extra conjuncts are partitioned into
// outer-only filters pushed before the anti-join and residual filters above it.
func tryBuildAntiJoin(
	outer Operator,
	inner Operator,
	innerView table.View,
	prefix string,
	joinT *prql.Join,
	joinIdx int,
	matchedFilterIdx int,
	transforms []prql.Transform,
	consumed map[int]bool,
	outerView table.View,
	params []any,
	sessions *table.SessionSet,
) (Operator, bool, error) {
	if !strings.EqualFold(joinT.Side, "left") {
		return nil, false, nil
	}
	nextIdx := joinIdx + 1
	for nextIdx < len(transforms) && consumed[nextIdx] {
		nextIdx++
	}
	if nextIdx >= len(transforms) || nextIdx == matchedFilterIdx {
		return nil, false, nil
	}
	ft, ok := transforms[nextIdx].(*prql.Filter)
	if !ok || ft.Predicate == nil {
		return nil, false, nil
	}
	outerWidth := len(outer.Schema())
	innerWidth := len(inner.Schema())
	keys, residual, hasEqui := equiJoinKeys(joinT.On, outerWidth, innerWidth)
	if !hasEqui {
		return nil, false, nil
	}

	conjuncts := flattenAnd(ft.Predicate)
	matchedNullCheck := false
	var outerExtra, postExtra []prql.Expr
	for _, c := range conjuncts {
		if isProvenNonNullInnerNullCheck(c, outerWidth, innerWidth, keys, innerView) {
			matchedNullCheck = true
			continue
		}
		if refsOnlyOuter(c, outerWidth) {
			outerExtra = append(outerExtra, c)
		} else {
			postExtra = append(postExtra, c)
		}
	}
	if !matchedNullCheck {
		return nil, false, nil
	}

	consumed[nextIdx] = true
	outerMatchesView := outerView != nil && scanView(outer) == outerView
	if len(outerExtra) > 0 {
		outerPred := andAll(outerExtra)
		if outerMatchesView {
			var err error
			outerPred, err = rewriteEnumLiterals(outerPred, outerView.ColumnMeta())
			if err != nil {
				return nil, false, err
			}
		}
		outer = NewFilterOperator(outer, outerPred, params)
	}

	antiOp, err := NewHashAntiJoinOperator(outer, inner, prefix, keys, residual, params)
	if err != nil {
		return nil, false, err
	}
	applySessions(antiOp, sessions)

	var result Operator = antiOp
	if len(postExtra) > 0 {
		postPred := andAll(postExtra)
		if outerMatchesView {
			var err error
			postPred, err = rewriteEnumLiterals(postPred, outerView.ColumnMeta())
			if err != nil {
				return nil, false, err
			}
		}
		result = NewFilterOperator(result, postPred, params)
	}
	return result, true, nil
}

// isProvenNonNullInnerNullCheck reports whether c tests `R.<col> == null` on a
// bare inner column that cannot be NULL in any matched join pair (either it is
// an equi-join key or the base inner column is declared NOT NULL).
func isProvenNonNullInnerNullCheck(
	c prql.Expr,
	outerWidth, innerWidth int,
	keys []joinKey,
	innerView table.View,
) bool {
	isNull, ok := c.(*prql.IsNull)
	if !ok || isNull.Not {
		return false
	}
	ref, ok := isNull.Expr.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return false
	}
	localIdx := ref.Index - outerWidth
	if localIdx < 0 || localIdx >= innerWidth {
		return false
	}
	for _, k := range keys {
		if k.innerExpr == nil && k.innerIdx == localIdx {
			return true
		}
	}
	if innerView != nil {
		metas := innerView.ColumnMeta()
		if localIdx < len(metas) && !metas[localIdx].IsNullable {
			return true
		}
	}
	return false
}

// refsOnlyOuter reports whether every column reference in pred names an outer
// column of a join whose outer side is outerWidth columns wide. Predicates that
// inspect the whole tuple (such as `text.search`) cannot be pushed below a join.
func refsOnlyOuter(pred prql.Expr, outerWidth int) bool {
	if exprHasTextSearch(pred) {
		return false
	}
	only := true
	collectRefs(pred, func(idx int) {
		if idx < 0 || idx >= outerWidth {
			only = false
		}
	})
	return only
}

func exprHasTextSearch(e prql.Expr) bool {
	found := false
	walkCalls(e, func(c *prql.Call) {
		if c.Func == "text.search" || c.Func == "std.text.search" {
			found = true
		}
	})
	return found
}

// takeBounds evaluates a take transform's bounds into a limit and offset. A
// negative limit means unbounded. The bounds are validated here rather than at
// resolve time so that a parameterized bound is checked once it is bound.
func takeBounds(t *prql.Take, params []any) (limit, offset int64, err error) {
	if t.Start != nil {
		start, err := evalTakeBound(t.Start, params)
		if err != nil {
			return 0, 0, err
		}
		if start < 1 {
			return 0, 0, fmt.Errorf("take range start must be >= 1, got %d", start)
		}
		offset = start - 1
	}
	if t.End == nil {
		return -1, offset, nil // unbounded
	}
	end, err := evalTakeBound(t.End, params)
	if err != nil {
		return 0, 0, err
	}
	if t.Start == nil {
		if end < 0 {
			return 0, 0, fmt.Errorf("take count must be non-negative, got %d", end)
		}
		return end, offset, nil
	}
	start := offset + 1
	if end < start {
		return 0, 0, fmt.Errorf("take range end %d is before start %d", end, start)
	}
	return end - start + 1, offset, nil
}

// evalTakeBound evaluates a take bound expression to an integer.
func evalTakeBound(expr prql.Expr, params []any) (int64, error) {
	v, err := Eval(expr, &EvalContext{Params: params})
	if err != nil {
		return 0, err
	}
	n, ok := toInt64(v)
	if !ok {
		return 0, fmt.Errorf("take bound must be an integer, got %T", v)
	}
	return n, nil
}

// hasNonLiteralTakeBound reports whether a take transform's start or end bound
// uses a non-literal expression (such as a query parameter), so callers know the
// resulting limit or offset cannot be reused across different parameter bindings.
func hasNonLiteralTakeBound(t *prql.Take) bool {
	if t == nil {
		return false
	}
	if t.Start != nil {
		if _, ok := t.Start.(*prql.Literal); !ok {
			return true
		}
	}
	if t.End != nil {
		if _, ok := t.End.(*prql.Literal); !ok {
			return true
		}
	}
	return false
}

// enumComparisonOps are the predicates whose operands can be rewritten from a
// string literal to the declared enum member value.
var enumComparisonOps = map[token.Type]bool{
	token.TokenEq:  true,
	token.TokenNeq: true,
	token.TokenLt:  true,
	token.TokenGt:  true,
	token.TokenLte: true,
	token.TokenGte: true,
}

// rewriteEnumLiterals rewrites string literals that appear in comparisons
// against the source's enum columns into enum references carrying the
// declared member value. Rows store declared values, so a bare string literal
// in a predicate would compare type-incompatible values and match nothing.
// The rewrite is plan-local: it allocates new expression nodes and never
// mutates the cached, shared IR pipeline. A label that is not a declared member
// is an error (a typo should not silently match nothing), and composition
// operators recurse so conjunctions and disjunctions rewrite too.
func rewriteEnumLiterals(e prql.Expr, metas []table.ColumnMeta) (prql.Expr, error) {
	bin, ok := e.(*prql.Binary)
	if !ok {
		return e, nil
	}
	if enumComparisonOps[bin.Op] {
		left, err := enumLiteralSide(bin.Left, bin.Right, metas)
		if err != nil {
			return nil, err
		}
		right, err := enumLiteralSide(bin.Right, bin.Left, metas)
		if err != nil {
			return nil, err
		}
		return &prql.Binary{Op: bin.Op, Left: left, Right: right}, nil
	}
	// Compositions: rewrite the nested comparisons.
	left, err := rewriteEnumLiterals(bin.Left, metas)
	if err != nil {
		return nil, err
	}
	right, err := rewriteEnumLiterals(bin.Right, metas)
	if err != nil {
		return nil, err
	}
	return &prql.Binary{Op: bin.Op, Left: left, Right: right}, nil
}

// enumLiteralSide rewrites one side of a comparison when the OTHER side is an
// enum column and this side is a declared label. A label that is not a declared
// member is an error.
func enumLiteralSide(side, other prql.Expr, metas []table.ColumnMeta) (prql.Expr, error) {
	lit, ok := side.(*prql.Literal)
	if !ok {
		return side, nil
	}
	ref, ok := other.(*prql.ColumnRef)
	if !ok || ref.Index < 0 || ref.Index >= len(metas) {
		return side, nil
	}
	meta := metas[ref.Index]
	if meta.Name != ref.Name || len(meta.EnumMemberValues) == 0 {
		return side, nil
	}
	label, ok := lit.Value.(string)
	if !ok {
		return side, nil
	}
	memberValue, found := meta.EnumValueOf(label)
	if !found {
		return nil, fmt.Errorf(
			"%w: %q is not a member of enum column %q",
			ErrInvalidEnumLabel, label, meta.Name,
		)
	}
	return &prql.EnumRef{
		EnumID: int(meta.TypeID),
		Member: label,
		Value:  memberValue,
		Type:   prql.TypeEnum,
	}, nil
}
