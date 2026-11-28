package sema

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// resolveJoin resolves a join against the combined schema. The joined
// relation's columns are prefixed with the relation's alias (or its table name
// when unaliased), matching the executor's combined schema, so `on` and later
// transforms can address them unambiguously.
// resolveJoin resolves a `join` call against the combined schema. The joined
// relation's columns are prefixed with the relation's alias (or its table name
// when unaliased), matching the executor's combined schema, so the condition and
// later transforms can address them unambiguously.
func (s *scope) resolveJoin(call *ast.CallExpr) (ir.Transform, *scope, error) {
	side := "inner"
	var relArg, condArg *ast.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch {
		case a.Name == "side":
			id, ok := a.Value.(*ast.IdentExpr)
			if !ok {
				return nil, nil, fmt.Errorf(
					"%w: join `side` must be an identifier",
					ErrInvalidArgument,
				)
			}
			normalized := strings.ToLower(id.Name)
			switch normalized {
			case "inner", "left", "right", "full":
				side = normalized
			default:
				return nil, nil, fmt.Errorf(
					"%w: unsupported join side %q (want inner, left, right, or full)",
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
	case *ast.CallExpr, *ast.ArrayExpr:
		isCTEOrSub = true
	case *ast.IdentExpr:
		if _, ok := s.env.relation(rv.Name); ok {
			isCTEOrSub = true
			table = rv.Name
		}
	}
	if isCTEOrSub {
		relPipe, inner, err = resolveRelationArg(*relArg, s.provider, s.env)
		if err != nil {
			return nil, nil, err
		}
		if table == "" {
			table = relArg.Alias
		}
		if table == "" {
			table = "that"
		}
	} else {
		table, err = exprName(relArg.Value)
		if err != nil {
			return nil, nil, err
		}
		inner, err = s.provider.Schema(table)
		if err != nil {
			return nil, nil, err
		}
	}
	prefix := table
	if relArg.Alias != "" {
		prefix = relArg.Alias
	}
	prefixed := make([]ir.Column, len(inner))
	for i, c := range inner {
		prefixed[i] = c
		if !strings.Contains(c.Name, ".") {
			prefixed[i].Name = prefix + "." + c.Name
		}
	}

	combined := make([]ir.Column, 0, len(s.columns)+len(prefixed))
	combined = append(combined, s.columns...)
	combined = append(combined, prefixed...)

	onScope := &scope{
		provider:   s.provider,
		env:        s.env,
		columns:    combined,
		source:     s.source,
		sourceCols: s.sourceCols,
		thisCols:   s.columns,
		thatCols:   inner,
		thatOffset: len(s.columns),
	}
	on, err := resolveJoinCondition(onScope, condArg.Value)
	if err != nil {
		return nil, nil, err
	}

	joined := &scope{
		provider:   s.provider,
		env:        s.env,
		columns:    combined,
		source:     s.source,
		sourceCols: s.sourceCols,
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
func resolveJoinCondition(onScope *scope, cond ast.Expr) (ir.Expr, error) {
	if arr, ok := cond.(*ast.ArrayExpr); ok {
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
	if t := exprType(on); t != ir.TypeBool && t != ir.TypeUnknown {
		return nil, fmt.Errorf("%w: join condition must be boolean, got %s", ErrInvalidArgument, t)
	}
	return on, nil
}

// resolveAggregateMulti lowers `aggregate { … }`, supporting both direct
// aggregate calls (`sum x`, `count`) and composite expressions over aggregates
// (`avg_manual = sum x / count`, `spread = max x - min x`). Composite
// expressions extract their inner aggregate calls into an *ir.Aggregate
// followed by an *ir.Select.
func (s *scope) resolveAggregateMulti(call *ast.CallExpr) ([]ir.Transform, *scope, error) {
	return s.resolveAggregateWithOffset(call, 0)
}

func (s *scope) resolveAggregateWithOffset(
	call *ast.CallExpr,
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

	hasComposite := false
	for _, a := range assigns {
		if !isDirectWindowCall(a.Value) {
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
			if name == "" {
				name = aggregateColumnName(a.Value)
			}
			out[i] = ir.Assignment{Name: name, Value: val}
			cols[i] = columnFor(val, name)
		}
		next := &scope{provider: s.provider, env: s.env, columns: cols, sourceCols: cols}
		return []ir.Transform{&ir.Aggregate{Assignments: out}}, next, nil
	}

	// Extract every nested aggregate call into baseAggs and rewrite each
	// assignment into a post-aggregate scalar expression referencing keyOffset+i.
	baseAggs := make([]ir.Assignment, 0, len(assigns))
	finalFields := make([]ir.Expr, len(assigns))
	finalNames := make([]string, len(assigns))
	finalCols := make([]ir.Column, len(assigns))

	var lowerAggExpr func(e ast.Expr) (ir.Expr, bool, error)
	lowerAggExpr = func(e ast.Expr) (ir.Expr, bool, error) {
		if isDirectWindowCall(e) {
			aggVal, err := s.resolveAggregateExpr(e)
			if err != nil {
				return nil, false, err
			}
			synName := fmt.Sprintf("__agg_%d", len(baseAggs))
			idx := keyOffset + len(baseAggs)
			baseAggs = append(baseAggs, ir.Assignment{Name: synName, Value: aggVal})
			return &ir.ColumnRef{Index: idx, Name: synName, Type: exprType(aggVal)}, true, nil
		}
		switch ex := e.(type) {
		case *ast.BinaryExpr:
			l, lHas, err := lowerAggExpr(ex.Left)
			if err != nil {
				return nil, false, err
			}
			r, rHas, err := lowerAggExpr(ex.Right)
			if err != nil {
				return nil, false, err
			}
			return &ir.Binary{Op: ex.Op, Left: l, Right: r, Type: binaryType(ex.Op, l, r)}, lHas || rHas, nil
		case *ast.UnaryExpr:
			inner, has, err := lowerAggExpr(ex.Expr)
			if err != nil {
				return nil, false, err
			}
			return &ir.Unary{Op: ex.Op, Expr: inner, Type: unaryType(ex.Op, inner)}, has, nil
		case *ast.LiteralExpr:
			lit, err := literal(ex)
			return lit, false, err
		case *ast.ParamExpr:
			return &ir.Param{Name: ex.Name, Type: ir.TypeUnknown}, false, nil
		case *ast.CaseExpr:
			branches := make([]ir.CaseBranch, len(ex.Branches))
			has := false
			var typ ir.Type
			for i, br := range ex.Branches {
				c, ch, err := lowerAggExpr(br.Condition)
				if err != nil {
					return nil, false, err
				}
				v, vh, err := lowerAggExpr(br.Value)
				if err != nil {
					return nil, false, err
				}
				has = has || ch || vh
				branches[i] = ir.CaseBranch{Condition: c, Value: v}
				if typ == ir.TypeUnknown {
					typ = exprType(v)
				}
			}
			return &ir.Case{Branches: branches, Type: typ}, has, nil
		default:
			return nil, false, unimplemented("non-aggregate expression in `aggregate`")
		}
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
		if name == "" {
			name = aggregateColumnName(a.Value)
		}
		finalFields[i] = expr
		finalNames[i] = name
		finalCols[i] = columnFor(expr, name)
	}

	next := &scope{provider: s.provider, env: s.env, columns: finalCols, sourceCols: finalCols}
	return []ir.Transform{
		&ir.Aggregate{Assignments: baseAggs},
		&ir.Select{Fields: finalFields, Names: finalNames},
	}, next, nil
}

// resolveGroupMulti lowers `group {keys} (body)`, supporting both single-call
// bodies (`aggregate`, `take`, window `derive`, `window`) and multi-step
// pipeline bodies (`filter`/`derive`/`sort` before the grouped step, plus
// trailing transforms after it).
func (s *scope) resolveGroupMulti(call *ast.CallExpr) ([]ir.Transform, *scope, error) {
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

	keyAssigns, err := assignmentsFromArgs([]ast.CallArg{keyArg})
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
			if name == "" {
				name, err = sc.inferName(a.Value)
				if err != nil {
					return nil, nil, err
				}
			}
			keys[i] = ir.Assignment{Name: name, Value: e}
			keyCols[i] = columnFor(e, name)
		}
		return keys, keyCols, nil
	}

	// Collect body steps: a parenthesized pipeline like `(filter x > 0 | aggregate { ... })`
	// parses as a nested CallExpr chain where each step receives the previous
	// step as its trailing positional argument.
	bodyCall, ok := bodyArg.Value.(*ast.CallExpr)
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
					provider:   work.provider,
					env:        work.env,
					columns:    bodyScope.columns,
					source:     work.source,
					sourceCols: work.sourceCols,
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
				provider:   work.provider,
				env:        work.env,
				columns:    bodyScope.columns,
				source:     work.source,
				sourceCols: work.sourceCols,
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
					for i, kc := range keyCols {
						fullFields = append(fullFields, &ir.ColumnRef{Index: i, Name: kc.Name, Type: kc.Type})
						fullNames = append(fullNames, kc.Name)
					}
					fullFields = append(fullFields, sel.Fields...)
					fullNames = append(fullNames, sel.Names...)
					emitted = append(emitted, &ir.Select{Fields: fullFields, Names: fullNames})
				}
			}
			cols := make([]ir.Column, 0, len(keyCols)+len(bodyScope.columns))
			cols = append(cols, keyCols...)
			cols = append(cols, bodyScope.columns...)
			work = &scope{provider: work.provider, env: work.env, columns: cols, sourceCols: cols}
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
func flattenGroupBodyCalls(call *ast.CallExpr) []*ast.CallExpr {
	posCount := 0
	lastPosIdx := -1
	for i := range call.Args {
		if call.Args[i].Name == "" {
			posCount++
			lastPosIdx = i
		}
	}
	if posCount >= 2 && lastPosIdx >= 0 {
		if prev, ok := call.Args[lastPosIdx].Value.(*ast.CallExpr); ok {
			if fn, found := lookupFunc(prev.Func); found && fn.Kind == FuncTransform {
				stripped := *call
				stripped.Args = make([]ast.CallArg, 0, len(call.Args)-1)
				stripped.Args = append(stripped.Args, call.Args[:lastPosIdx]...)
				stripped.Args = append(stripped.Args, call.Args[lastPosIdx+1:]...)
				return append(flattenGroupBodyCalls(prev), &stripped)
			}
		}
	}
	return []*ast.CallExpr{call}
}

// resolveAppend lowers `append [by:{position|name}] rel`. The relation is a
// table name, a relation literal, or a parenthesized pipeline.
func (s *scope) resolveAppend(call *ast.CallExpr) (ir.Transform, *scope, error) {
	by := "position"
	var relArg *ast.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch {
		case a.Name == "by":
			id, ok := a.Value.(*ast.IdentExpr)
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
	rel, cols, err := resolveRelationArg(*relArg, s.provider, s.env)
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
		next := &scope{provider: s.provider, env: s.env, columns: merged, sourceCols: merged}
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
func (s *scope) resolveSetOp(call *ast.CallExpr, kind string) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 || call.Args[0].Name != "" {
		return nil, nil, fmt.Errorf("%w: %s takes one relation", ErrInvalidArgument, kind)
	}
	rel, cols, err := resolveRelationArg(call.Args[0], s.provider, s.env)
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

// resolveRelationArg lowers a relation argument (a table name, a relation
// literal, or a parenthesized pipeline) into an IR pipeline plus its columns.
func resolveRelationArg(arg ast.CallArg, provider SchemaProvider, env *Env) (*ir.Pipeline, []ir.Column, error) {
	arg.Name = ""
	p, scope, err := resolveFrom(&ast.CallExpr{Args: []ast.CallArg{arg}}, provider, env)
	if err != nil {
		return nil, nil, err
	}
	return p, scope.columns, nil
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

// resolveAggregateExpr lowers an expression in aggregate position. Only an
// aggregate function call is supported in this slice; anything else is gated as
// unimplemented. A bare aggregate name (`count`) parses as an identifier and is
// treated as a zero-argument call.
func (s *scope) resolveAggregateExpr(e ast.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ast.CallExpr:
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
	case *ast.IdentExpr:
		if fn, ok := lookupFunc(ex.Name); ok && fn.Kind == FuncAggregate {
			return s.lowerAggregateCall(fn, nil)
		}
	}
	return nil, unimplemented("non-aggregate expression in `aggregate`")
}

// lowerAggregateCall lowers a recognized aggregate function call. `count`,
// `sum`, `min`, `max`, and `average` are implemented; the rest are gated as
// unimplemented.
func (s *scope) lowerAggregateCall(fn Func, args []ast.CallArg) (ir.Expr, error) {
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
		typ := exprType(arg)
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
func aggregateColumnName(e ast.Expr) string {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		if id, ok := e.(*ast.IdentExpr); ok {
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
func (s *scope) resolveSelectExclude(excluded []string) (ir.Transform, *scope, error) {
	fields := make([]ir.Expr, 0, len(s.columns))
	names := make([]string, 0, len(s.columns))
	cols := make([]ir.Column, 0, len(s.columns))
	for i, c := range s.columns {
		if s.isExcluded(c.Name, excluded) {
			continue
		}
		fields = append(fields, &ir.ColumnRef{Index: i, Name: c.Name, Type: c.Type})
		names = append(names, c.Name)
		cols = append(cols, c)
	}
	next := &scope{
		provider:   s.provider,
		env:        s.env,
		columns:    cols,
		source:     s.source,
		sourceCols: columnSetOf(cols, s.sourceCols),
	}
	return &ir.Select{Fields: fields, Names: names}, next, nil
}

// isExcluded reports whether the column name matches any exclusion path. A path
// ending in `.*` excludes a whole relation: columns prefixed with `rel.`, and —
// when `rel` is the starting relation — its (unprefixed) source columns.
func (s *scope) isExcluded(name string, paths []string) bool {
	for _, p := range paths {
		if prefix, ok := strings.CutSuffix(p, ".*"); ok {
			if strings.EqualFold(name, prefix) || strings.HasPrefix(name, prefix+".") {
				return true
			}
			if strings.EqualFold(prefix, s.source) && columnContainsFold(s.sourceCols, name) {
				return true
			}
			continue
		}
		if strings.EqualFold(name, p) {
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
