package sema

import (
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

// isShadowedWindowIdent reports whether a bare identifier is shadowed by
// quoting, a function parameter, a visible column, or a bound scalar.
func (s *scope) isShadowedWindowIdent(ex *syntax.IdentExpr) bool {
	if ex.Quoted {
		return true
	}
	if s == nil {
		return false
	}
	if _, ok := s.params[ex.Name]; ok {
		return true
	}
	if idx, _, err := lookupColumnSegments(s.columns, []string{ex.Name}); err != nil || idx >= 0 {
		return true
	}
	if s.env != nil {
		if _, ok := s.env.scalar(ex.Name); ok {
			return true
		}
	}
	return false
}

// isWindowCall reports whether an expression is or contains an aggregate/window
// function call, which in `derive` position is a window computation.
func (s *scope) isWindowCall(e syntax.Expr) bool {
	if e == nil {
		return false
	}
	switch ex := e.(type) {
	case *syntax.CallExpr:
		if fn, ok := lookupFunc(ex.Func); ok && fn.Kind == FuncAggregate {
			return true
		}
		for _, a := range ex.Args {
			if s.isWindowCall(a.Value) {
				return true
			}
		}
	case *syntax.IdentExpr:
		if s.isShadowedWindowIdent(ex) {
			return false
		}
		fn, ok := lookupFunc(ex.Name)
		return ok && fn.Kind == FuncAggregate
	case *syntax.FieldAccessExpr:
		return s.isWindowCall(ex.Parent)
	case *syntax.BinaryExpr:
		return s.isWindowCall(ex.Left) || s.isWindowCall(ex.Right)
	case *syntax.UnaryExpr:
		return s.isWindowCall(ex.Expr)
	case *syntax.CaseExpr:
		for _, br := range ex.Branches {
			if s.isWindowCall(br.Condition) || s.isWindowCall(br.Value) {
				return true
			}
		}
	case *syntax.FStringExpr:
		for _, p := range ex.Parts {
			if s.isWindowCall(p.Expr) {
				return true
			}
		}
	case *syntax.TupleExpr:
		for _, f := range ex.Fields {
			if s.isWindowCall(f.Value) {
				return true
			}
		}
	case *syntax.ArrayExpr:
		return slices.ContainsFunc(ex.Items, s.isWindowCall)
	case *syntax.RangeExpr:
		return s.isWindowCall(ex.Start) || s.isWindowCall(ex.End)
	}
	return false
}

// isDirectWindowCall reports whether e is a bare window/aggregate call (not
// wrapped in a composite expression) respecting scope shadowing and quoting.
func (s *scope) isDirectWindowCall(e syntax.Expr) bool {
	switch ex := e.(type) {
	case *syntax.CallExpr:
		fn, ok := lookupFunc(ex.Func)
		return ok && fn.Kind == FuncAggregate
	case *syntax.IdentExpr:
		if s.isShadowedWindowIdent(ex) {
			return false
		}
		fn, ok := lookupFunc(ex.Name)
		return ok && fn.Kind == FuncAggregate
	}
	return false
}

// isDirectAggregateCall reports whether e is a bare aggregate call in
// `aggregate` position (where unquoted stdlib aggregate names take precedence
// over same-named table columns, while quoted identifiers remain column refs).
func isDirectAggregateCall(e syntax.Expr) bool {
	switch ex := e.(type) {
	case *syntax.CallExpr:
		fn, ok := lookupFunc(ex.Func)
		return ok && fn.Kind == FuncAggregate
	case *syntax.IdentExpr:
		if ex.Quoted {
			return false
		}
		fn, ok := lookupFunc(ex.Name)
		return ok && fn.Kind == FuncAggregate
	}
	return false
}

// resolveWindowDeriveMulti lowers a `derive` whose assignments include window
// functions, including composite expressions over window calls (e.g.,
// `diff = x - lag x` or `pct = x * 100.0 / sum x`). When any assignment wraps
// a window call inside a composite expression, the inner window calls are
// extracted into synthetic window columns and followed by a Select projection
// that computes the composite expressions and hides the synthetic columns.
func (s *scope) resolveWindowDeriveMulti(assigns []syntax.Assignment) ([]ir.Transform, *scope, error) {
	hasComposite := false
	for _, a := range assigns {
		if s.isWindowCall(a.Value) && !s.isDirectWindowCall(a.Value) {
			hasComposite = true
			break
		}
	}
	if !hasComposite {
		tr, next, err := s.resolveWindowDerive(assigns)
		if err != nil {
			return nil, nil, err
		}
		return []ir.Transform{tr}, next, nil
	}

	// Build a Window transform computing synthetic columns for every nested
	// window call (plus direct window calls), then a Select projecting the
	// input columns + final composite expressions.
	winAssigns := make([]ir.Assignment, 0, len(assigns))
	winCols := append([]ir.Column(nil), s.columns...)
	finalExprs := make([]ir.Expr, len(assigns))
	finalNames := make([]string, len(assigns))
	finalSegs := make([][]string, len(assigns))

	synIdx := 0
	lowerComposite := func(e syntax.Expr) (ir.Expr, error) {
		resolved, _, err := s.resolveCompositeExpr(
			e,
			func(leaf syntax.Expr) (ir.Expr, bool, error) {
				if !s.isDirectWindowCall(leaf) {
					return nil, false, nil
				}
				callExpr, err := s.resolveWindowExpr(leaf)
				if err != nil {
					return nil, false, err
				}
				var synName string
				for {
					cand := fmt.Sprintf("__win_%d", synIdx)
					synIdx++
					if idx, _, cerr := lookupColumnSegments(winCols, []string{cand}); cerr != nil || idx >= 0 {
						continue
					}
					synName = cand
					break
				}
				idx := len(winCols)
				winAssigns = append(winAssigns, ir.Assignment{
					Name:     synName,
					Segments: []string{synName},
					Value:    callExpr,
				})
				col := s.columnForSegments(callExpr, synName, []string{synName})
				winCols = append(winCols, col)
				return &ir.ColumnRef{
					Index:    idx,
					Name:     synName,
					Segments: []string{synName},
					Type:     col.Type,
					TypeName: col.TypeName,
					EnumID:   col.EnumID,
				}, true, nil
			},
			func(node syntax.Expr) (ir.Expr, bool, error) {
				ex, err := s.resolveExpr(node)
				return ex, false, err
			},
		)
		return resolved, err
	}

	for i, a := range assigns {
		name := a.Name
		var segs []string
		if name == "" {
			var err error
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
			segs = s.inferSegments(a.Value, name)
		} else {
			segs = identsToStrings(a.Segments)
			if len(segs) == 0 {
				segs = []string{name}
			}
		}
		expr, err := lowerComposite(a.Value)
		if err != nil {
			return nil, nil, err
		}
		finalExprs[i] = expr
		finalNames[i] = name
		finalSegs[i] = segs
	}

	// Build final Select: start from original input columns, then replace or
	// append each user assignment (dropping temporary __win_* columns).
	outFields := make([]ir.Expr, len(s.columns))
	outNames := make([]string, len(s.columns))
	outSegs := make([][]string, len(s.columns))
	outCols := append([]ir.Column(nil), s.columns...)
	srcCols := append([]ir.Column(nil), s.sourceCols...)
	for i, c := range s.columns {
		cSegs := effectiveSegments(c)
		outFields[i] = &ir.ColumnRef{
			Index:      i,
			Name:       c.Name,
			Segments:   cSegs,
			RootQuoted: segsNeedsRootQuoted(cSegs, s.provider),
			Type:       c.Type,
			TypeName:   c.TypeName,
			EnumID:     c.EnumID,
		}
		outNames[i] = c.Name
		outSegs[i] = cSegs
	}
	for i, name := range finalNames {
		col := s.columnForSegments(finalExprs[i], name, finalSegs[i])
		if idx, _, err := lookupColumnSegments(outCols, finalSegs[i]); err != nil {
			return nil, nil, err
		} else if idx >= 0 {
			outFields[idx] = finalExprs[i]
			outNames[idx] = name
			outSegs[idx] = finalSegs[i]
			outCols[idx] = col
		} else {
			outFields = append(outFields, finalExprs[i])
			outNames = append(outNames, name)
			outSegs = append(outSegs, finalSegs[i])
			outCols = append(outCols, col)
		}
		s.updateSourceCols(srcCols, finalSegs[i], col)
	}

	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      outCols,
		source:       s.source,
		sourceCols:   srcCols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return []ir.Transform{
		&ir.Window{Assignments: winAssigns},
		&ir.Select{Fields: outFields, Names: outNames, Segments: outSegs},
	}, next, nil
}

// resolveWindowDerive lowers a `derive` whose assignments include window
// functions. Each assignment is resolved against the input columns (not the
// frame the assignments extend) because the window operator evaluates every
// assignment against the same buffered input row. The output frame is the input
// frame with each assignment bound in place (by name) or appended.
func (s *scope) resolveWindowDerive(assigns []syntax.Assignment) (ir.Transform, *scope, error) {
	out := make([]ir.Assignment, len(assigns))
	cols := append([]ir.Column(nil), s.columns...)
	srcCols := append([]ir.Column(nil), s.sourceCols...)
	for i, a := range assigns {
		name := a.Name
		var segs []string
		if name == "" {
			var err error
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
			segs = s.inferSegments(a.Value, name)
		} else {
			segs = identsToStrings(a.Segments)
			if len(segs) == 0 {
				segs = []string{name}
			}
		}
		e, err := s.resolveWindowExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		out[i] = ir.Assignment{Name: name, Segments: segs, Value: e}
		col := s.columnForSegments(e, name, segs)
		if idx, _, err := lookupColumnSegments(cols, segs); err != nil {
			return nil, nil, err
		} else if idx >= 0 {
			cols[idx] = col
		} else {
			cols = append(cols, col)
		}
		s.updateSourceCols(srcCols, segs, col)
	}
	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      cols,
		source:       s.source,
		sourceCols:   srcCols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return &ir.Window{Assignments: out}, next, nil
}

// resolveWindowExpr lowers one window-position expression: an aggregate/window
// call is lowered as a window function, anything else as an ordinary scalar
// expression over the input columns.
func (s *scope) resolveWindowExpr(e syntax.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *syntax.CallExpr:
		if fn, ok := lookupFunc(ex.Func); ok && fn.Kind == FuncAggregate {
			return s.lowerWindowCall(fn, ex.Args)
		}
	case *syntax.IdentExpr:
		if !s.isShadowedWindowIdent(ex) {
			if fn, ok := lookupFunc(ex.Name); ok && fn.Kind == FuncAggregate {
				return s.lowerWindowCall(fn, nil)
			}
		}
	}
	return s.resolveExpr(e)
}

// lowerWindowCall lowers a window function call (`count`, `sum`, `min`, `max`,
// `average`, `count_distinct`, `stddev`, `row_number`, `rank`, `rank_dense`,
// `first`, `last`, `lag`, and `lead`).
func (s *scope) lowerWindowCall(fn Func, args []syntax.CallArg) (ir.Expr, error) {
	switch fn.Name {
	case "std.count", "std.sum", "std.min", "std.max", "std.average",
		"std.count_distinct", "std.stddev":
		return s.lowerAggregateCall(fn, args)
	case "std.row_number":
		if len(args) != 0 {
			return nil, fmt.Errorf("%w: row_number takes no arguments, got %d", ErrInvalidArgument, len(args))
		}
		return &ir.Call{Func: fn.Name, Type: ir.TypeInt}, nil
	case "std.first", "std.last", "std.lag", "std.lead":
		if len(args) != 1 {
			return nil, fmt.Errorf(
				"%w: %s takes one argument, got %d",
				ErrInvalidArgument, strings.TrimPrefix(fn.Name, "std."), len(args),
			)
		}
		arg, err := s.resolveExpr(args[0].Value)
		if err != nil {
			return nil, err
		}
		return &ir.Call{
			Func: fn.Name,
			Args: []ir.CallArg{{Value: arg}},
			Type: ir.ExprType(arg),
		}, nil
	case "std.rank", "std.rank_dense":
		if len(args) != 0 {
			return nil, fmt.Errorf(
				"%w: %s takes no arguments, got %d",
				ErrInvalidArgument, strings.TrimPrefix(fn.Name, "std."), len(args),
			)
		}
		return &ir.Call{Func: fn.Name, Type: ir.TypeInt}, nil
	default:
		return nil, unimplemented("window function " + fn.Name)
	}
}

// resolveWindowMulti lowers the `window` transform. A frame (`rows:`, `range:`,
// `rolling:`, or `expanding:`) selects the rows each aggregate sees; without a
// frame the aggregate is broadcast over the whole partition.
func (s *scope) resolveWindowMulti(call *syntax.CallExpr) ([]ir.Transform, *scope, error) {
	var frame *ir.WindowFrame
	setFrame := func(f *ir.WindowFrame) error {
		if frame != nil {
			return fmt.Errorf("%w: `window` takes one frame", ErrInvalidArgument)
		}
		frame = f
		return nil
	}
	var bodyArg *syntax.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "":
			if bodyArg != nil {
				return nil, nil, fmt.Errorf("%w: `window` takes one body", ErrInvalidArgument)
			}
			bodyArg = a
		case "expanding":
			lit, ok := a.Value.(*syntax.LiteralExpr)
			if !ok || lit.Value != "true" {
				return nil, nil, fmt.Errorf("%w: `window expanding:` takes true", ErrInvalidArgument)
			}
			zero := 0.0
			if err := setFrame(&ir.WindowFrame{Kind: ir.FrameRows, End: &zero}); err != nil {
				return nil, nil, err
			}
		case "rolling":
			n, err := frameInt(a.Value)
			if err != nil {
				return nil, nil, err
			}
			if n < 1 {
				return nil, nil, fmt.Errorf("%w: `window rolling:` takes a positive integer", ErrInvalidArgument)
			}
			start := float64(-(n - 1))
			zero := 0.0
			if err := setFrame(&ir.WindowFrame{Kind: ir.FrameRows, Start: &start, End: &zero}); err != nil {
				return nil, nil, err
			}
		case "rows", "range":
			rng, ok := a.Value.(*syntax.RangeExpr)
			if !ok {
				return nil, nil, fmt.Errorf("%w: `window %s:` takes a range", ErrInvalidArgument, a.Name)
			}
			start, end, err := frameBounds(rng)
			if err != nil {
				return nil, nil, err
			}
			kind := ir.FrameRows
			if a.Name == "range" {
				kind = ir.FrameRange
			}
			if kind == ir.FrameRows {
				if err := requireIntegral(start); err != nil {
					return nil, nil, err
				}
				if err := requireIntegral(end); err != nil {
					return nil, nil, err
				}
			}
			if err := setFrame(&ir.WindowFrame{Kind: kind, Start: start, End: end}); err != nil {
				return nil, nil, err
			}
		default:
			return nil, nil, unimplemented("window frame " + a.Name)
		}
	}
	if bodyArg == nil {
		return nil, nil, fmt.Errorf("%w: `window` requires a body", ErrInvalidArgument)
	}
	bodyCall, ok := bodyArg.Value.(*syntax.CallExpr)
	if !ok {
		return nil, nil, unimplemented("`window` body")
	}
	fn, ok := lookupFunc(bodyCall.Func)
	if !ok || fn.Name != "std.derive" {
		return nil, nil, unimplemented("`window` body other than `derive`")
	}
	bodyTrs, bodyScope, err := s.resolveCallMulti(bodyCall)
	if err != nil {
		return nil, nil, err
	}
	win, ok := bodyTrs[0].(*ir.Window)
	if !ok {
		return nil, nil, unimplemented("`window` body without a window function")
	}
	win.Frame = frame
	return bodyTrs, bodyScope, nil
}

// frameInt resolves a single integer literal, used by `rolling:`.
func frameInt(e syntax.Expr) (int64, error) {
	lit, ok := e.(*syntax.LiteralExpr)
	if !ok {
		return 0, fmt.Errorf("%w: window frame bound must be an integer", ErrInvalidArgument)
	}
	v, err := literal(lit)
	if err != nil {
		return 0, err
	}
	l, ok := v.(*ir.Literal)
	if !ok || l.Type != ir.TypeInt {
		return 0, fmt.Errorf("%w: window frame bound must be an integer", ErrInvalidArgument)
	}
	n, _ := l.Value.(int64)
	return n, nil
}

// frameBounds resolves a `rows:`/`range:` range literal to numeric offsets. A
// nil bound is unbounded on that side.
func frameBounds(rng *syntax.RangeExpr) (*float64, *float64, error) {
	start, err := frameBound(rng.Start)
	if err != nil {
		return nil, nil, err
	}
	end, err := frameBound(rng.End)
	if err != nil {
		return nil, nil, err
	}
	if start == nil && end == nil {
		return nil, nil, fmt.Errorf("%w: window frame must have a start or an end", ErrInvalidArgument)
	}
	return start, end, nil
}

// frameBound resolves one numeric frame bound, accepting a leading unary minus.
func frameBound(e syntax.Expr) (*float64, error) {
	if e == nil {
		return nil, nil
	}
	neg := false
	if u, ok := e.(*syntax.UnaryExpr); ok && u.Op == token.TokenMinus {
		neg = true
		e = u.Expr
	}
	lit, ok := e.(*syntax.LiteralExpr)
	if !ok {
		return nil, fmt.Errorf("%w: window frame bound must be a number", ErrInvalidArgument)
	}
	v, err := literal(lit)
	if err != nil {
		return nil, err
	}
	l, ok := v.(*ir.Literal)
	if !ok {
		return nil, fmt.Errorf("%w: window frame bound must be a number", ErrInvalidArgument)
	}
	var f float64
	switch n := l.Value.(type) {
	case int64:
		f = float64(n)
	case float64:
		f = n
	default:
		return nil, fmt.Errorf("%w: window frame bound must be a number", ErrInvalidArgument)
	}
	if neg {
		f = -f
	}
	return &f, nil
}

// requireIntegral rejects a fractional `rows` frame bound.
func requireIntegral(f *float64) error {
	if f == nil {
		return nil
	}
	if *f != float64(int64(*f)) {
		return fmt.Errorf("%w: `rows` frame bounds must be integers", ErrInvalidArgument)
	}
	return nil
}
