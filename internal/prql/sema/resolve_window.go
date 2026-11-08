package sema

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// isWindowCall reports whether an expression is an aggregate/window function
// call, which in `derive` position is a window computation.
func isWindowCall(e ast.Expr) bool {
	switch ex := e.(type) {
	case *ast.CallExpr:
		fn, ok := lookupFunc(ex.Func)
		return ok && fn.Kind == FuncAggregate
	case *ast.IdentExpr:
		fn, ok := lookupFunc(ex.Name)
		return ok && fn.Kind == FuncAggregate
	}
	return false
}

// resolveWindowDerive lowers a `derive` whose assignments include window
// functions. Each assignment is resolved against the input columns — not the
// frame the assignments extend — because the window operator evaluates every
// assignment against the same buffered input row. The output frame is the input
// frame with each assignment bound in place (by name) or appended.
func (s *scope) resolveWindowDerive(assigns []ast.Assignment) (ir.Transform, *scope, error) {
	out := make([]ir.Assignment, len(assigns))
	cols := append([]ir.Column(nil), s.columns...)
	for i, a := range assigns {
		name := a.Name
		if name == "" {
			var err error
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
		}
		e, err := s.resolveWindowExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		out[i] = ir.Assignment{Name: name, Value: e}
		col := columnFor(e, name)
		if idx := indexOfColumnFold(cols, name); idx >= 0 {
			cols[idx] = col
		} else {
			cols = append(cols, col)
		}
	}
	next := &scope{
		provider:   s.provider,
		env:        s.env,
		columns:    cols,
		source:     s.source,
		sourceCols: s.sourceCols,
	}
	return &ir.Window{Assignments: out}, next, nil
}

// resolveWindowExpr lowers one window-position expression: an aggregate/window
// call is lowered as a window function, anything else as an ordinary scalar
// expression over the input columns.
func (s *scope) resolveWindowExpr(e ast.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ast.CallExpr:
		if fn, ok := lookupFunc(ex.Func); ok && fn.Kind == FuncAggregate {
			return s.lowerWindowCall(fn, ex.Args)
		}
	case *ast.IdentExpr:
		if fn, ok := lookupFunc(ex.Name); ok && fn.Kind == FuncAggregate {
			return s.lowerWindowCall(fn, nil)
		}
	}
	return s.resolveExpr(e)
}

// lowerWindowCall lowers a window function call. The whole-relation aggregates
// reuse the aggregate lowering; `row_number`, `first`, `last`, `lag`, and `lead`
// are order-sensitive. `rank`, `rank_dense`, `all`, `any`, and `concat_array`
// (and any partition/frame form) are gated as unimplemented.
func (s *scope) lowerWindowCall(fn Func, args []ast.CallArg) (ir.Expr, error) {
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
			Type: exprType(arg),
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

// resolveWindow lowers the `window` transform. A frame (`rows:`, `range:`,
// `rolling:`, or `expanding:`) selects the rows each aggregate sees; without a
// frame the aggregate is broadcast over the whole partition.
func (s *scope) resolveWindow(call *ast.CallExpr) (ir.Transform, *scope, error) {
	var frame *ir.WindowFrame
	setFrame := func(f *ir.WindowFrame) error {
		if frame != nil {
			return fmt.Errorf("%w: `window` takes one frame", ErrInvalidArgument)
		}
		frame = f
		return nil
	}
	var bodyArg *ast.CallArg
	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "":
			if bodyArg != nil {
				return nil, nil, fmt.Errorf("%w: `window` takes one body", ErrInvalidArgument)
			}
			bodyArg = a
		case "expanding":
			lit, ok := a.Value.(*ast.LiteralExpr)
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
			rng, ok := a.Value.(*ast.RangeExpr)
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
	bodyCall, ok := bodyArg.Value.(*ast.CallExpr)
	if !ok {
		return nil, nil, unimplemented("`window` body")
	}
	fn, ok := lookupFunc(bodyCall.Func)
	if !ok || fn.Name != "std.derive" {
		return nil, nil, unimplemented("`window` body other than `derive`")
	}
	body, bodyScope, err := s.resolveCall(bodyCall)
	if err != nil {
		return nil, nil, err
	}
	win, ok := body.(*ir.Window)
	if !ok {
		return nil, nil, unimplemented("`window` body without a window function")
	}
	win.Frame = frame
	return win, bodyScope, nil
}

// frameInt resolves a single integer literal, used by `rolling:`.
func frameInt(e ast.Expr) (int64, error) {
	lit, ok := e.(*ast.LiteralExpr)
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
func frameBounds(rng *ast.RangeExpr) (*float64, *float64, error) {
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
func frameBound(e ast.Expr) (*float64, error) {
	if e == nil {
		return nil, nil
	}
	neg := false
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.TokenMinus {
		neg = true
		e = u.Expr
	}
	lit, ok := e.(*ast.LiteralExpr)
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
