package sema

import (
	"fmt"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

// resolveJoin resolves a join against the combined schema. The joined
// relation's columns are prefixed with the relation's alias (or its table name
// when unaliased), matching the executor's combined schema, so `on` and later
// transforms can address them unambiguously.
// resolveJoin resolves a `join` call against the combined schema. The joined
// relation's columns are prefixed with the relation's alias (or its table name
// when unaliased), matching the executor's combined schema, so the condition and
// later transforms can address them unambiguously.
func (s *scope) resolveJoin(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	side := "inner"
	var relArg, condArg *syntax.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch {
		case a.Name == "side":
			id, ok := a.Value.(*syntax.IdentExpr)
			if !ok {
				return nil, nil, fmt.Errorf(
					"%w: join `side` must be an identifier",
					ErrInvalidArgument,
				)
			}
			normalized := strings.ToLower(id.Name)
			switch normalized {
			case ir.JoinInner, ir.JoinLeft, ir.JoinRight, ir.JoinFull, ir.JoinSemi, ir.JoinAnti:
				side = normalized
			default:
				return nil, nil, fmt.Errorf(
					"%w: unsupported join side %q (want inner, left, right, full, semi, or anti)",
					ErrInvalidArgument, id.Name,
				)
			}
		case a.Name != "":
			return nil, nil, fmt.Errorf("%w: unknown join parameter %q", ErrInvalidArgument, a.Name)
		case relArg == nil:
			relArg = a
		case condArg == nil:
			condArg = a
		default:
			return nil, nil, fmt.Errorf(
				"%w: join takes a relation and a condition",
				ErrInvalidArgument,
			)
		}
	}
	if relArg == nil || condArg == nil {
		return nil, nil, fmt.Errorf(
			"%w: join requires a relation and a condition",
			ErrInvalidArgument,
		)
	}

	var (
		table   string
		relPipe *ir.Pipeline
		inner   []ir.Column
		err     error
	)
	isCTEOrSub := false
	switch rv := relArg.Value.(type) {
	case *syntax.CallExpr, *syntax.ArrayExpr:
		isCTEOrSub = true
	case *syntax.IdentExpr:
		if !rv.Quoted && s.env != nil {
			if _, ok := s.env.relation(rv.Name); ok {
				isCTEOrSub = true
				table = rv.Name
			} else if uf, ok := s.env.lookupUserFunc(rv.Name); ok && len(uf.params) == 0 {
				isCTEOrSub = true
				table = rv.Name
			}
		}
	}
	var prefixSegs []string
	if isCTEOrSub {
		relPipe, inner, err = resolveRelationArgWithCount(*relArg, s.provider, s.env, s.inlineCount, s.scalarBudget)
		if err != nil {
			return nil, nil, err
		}
		if relArg.Alias != "" {
			table = relArg.Alias
		}
		if table == "" {
			table = "that"
		}
		prefixSegs = []string{table}
	} else {
		relIdents, ok := exprIdents(relArg.Value)
		if !ok {
			return nil, nil, fmt.Errorf("%w: cannot determine a name for %T", ErrInvalidArgument, relArg.Value)
		}
		prefixSegs = identsToStrings(relIdents)
		table = joinStrings(prefixSegs)
		rawCols, err := s.provider.Schema(table)
		if err != nil {
			return nil, nil, err
		}
		inner = enrichColumns(rawCols, s.provider)
	}
	if relArg.Alias != "" {
		prefixSegs = []string{relArg.Alias}
	}
	prefixed := make([]ir.Column, len(inner))
	for i, c := range inner {
		prefixed[i] = c
		cSegs := effectiveSegments(c)
		segs := make([]string, 0, len(prefixSegs)+len(cSegs))
		segs = append(segs, prefixSegs...)
		segs = append(segs, cSegs...)
		prefixed[i].Segments = segs
		prefixed[i].Name = joinStrings(segs)
	}

	combined := make([]ir.Column, 0, len(s.columns)+len(prefixed))
	combined = append(combined, s.columns...)
	combined = append(combined, prefixed...)

	onScope := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      combined,
		source:       s.source,
		sourceCols:   s.sourceCols,
		thisCols:     s.columns,
		thatCols:     inner,
		thatOffset:   len(s.columns),
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	on, err := resolveJoinCondition(onScope, condArg.Value)
	if err != nil {
		return nil, nil, err
	}

	outCols := combined
	if side == ir.JoinSemi || side == ir.JoinAnti {
		outCols = s.columns
	}
	joined := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      outCols,
		source:       s.source,
		sourceCols:   s.sourceCols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return &ir.Join{
		Table:    table,
		Alias:    relArg.Alias,
		Relation: relPipe,
		On:       on,
		Side:     side,
		Columns:  prefixed,
	}, joined, nil
}

// resolveJoinCondition lowers a join's condition expression. A PRQL array of
// conditions (`[==a, ==b]`) is lowered to their conjunction; non-boolean
// conditions are rejected so callers never silently receive zero rows.
func resolveJoinCondition(onScope *scope, cond syntax.Expr) (ir.Expr, error) {
	if arr, ok := cond.(*syntax.ArrayExpr); ok {
		if len(arr.Items) == 0 {
			return nil, fmt.Errorf("%w: join condition list must not be empty", ErrInvalidArgument)
		}
		var combined ir.Expr
		for _, item := range arr.Items {
			part, err := resolveJoinCondition(onScope, item)
			if err != nil {
				return nil, err
			}
			if combined == nil {
				combined = part
				continue
			}
			combined = &ir.Binary{Op: token.TokenAnd, Left: combined, Right: part, Type: ir.TypeBool}
		}
		return combined, nil
	}
	on, err := onScope.resolveExpr(cond)
	if err != nil {
		return nil, err
	}
	if t := ir.ExprType(on); t != ir.TypeBool && t != ir.TypeUnknown {
		return nil, fmt.Errorf("%w: join condition must be boolean, got %s", ErrInvalidArgument, t)
	}
	return on, nil
}

// resolveAggregateMulti lowers `aggregate { … }`, supporting both direct
// aggregate calls (`sum x`, `count`) and composite expressions over aggregates
// (`avg_manual = sum x / count`, `spread = max x - min x`). Composite
// expressions extract their inner aggregate calls into an *ir.Aggregate
// followed by an *ir.Select.
func (s *scope) resolveAggregateMulti(call *syntax.CallExpr) ([]ir.Transform, *scope, error) {
	return s.resolveAggregateWithOffset(call, 0)
}

func (s *scope) resolveAggregateWithOffset(
	call *syntax.CallExpr,
	keyOffset int,
) ([]ir.Transform, *scope, error) {
	assigns, err := assignmentsFromArgs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	if len(assigns) == 0 {
		return nil, nil, fmt.Errorf(
			"%w: `aggregate` requires at least one assignment",
			ErrInvalidArgument,
		)
	}
	for i := range assigns {
		expanded, err := s.expandUserFuncsAST(assigns[i].Value)
		if err != nil {
			return nil, nil, err
		}
		assigns[i].Value = expanded
	}

	hasComposite := false
	for _, a := range assigns {
		if !isDirectAggregateCall(a.Value) {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		out := make([]ir.Assignment, len(assigns))
		cols := make([]ir.Column, len(assigns))
		for i, a := range assigns {
			val, err := s.resolveAggregateExpr(a.Value)
			if err != nil {
				return nil, nil, err
			}
			name := a.Name
			var segs []string
			if name == "" {
				name = aggregateColumnName(a.Value)
				if name == "" {
					return nil, nil, fmt.Errorf("%w: aggregate expression requires an alias", ErrInvalidArgument)
				}
				segs = []string{name}
			} else {
				segs = identsToStrings(a.Segments)
				if len(segs) == 0 {
					segs = []string{name}
				}
			}
			out[i] = ir.Assignment{Name: name, Segments: segs, Value: val}
			cols[i] = s.columnForSegments(val, name, segs)
		}
		next := &scope{
			provider:     s.provider,
			env:          s.env,
			columns:      cols,
			sourceCols:   cols,
			inlineCount:  s.inlineCount,
			scalarBudget: s.scalarBudget,
		}
		return []ir.Transform{&ir.Aggregate{Assignments: out}}, next, nil
	}

	// Extract every nested aggregate call into baseAggs and rewrite each
	// assignment into a post-aggregate scalar expression referencing keyOffset+i.
	baseAggs := make([]ir.Assignment, 0, len(assigns))
	finalFields := make([]ir.Expr, len(assigns))
	finalNames := make([]string, len(assigns))
	finalSegs := make([][]string, len(assigns))
	finalCols := make([]ir.Column, len(assigns))

	lowerAggExpr := func(e syntax.Expr) (ir.Expr, bool, error) {
		return s.resolveCompositeExpr(
			e,
			func(leaf syntax.Expr) (ir.Expr, bool, error) {
				if !isDirectAggregateCall(leaf) {
					return nil, false, nil
				}
				aggVal, err := s.resolveAggregateExpr(leaf)
				if err != nil {
					return nil, false, err
				}
				synName := fmt.Sprintf("__agg_%d", len(baseAggs))
				idx := keyOffset + len(baseAggs)
				baseAggs = append(baseAggs, ir.Assignment{Name: synName, Segments: []string{synName}, Value: aggVal})
				typ, typeName, enumID := exprTypeIdentity(aggVal)
				return &ir.ColumnRef{
					Index:    idx,
					Name:     synName,
					Segments: []string{synName},
					Type:     typ,
					TypeName: typeName,
					EnumID:   enumID,
				}, true, nil
			},
			func(node syntax.Expr) (ir.Expr, bool, error) {
				switch ex := node.(type) {
				case *syntax.LiteralExpr:
					lit, err := literal(ex)
					return lit, false, err
				case *syntax.ParamExpr:
					return &ir.Param{Name: ex.Name, Index: ex.Index, Type: ir.TypeUnknown}, false, nil
				case *syntax.FieldAccessExpr:
					if idents, ok := fieldAccessIdents(ex); ok {
						if _, colErr := s.resolveColumnIdents(idents); colErr == nil {
							return nil, false, unimplemented("non-aggregate expression in `aggregate`")
						}
						if ref, ok, err := s.resolveEnumRef(ex); err != nil {
							return nil, false, err
						} else if ok {
							return ref, false, nil
						}
						if !idents[0].Quoted {
							if path := dottedPath(ex); nullaryFuncs[strings.ToLower(path)] {
								res, err := s.resolveExpr(&syntax.CallExpr{Func: path, Position: ex.Pos()})
								return res, false, err
							}
						}
					}
					return nil, false, unimplemented("non-aggregate expression in `aggregate`")
				case *syntax.IdentExpr:
					if !ex.Quoted && s.env != nil {
						if idx, _, err := lookupColumnSegments(s.columns, []string{ex.Name}); err == nil && idx < 0 {
							if bound, ok := s.env.scalar(ex.Name); ok {
								if cerr := chargeIRExpr(bound, s.scalarBudget); cerr != nil {
									return nil, false, cerr
								}
								return bound, false, nil
							}
						}
					}
					return nil, false, unimplemented("non-aggregate expression in `aggregate`")
				default:
					return nil, false, unimplemented("non-aggregate expression in `aggregate`")
				}
			},
		)
	}

	for i, a := range assigns {
		expr, hasAgg, err := lowerAggExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		if !hasAgg {
			return nil, nil, unimplemented("non-aggregate expression in `aggregate`")
		}
		name := a.Name
		var segs []string
		if name == "" {
			name = aggregateColumnName(a.Value)
			if name == "" {
				return nil, nil, fmt.Errorf("%w: aggregate expression requires an alias", ErrInvalidArgument)
			}
			segs = []string{name}
		} else {
			segs = identsToStrings(a.Segments)
			if len(segs) == 0 {
				segs = []string{name}
			}
		}
		finalFields[i] = expr
		finalNames[i] = name
		finalSegs[i] = segs
		finalCols[i] = s.columnForSegments(expr, name, segs)
	}

	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      finalCols,
		sourceCols:   finalCols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return []ir.Transform{
		&ir.Aggregate{Assignments: baseAggs},
		&ir.Select{Fields: finalFields, Names: finalNames, Segments: finalSegs},
	}, next, nil
}

// resolveGroupMulti lowers `group {keys} (body)`, supporting both single-call
// bodies (`aggregate`, `take`, window `derive`, `window`) and multi-step
// pipeline bodies (`filter`/`derive`/`sort` before the grouped step, plus
// trailing transforms after it).
func (s *scope) resolveGroupMulti(call *syntax.CallExpr) ([]ir.Transform, *scope, error) {
	if len(call.Args) != 2 {
		return nil, nil, fmt.Errorf(
			"%w: `group` takes a key tuple and a pipeline, got %d arguments",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	keyArg, bodyArg := call.Args[0], call.Args[1]
	if keyArg.Name != "" || bodyArg.Name != "" {
		return nil, nil, fmt.Errorf("%w: `group` does not take named arguments", ErrInvalidArgument)
	}

	keyAssigns, err := assignmentsFromArgs([]syntax.CallArg{keyArg})
	if err != nil {
		return nil, nil, err
	}

	resolveKeys := func(sc *scope) ([]ir.Assignment, []ir.Column, error) {
		keys := make([]ir.Assignment, len(keyAssigns))
		keyCols := make([]ir.Column, len(keyAssigns))
		for i, a := range keyAssigns {
			e, err := sc.resolveExpr(a.Value)
			if err != nil {
				return nil, nil, err
			}
			name := a.Name
			var segs []string
			if name == "" {
				name, err = sc.inferName(a.Value)
				if err != nil {
					return nil, nil, err
				}
				segs = sc.inferSegments(a.Value, name)
			} else {
				segs = identsToStrings(a.Segments)
				if len(segs) == 0 {
					segs = []string{name}
				}
			}
			keys[i] = ir.Assignment{Name: name, Segments: segs, Value: e}
			keyCols[i] = sc.columnForSegments(e, name, segs)
		}
		return keys, keyCols, nil
	}

	// Collect body steps: a parenthesized pipeline like `(filter x > 0 | aggregate { ... })`
	// parses as a nested CallExpr chain where each step receives the previous
	// step as its trailing positional argument.
	bodyCall, ok := bodyArg.Value.(*syntax.CallExpr)
	if !ok {
		return nil, nil, unimplemented("`group` body")
	}
	bodyCalls := flattenGroupBodyCalls(bodyCall)

	var emitted []ir.Transform
	work := s
	grouped := false

	for _, step := range bodyCalls {
		if grouped {
			// Trailing transforms after the grouped operation (`filter`, `derive`,
			// `select`, `sort`, `take`, etc.) run on the grouped output.
			trs, next, err := work.resolveCallMulti(step)
			if err != nil {
				return nil, nil, err
			}
			emitted = append(emitted, trs...)
			work = next
			continue
		}

		fn, ok := lookupFunc(step.Func)
		if !ok {
			return nil, nil, unimplemented("`group` body")
		}
		switch fn.Name {
		case "std.filter", "std.sort":
			rt, next, err := work.resolveCall(step)
			if err != nil {
				return nil, nil, err
			}
			emitted = append(emitted, rt)
			work = next

		case "std.derive":
			trs, bodyScope, err := work.resolveDeriveMulti(step)
			if err != nil {
				return nil, nil, err
			}
			if win, isWin := trs[0].(*ir.Window); isWin {
				keys, _, err := resolveKeys(work)
				if err != nil {
					return nil, nil, err
				}
				emitted = append(emitted, &ir.Group{Keys: keys, Body: win})
				if len(trs) > 1 {
					emitted = append(emitted, trs[1:]...)
				}
				work = &scope{
					provider:     work.provider,
					env:          work.env,
					columns:      bodyScope.columns,
					source:       work.source,
					sourceCols:   bodyScope.sourceCols,
					inlineCount:  work.inlineCount,
					scalarBudget: work.scalarBudget,
				}
				grouped = true
			} else {
				// Non-window derive before the grouped step.
				emitted = append(emitted, trs...)
				work = bodyScope
			}

		case "std.window":
			trs, bodyScope, err := work.resolveWindowMulti(step)
			if err != nil {
				return nil, nil, err
			}
			win, ok := trs[0].(*ir.Window)
			if !ok {
				return nil, nil, unimplemented("`group` body")
			}
			keys, _, err := resolveKeys(work)
			if err != nil {
				return nil, nil, err
			}
			emitted = append(emitted, &ir.Group{Keys: keys, Body: win})
			if len(trs) > 1 {
				emitted = append(emitted, trs[1:]...)
			}
			work = &scope{
				provider:     work.provider,
				env:          work.env,
				columns:      bodyScope.columns,
				source:       work.source,
				sourceCols:   bodyScope.sourceCols,
				inlineCount:  work.inlineCount,
				scalarBudget: work.scalarBudget,
			}
			grouped = true

		case "std.aggregate":
			keys, keyCols, err := resolveKeys(work)
			if err != nil {
				return nil, nil, err
			}
			trs, bodyScope, err := work.resolveAggregateWithOffset(step, len(keyCols))
			if err != nil {
				return nil, nil, err
			}
			agg, ok := trs[0].(*ir.Aggregate)
			if !ok {
				return nil, nil, unimplemented("`group` body other than `aggregate`")
			}
			emitted = append(emitted, &ir.Group{Keys: keys, Body: agg})
			if len(trs) > 1 {
				// Prepend key columns to the post-aggregate composite Select.
				if sel, ok := trs[1].(*ir.Select); ok {
					fullFields := make([]ir.Expr, 0, len(keyCols)+len(sel.Fields))
					fullNames := make([]string, 0, len(keyCols)+len(sel.Names))
					fullSegs := make([][]string, 0, len(keyCols)+len(sel.Segments))
					for i, kc := range keyCols {
						kSegs := effectiveSegments(kc)
						fullFields = append(fullFields, &ir.ColumnRef{
							Index:      i,
							Name:       kc.Name,
							Segments:   kSegs,
							RootQuoted: segsNeedsRootQuoted(kSegs, work.provider),
							Type:       kc.Type,
							TypeName:   kc.TypeName,
							EnumID:     kc.EnumID,
						})
						fullNames = append(fullNames, kc.Name)
						fullSegs = append(fullSegs, kSegs)
					}
					fullFields = append(fullFields, sel.Fields...)
					fullNames = append(fullNames, sel.Names...)
					fullSegs = append(fullSegs, sel.Segments...)
					emitted = append(emitted, &ir.Select{Fields: fullFields, Names: fullNames, Segments: fullSegs})
				}
			}
			cols := make([]ir.Column, 0, len(keyCols)+len(bodyScope.columns))
			cols = append(cols, keyCols...)
			cols = append(cols, bodyScope.columns...)
			work = &scope{
				provider:     work.provider,
				env:          work.env,
				columns:      cols,
				sourceCols:   cols,
				inlineCount:  work.inlineCount,
				scalarBudget: work.scalarBudget,
			}
			grouped = true

		case "std.take":
			keys, _, err := resolveKeys(work)
			if err != nil {
				return nil, nil, err
			}
			body, _, err := work.resolveTake(step)
			if err != nil {
				return nil, nil, err
			}
			emitted = append(emitted, &ir.Group{Keys: keys, Body: body})
			grouped = true

		default:
			return nil, nil, unimplemented("`group` body other than `aggregate`, `take`, or a window `derive`")
		}
	}

	if !grouped {
		return nil, nil, unimplemented("`group` body other than `aggregate`, `take`, or a window `derive`")
	}
	return emitted, work, nil
}

// flattenGroupBodyCalls unpacks a piped transform chain inside `group {keys} (step1 | step2 | ...)`
// into an ordered slice of individual transform calls.
func flattenGroupBodyCalls(call *syntax.CallExpr) []*syntax.CallExpr {
	posCount := 0
	lastPosIdx := -1
	for i := range call.Args {
		if call.Args[i].Name == "" {
			posCount++
			lastPosIdx = i
		}
	}
	if posCount >= 2 && lastPosIdx >= 0 {
		if prev, ok := call.Args[lastPosIdx].Value.(*syntax.CallExpr); ok {
			if fn, found := lookupFunc(prev.Func); found && fn.Kind == FuncTransform {
				stripped := *call
				stripped.Args = make([]syntax.CallArg, 0, len(call.Args)-1)
				stripped.Args = append(stripped.Args, call.Args[:lastPosIdx]...)
				stripped.Args = append(stripped.Args, call.Args[lastPosIdx+1:]...)
				return append(flattenGroupBodyCalls(prev), &stripped)
			}
		}
	}
	return []*syntax.CallExpr{call}
}

// resolveAppend lowers `append [by:{position|name}] rel`. The relation is a
// table name, a relation literal, or a parenthesized pipeline.
func (s *scope) resolveAppend(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	by := "position"
	var relArg *syntax.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch {
		case a.Name == "by":
			id, ok := a.Value.(*syntax.IdentExpr)
			if !ok {
				return nil, nil, fmt.Errorf(
					"%w: append `by` must be an identifier",
					ErrInvalidArgument,
				)
			}
			by = id.Name
		case a.Name != "":
			return nil, nil, fmt.Errorf("%w: unknown append parameter %q", ErrInvalidArgument, a.Name)
		case relArg == nil:
			relArg = a
		default:
			return nil, nil, fmt.Errorf("%w: append takes one relation", ErrInvalidArgument)
		}
	}
	if relArg == nil {
		return nil, nil, fmt.Errorf("%w: append requires a relation", ErrInvalidArgument)
	}
	rel, cols, err := resolveRelationArgWithCount(*relArg, s.provider, s.env, s.inlineCount, s.scalarBudget)
	if err != nil {
		return nil, nil, err
	}
	switch by {
	case "position":
		if len(cols) != len(s.columns) {
			return nil, nil, fmt.Errorf(
				"%w: append by:position requires the same number of columns on both sides (%d vs %d)",
				ErrInvalidArgument, len(s.columns), len(cols),
			)
		}
		return &ir.SetOp{Kind: "append", Relation: rel}, s, nil
	case "name":
		merged := mergeColumns(s.columns, cols)
		next := &scope{
			provider:     s.provider,
			env:          s.env,
			columns:      merged,
			sourceCols:   merged,
			inlineCount:  s.inlineCount,
			scalarBudget: s.scalarBudget,
		}
		return &ir.SetOp{Kind: "append", Relation: rel, ByName: true}, next, nil
	default:
		return nil, nil, fmt.Errorf(
			"%w: append `by` must be `position` or `name`, got %q",
			ErrInvalidArgument, by,
		)
	}
}

// resolveSetOp lowers `remove rel` or `intersect rel`. The two sides must have
// the same number of columns; the output keeps the left's schema.
func (s *scope) resolveSetOp(call *syntax.CallExpr, kind string) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 || call.Args[0].Name != "" {
		return nil, nil, fmt.Errorf("%w: %s takes one relation", ErrInvalidArgument, kind)
	}
	rel, cols, err := resolveRelationArgWithCount(call.Args[0], s.provider, s.env, s.inlineCount, s.scalarBudget)
	if err != nil {
		return nil, nil, err
	}
	if len(cols) != len(s.columns) {
		return nil, nil, fmt.Errorf(
			"%w: %s requires the same number of columns on both sides (%d vs %d)",
			ErrInvalidArgument, kind, len(s.columns), len(cols),
		)
	}
	return &ir.SetOp{Kind: kind, Relation: rel}, s, nil
}

// resolveRelationArgWithCount lowers a relation argument (a table name, a relation
// literal, or a parenthesized pipeline) into an IR pipeline plus its columns.
func resolveRelationArgWithCount(
	arg syntax.CallArg,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (*ir.Pipeline, []ir.Column, error) {
	arg.Name = ""
	p, sc, err := resolveFromWithCount(
		&syntax.CallExpr{Args: []syntax.CallArg{arg}},
		provider,
		env,
		inlineCount,
		scalarBudget,
	)
	if err != nil {
		return nil, nil, err
	}
	if p.Source == "" && p.Relation == nil && p.Subquery != nil && len(p.Transforms) == 0 {
		return p.Subquery, sc.columns, nil
	}
	return p, sc.columns, nil
}

// mergeColumns returns the union of two column lists, left-first, matching by
// case-insensitive name.
func mergeColumns(left, right []ir.Column) []ir.Column {
	merged := make([]ir.Column, 0, len(left)+len(right))
	seen := make(map[string]bool, len(left)+len(right))
	add := func(cols []ir.Column) {
		for _, c := range cols {
			key := strings.ToLower(c.Name)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, c)
		}
	}
	add(left)
	add(right)
	return merged
}

// resolveAggregateExpr lowers an expression in aggregate position, supporting
// aggregate calls (and bare zero-arg names such as `count`) and composite
// arithmetic/case expressions containing nested aggregate calls.
func (s *scope) resolveAggregateExpr(e syntax.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *syntax.CallExpr:
		fn, ok := lookupFunc(ex.Func)
		if !ok {
			return nil, unknownFunc(ex.Func)
		}
		if fn.Kind != FuncAggregate {
			return nil, fmt.Errorf(
				"%w: %q is not an aggregate function",
				ErrInvalidArgument,
				ex.Func,
			)
		}
		return s.lowerAggregateCall(fn, ex.Args)
	case *syntax.IdentExpr:
		if fn, ok := lookupFunc(ex.Name); ok && fn.Kind == FuncAggregate {
			return s.lowerAggregateCall(fn, nil)
		}
	}
	return nil, unimplemented("non-aggregate expression in `aggregate`")
}

// lowerAggregateCall lowers a recognized aggregate function call (`count`,
// `count_distinct`, `stddev`, `sum`, `min`, `max`, and `average`).
func (s *scope) lowerAggregateCall(fn Func, args []syntax.CallArg) (ir.Expr, error) {
	switch fn.Name {
	case "std.count":
		if len(args) > 1 {
			return nil, fmt.Errorf(
				"%w: `count` takes at most one argument, got %d",
				ErrInvalidArgument,
				len(args),
			)
		}
		out := make([]ir.CallArg, len(args))
		for i, a := range args {
			r, err := s.resolveExpr(a.Value)
			if err != nil {
				return nil, err
			}
			out[i] = ir.CallArg{Name: a.Name, Value: r}
		}
		return &ir.Call{Func: fn.Name, Args: out, Type: ir.TypeInt}, nil
	case "std.sum", "std.min", "std.max", "std.average", "std.count_distinct", "std.stddev":
		if len(args) != 1 {
			return nil, fmt.Errorf(
				"%w: `%s` takes exactly one argument, got %d",
				ErrInvalidArgument,
				strings.TrimPrefix(fn.Name, "std."),
				len(args),
			)
		}
		arg, err := s.resolveExpr(args[0].Value)
		if err != nil {
			return nil, err
		}
		// `average`/`stddev` always yield a float and `count_distinct` an int;
		// `sum` is an int only over an int argument and a float otherwise;
		// `min`/`max` keep the argument's type.
		typ := ir.ExprType(arg)
		switch fn.Name {
		case "std.average", "std.stddev":
			typ = ir.TypeFloat
		case "std.count_distinct":
			typ = ir.TypeInt
		case "std.sum":
			if typ != ir.TypeInt {
				typ = ir.TypeFloat
			}
		}
		return &ir.Call{Func: fn.Name, Args: []ir.CallArg{{Value: arg}}, Type: typ}, nil
	default:
		return nil, unimplemented(fn.Name)
	}
}

// aggregateColumnName infers the output column name of an unnamed aggregate
// assignment from the function it calls (`count this` -> `count`).
func aggregateColumnName(e syntax.Expr) string {
	call, ok := e.(*syntax.CallExpr)
	if !ok {
		if id, ok := e.(*syntax.IdentExpr); ok {
			return id.Name
		}
		return ""
	}
	name := call.Func
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// resolveSelectExclude resolves `select !{ … }`: it keeps every visible column
// except those named in the exclusion list, projecting them in order.
func (s *scope) resolveSelectExclude(excluded [][]string) (ir.Transform, *scope, error) {
	fields := make([]ir.Expr, 0, len(s.columns))
	names := make([]string, 0, len(s.columns))
	segsList := make([][]string, 0, len(s.columns))
	cols := make([]ir.Column, 0, len(s.columns))
	for i, c := range s.columns {
		cSegs := effectiveSegments(c)
		if s.isExcludedSegments(cSegs, excluded) {
			continue
		}
		fields = append(fields, &ir.ColumnRef{
			Index:      i,
			Name:       c.Name,
			Segments:   cSegs,
			RootQuoted: segsNeedsRootQuoted(cSegs, s.provider),
			Type:       c.Type,
			TypeName:   c.TypeName,
			EnumID:     c.EnumID,
		})
		names = append(names, c.Name)
		segsList = append(segsList, cSegs)
		cols = append(cols, c)
	}
	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      cols,
		source:       s.source,
		sourceCols:   columnSetOf(cols, s.sourceCols),
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return &ir.Select{Fields: fields, Names: names, Segments: segsList}, next, nil
}

// isExcludedSegments reports whether colSegs matches any discrete exclusion path.
func (s *scope) isExcludedSegments(colSegs []string, paths [][]string) bool {
	for _, p := range paths {
		if len(p) >= 2 && p[len(p)-1] == "*" {
			prefix := p[:len(p)-1]
			if len(colSegs) > len(prefix) && segmentsEqualFold(colSegs[:len(prefix)], prefix) {
				return true
			}
			if segmentsEqualFold(colSegs, prefix) {
				return true
			}
			if len(prefix) == 1 && strings.EqualFold(prefix[0], s.source) &&
				columnSegmentsContainsFold(s.sourceCols, colSegs) {
				return true
			}
			continue
		}
		if segmentsEqualFold(colSegs, p) {
			return true
		}
	}
	return false
}

func columnSegmentsContainsFold(cols []ir.Column, segs []string) bool {
	for _, c := range cols {
		if segmentsEqualFold(effectiveSegments(c), segs) {
			return true
		}
	}
	return false
}

// columnContainsFold reports whether cols contains a column named name
// (case-insensitively).
func columnContainsFold(cols []ir.Column, name string) bool {
	return indexOfColumnFold(cols, name) >= 0
}

// indexOfColumnFold returns the index of the first column whose name matches
// case-insensitively, or -1.
func indexOfColumnFold(cols []ir.Column, name string) int {
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// columnSetOf returns the columns of cols that were also in prev, preserving the
// source-relation membership across a projection.
func columnSetOf(cols, prev []ir.Column) []ir.Column {
	var out []ir.Column
	for _, c := range cols {
		if columnContainsFold(prev, c.Name) {
			out = append(out, c)
		}
	}
	return out
}

// resolveSearch lowers a `search` full-text transform:
// `search <expr> [on:...] [weights:...] [score:...] [index:...] [mode:...]`.
func (s *scope) resolveSearch(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	var (
		queryArg *syntax.CallArg
		on       []string
		hasOn    bool
		weights  []ir.SearchWeight
		hasW     bool
		score    string
		hasScore bool
		index    string
		hasIndex bool
		mode     = "forgiving"
		hasMode  bool
	)

	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "":
			if a.Alias != "" {
				return nil, nil, fmt.Errorf("%w: `search` query cannot be aliased", ErrInvalidArgument)
			}
			if queryArg != nil {
				return nil, nil, fmt.Errorf("%w: `search` takes one query expression", ErrInvalidArgument)
			}
			queryArg = a
		case "on":
			if hasOn {
				return nil, nil, fmt.Errorf("%w: duplicate `on:` option in `search`", ErrInvalidArgument)
			}
			hasOn = true
			cols, err := parseSearchOn(a.Value)
			if err != nil {
				return nil, nil, err
			}
			on = cols
		case "weights":
			if hasW {
				return nil, nil, fmt.Errorf("%w: duplicate `weights:` option in `search`", ErrInvalidArgument)
			}
			hasW = true
			ws, err := parseSearchWeights(a.Value)
			if err != nil {
				return nil, nil, err
			}
			weights = ws
		case "score":
			if hasScore {
				return nil, nil, fmt.Errorf("%w: duplicate `score:` option in `search`", ErrInvalidArgument)
			}
			hasScore = true
			id, ok := a.Value.(*syntax.IdentExpr)
			if !ok || id.Name == "" {
				return nil, nil, fmt.Errorf("%w: `search score:` must be a column identifier", ErrInvalidArgument)
			}
			score = id.Name
		case "index":
			if hasIndex {
				return nil, nil, fmt.Errorf("%w: duplicate `index:` option in `search`", ErrInvalidArgument)
			}
			hasIndex = true
			id, ok := a.Value.(*syntax.IdentExpr)
			if !ok || id.Name == "" {
				return nil, nil, fmt.Errorf("%w: `search index:` must be an index identifier", ErrInvalidArgument)
			}
			index = id.Name
		case "mode":
			if hasMode {
				return nil, nil, fmt.Errorf("%w: duplicate `mode:` option in `search`", ErrInvalidArgument)
			}
			hasMode = true
			id, ok := a.Value.(*syntax.IdentExpr)
			if !ok {
				return nil, nil, fmt.Errorf("%w: `search mode:` must be `forgiving` or `strict`", ErrInvalidArgument)
			}
			m := strings.ToLower(id.Name)
			if m != "forgiving" && m != "strict" {
				return nil, nil, fmt.Errorf(
					"%w: invalid search mode %q (want forgiving or strict)",
					ErrInvalidArgument,
					id.Name,
				)
			}
			mode = m
		default:
			return nil, nil, fmt.Errorf("%w: unknown search option %q", ErrInvalidArgument, a.Name)
		}
	}

	if queryArg == nil {
		return nil, nil, fmt.Errorf("%w: `search` requires a query expression", ErrInvalidArgument)
	}
	qExpr, err := s.resolveExpr(queryArg.Value)
	if err != nil {
		return nil, nil, err
	}
	if p, ok := qExpr.(*ir.Param); ok && p.Type == ir.TypeUnknown {
		cp := *p
		cp.Type = ir.TypeText
		qExpr = &cp
	}
	if qt := ir.ExprType(qExpr); qt != ir.TypeText && qt != ir.TypeUnknown {
		return nil, nil, fmt.Errorf("%w: `search` query must be text, got %s", ErrTypeMismatch, qt)
	}

	var onCols []ir.ColumnRef
	if len(s.columns) > 0 && len(on) > 0 {
		onCols = make([]ir.ColumnRef, len(on))
		for i, colName := range on {
			idx, col, err := lookupColumnSegments(s.columns, []string{colName})
			if err != nil {
				return nil, nil, err
			}
			if idx < 0 {
				return nil, nil, fmt.Errorf("%w: search column %q", ErrColumnNotFound, colName)
			}
			if col.Type != ir.TypeUnknown && col.Type != ir.TypeText {
				return nil, nil, fmt.Errorf(
					"%w: search column %q must be text, got %s",
					ErrTypeMismatch,
					colName,
					col.Type,
				)
			}
			onCols[i] = ir.ColumnRef{
				Index:    idx,
				Name:     col.Name,
				Segments: effectiveSegments(col),
				Type:     col.Type,
				TypeName: col.TypeName,
				EnumID:   col.EnumID,
			}
		}
	}

	if len(weights) > 0 {
		onSet := make(map[string]struct{}, len(on))
		for _, c := range on {
			onSet[strings.ToLower(c)] = struct{}{}
		}
		for _, w := range weights {
			if len(on) > 0 {
				if _, ok := onSet[strings.ToLower(w.Column)]; !ok {
					return nil, nil, fmt.Errorf(
						"%w: weight column %q is not in `on:` list",
						ErrInvalidArgument,
						w.Column,
					)
				}
			} else if len(s.columns) > 0 {
				idx, col, err := lookupColumnSegments(s.columns, []string{w.Column})
				if err != nil {
					return nil, nil, err
				}
				if idx < 0 {
					return nil, nil, fmt.Errorf("%w: search weight column %q", ErrColumnNotFound, w.Column)
				}
				if col.Type != ir.TypeUnknown && col.Type != ir.TypeText {
					return nil, nil, fmt.Errorf(
						"%w: search column %q must be text, got %s",
						ErrTypeMismatch,
						w.Column,
						col.Type,
					)
				}
			}
		}
	}

	next := s
	if score != "" {
		cols := append([]ir.Column(nil), s.columns...)
		scoreCol := ir.Column{
			Name:     score,
			Segments: []string{score},
			Type:     ir.TypeFloat,
		}
		if idx := indexOfColumnFold(cols, score); idx >= 0 {
			cols[idx] = scoreCol
		} else {
			cols = append(cols, scoreCol)
		}
		srcCols := s.sourceCols
		if sidx := indexOfColumnFold(srcCols, score); sidx >= 0 {
			srcCols = append([]ir.Column(nil), s.sourceCols...)
			srcCols[sidx] = scoreCol
		}
		next = &scope{
			provider:     s.provider,
			env:          s.env,
			columns:      cols,
			source:       s.source,
			sourceCols:   srcCols,
			inlineCount:  s.inlineCount,
			scalarBudget: s.scalarBudget,
		}
	}

	return &ir.SearchTransform{
		Query:   qExpr,
		On:      on,
		OnCols:  onCols,
		Weights: weights,
		Score:   score,
		Index:   index,
		Mode:    mode,
	}, next, nil
}

func parseSearchOn(e syntax.Expr) ([]string, error) {
	switch ex := e.(type) {
	case *syntax.IdentExpr:
		return []string{ex.Name}, nil
	case *syntax.TupleExpr:
		if len(ex.Fields) == 0 {
			return nil, fmt.Errorf("%w: `search on:` requires at least one column", ErrInvalidArgument)
		}
		cols := make([]string, len(ex.Fields))
		seen := make(map[string]struct{}, len(ex.Fields))
		for i, f := range ex.Fields {
			if f.Name != "" {
				return nil, fmt.Errorf("%w: `search on:` fields must not be named", ErrInvalidArgument)
			}
			id, ok := f.Value.(*syntax.IdentExpr)
			if !ok {
				return nil, fmt.Errorf("%w: `search on:` elements must be column identifiers", ErrInvalidArgument)
			}
			key := strings.ToLower(id.Name)
			if _, dup := seen[key]; dup {
				return nil, fmt.Errorf("%w: duplicate column %q in `search on:`", ErrDuplicateName, id.Name)
			}
			seen[key] = struct{}{}
			cols[i] = id.Name
		}
		return cols, nil
	default:
		return nil, fmt.Errorf("%w: `search on:` must be an identifier or tuple of identifiers", ErrInvalidArgument)
	}
}

func parseSearchWeights(e syntax.Expr) ([]ir.SearchWeight, error) {
	tup, ok := e.(*syntax.TupleExpr)
	if !ok || len(tup.Fields) == 0 {
		return nil, fmt.Errorf("%w: `search weights:` must be a non-empty tuple", ErrInvalidArgument)
	}
	weights := make([]ir.SearchWeight, len(tup.Fields))
	seen := make(map[string]struct{}, len(tup.Fields))
	for i, f := range tup.Fields {
		if f.Name == "" || len(f.Segments) > 1 {
			return nil, fmt.Errorf(
				"%w: `search weights:` entries must be single-segment `col = weight`",
				ErrInvalidArgument,
			)
		}
		key := strings.ToLower(f.Name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%w: duplicate column %q in `search weights:`", ErrDuplicateName, f.Name)
		}
		seen[key] = struct{}{}

		lit, ok := f.Value.(*syntax.LiteralExpr)
		if !ok {
			return nil, fmt.Errorf(
				"%w: `search weights:` value for %q must be a positive number",
				ErrInvalidArgument,
				f.Name,
			)
		}
		v, err := literal(lit)
		if err != nil {
			return nil, err
		}
		l, ok := v.(*ir.Literal)
		if !ok {
			return nil, fmt.Errorf(
				"%w: `search weights:` value for %q must be a positive number",
				ErrInvalidArgument,
				f.Name,
			)
		}
		var w float64
		switch n := l.Value.(type) {
		case int64:
			w = float64(n)
		case float64:
			w = n
		default:
			return nil, fmt.Errorf(
				"%w: `search weights:` value for %q must be a positive number",
				ErrInvalidArgument,
				f.Name,
			)
		}
		if w <= 0 {
			return nil, fmt.Errorf("%w: `search weights:` weight for %q must be positive", ErrInvalidArgument, f.Name)
		}
		weights[i] = ir.SearchWeight{Column: f.Name, Weight: w}
	}
	return weights, nil
}
