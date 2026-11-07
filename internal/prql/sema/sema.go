// Package sema performs semantic analysis on the PRQL AST: it resolves names
// against a schema and lowers the syntax tree into the resolved, typed IR.
//
// It is the single home for the conformance work that is semantic rather than
// syntactic — name resolution, null normalization, and (later) scoping, the
// stdlib, and type checking. It depends only on the front-end packages (ast,
// ir, token) and never on storage.
package sema

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// SchemaProvider supplies the resolved schema of a named relation and the
// declared enum types. The engine adapts its catalog to this interface; the
// front-end never imports the catalog.
type SchemaProvider interface {
	// Schema returns the columns of the named relation, or an error if the
	// relation is unknown.
	Schema(name string) ([]ir.Column, error)

	// Enum returns a declared enum type by name. ok is false if the name is not
	// a declared enum.
	Enum(name string) (ir.EnumType, bool)
}

// Resolve lowers a parsed pipeline into a resolved IR pipeline.
func Resolve(stmt *ast.PipelineStmt, provider SchemaProvider) (*ir.Pipeline, error) {
	return resolvePipeline(stmt, provider, NewEnv())
}

// resolvePipeline lowers a pipeline against env, so `let` bindings resolve in
// its expressions and its source.
func resolvePipeline(
	stmt *ast.PipelineStmt,
	provider SchemaProvider,
	env *Env,
) (*ir.Pipeline, error) {
	if stmt == nil {
		return nil, fmt.Errorf("%w: nil pipeline", ErrInvalidPipeline)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: no schema provider", ErrInvalidPipeline)
	}
	p, err := resolvePipelineCalls(stmt.Calls, provider, env)
	if err != nil {
		return nil, err
	}
	p.Explain = stmt.Explain
	return p, nil
}

// resolvePipelineCalls lowers a flat list of pipeline calls into an IR pipeline.
// The first call must be `from`, which establishes the source relation; the rest
// are transforms resolved by name.
func resolvePipelineCalls(calls []ast.Expr, provider SchemaProvider, env *Env) (*ir.Pipeline, error) {
	if len(calls) == 0 {
		return nil, fmt.Errorf("%w: empty pipeline", ErrInvalidPipeline)
	}

	head, ok := calls[0].(*ast.CallExpr)
	if !ok || !isFromCall(head) {
		return nil, fmt.Errorf("%w, got %s", ErrPipelineSource, describeExpr(calls[0]))
	}
	p, scope, err := resolveFrom(head, provider, env)
	if err != nil {
		return nil, err
	}

	for _, c := range calls[1:] {
		call, ok := c.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf(
				"%w: expected a transform call, got %s",
				ErrInvalidPipeline,
				describeExpr(c),
			)
		}
		rt, next, err := scope.resolveCall(call)
		if err != nil {
			return nil, err
		}
		p.Transforms = append(p.Transforms, rt)
		if err := attachWindowOrder(p.Transforms); err != nil {
			return nil, err
		}
		scope = next
	}

	p.Columns = scope.columns
	return p, nil
}

// attachWindowOrder copies the immediately preceding `sort`'s fields into the
// window transform just appended, so `rank`/`rank_dense` rank against it. A
// window that uses rank without a preceding sort is rejected: there is no
// defined ordering to rank against.
func attachWindowOrder(transforms []ir.Transform) error {
	if len(transforms) == 0 {
		return nil
	}
	var win *ir.Window
	switch t := transforms[len(transforms)-1].(type) {
	case *ir.Window:
		win = t
	case *ir.Group:
		if w, ok := t.Body.(*ir.Window); ok {
			win = w
		}
	}
	if win == nil {
		return nil
	}
	if len(transforms) >= 2 {
		if sort, ok := transforms[len(transforms)-2].(*ir.Sort); ok {
			win.Order = sort.Fields
		}
	}
	if windowNeedsOrder(win.Assignments) && len(win.Order) == 0 {
		return fmt.Errorf("%w: rank requires a preceding `sort`", ErrInvalidArgument)
	}
	if win.Frame != nil && win.Frame.Kind == ir.FrameRange && len(win.Order) != 1 {
		return fmt.Errorf(
			"%w: a `range` window frame requires exactly one preceding `sort` field",
			ErrInvalidArgument,
		)
	}
	return nil
}

// windowNeedsOrder reports whether any assignment is a rank/rank_dense call.
func windowNeedsOrder(assigns []ir.Assignment) bool {
	for _, a := range assigns {
		if call, ok := a.Value.(*ir.Call); ok {
			if call.Func == "std.rank" || call.Func == "std.rank_dense" {
				return true
			}
		}
	}
	return false
}

// resolveFrom lowers a `from` call into the source of an IR pipeline: a table
// (optionally aliased), an inline relation literal, or a subquery.
func resolveFrom(call *ast.CallExpr, provider SchemaProvider, env *Env) (*ir.Pipeline, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `from` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	arg := call.Args[0]
	if arg.Name != "" {
		return nil, nil, fmt.Errorf(
			"%w: `from` does not take a named argument %q",
			ErrInvalidArgument,
			arg.Name,
		)
	}

	p := &ir.Pipeline{}
	var cols []ir.Column
	sourceName := ""

	switch v := arg.Value.(type) {
	case *ast.ArrayExpr:
		rel, err := resolveRelation(v.Items, env)
		if err != nil {
			return nil, nil, err
		}
		p.Relation = rel
		cols = rel.Columns

	case *ast.CallExpr:
		inner, err := flattenPipelineExpr(v)
		if err != nil {
			return nil, nil, err
		}
		sub, err := resolvePipelineCalls(inner, provider, env)
		if err != nil {
			return nil, nil, err
		}
		p.Subquery = sub
		cols = sub.Columns

	case *ast.IdentExpr:
		// A `let`-bound relation shadows a table of the same name: the local
		// binding is inlined as a subquery.
		if rel, ok := env.relation(v.Name); ok {
			p.Subquery = rel
			cols = rel.Columns
			sourceName = v.Name
			break
		}
		p.Source = v.Name
		sourceName = v.Name

	case *ast.FieldAccessExpr:
		p.Source = dottedPath(v)
		sourceName = p.Source

	default:
		return nil, nil, fmt.Errorf(
			"%w: `from` expects a table, relation literal, or subquery, got %s",
			ErrPipelineSource, describeExpr(arg.Value),
		)
	}

	if p.Source != "" {
		c, err := provider.Schema(p.Source)
		if err != nil {
			return nil, nil, err
		}
		cols = c
	}
	// An alias (`from e = employees`) replaces the source name for qualified
	// references; the planner still reads the real relation.
	if arg.Alias != "" && sourceName != "" {
		sourceName = arg.Alias
	}

	return p, &scope{
		provider:   provider,
		columns:    cols,
		source:     sourceName,
		sourceCols: cols,
		env:        env,
	}, nil
}

// flattenPipelineExpr lowers a nested call chain — the result of parsing a
// parenthesized pipeline such as `from (from x | take 1)` — into a flat list of
// pipeline calls. The outermost call is the last transform, and its final
// positional argument is the input pipeline.
func flattenPipelineExpr(e ast.Expr) ([]ast.Expr, error) {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return nil, fmt.Errorf(
			"%w: expected a pipeline, got %s",
			ErrInvalidPipeline,
			describeExpr(e),
		)
	}
	if isFromCall(call) {
		return []ast.Expr{call}, nil
	}
	if len(call.Args) == 0 {
		return nil, fmt.Errorf(
			"%w: transform %q requires an input relation",
			ErrInvalidPipeline,
			call.Func,
		)
	}
	last := call.Args[len(call.Args)-1]
	if last.Name != "" {
		return nil, fmt.Errorf(
			"%w: transform %q requires a positional input relation",
			ErrInvalidPipeline,
			call.Func,
		)
	}
	inner, err := flattenPipelineExpr(last.Value)
	if err != nil {
		return nil, err
	}
	trimmed := *call
	trimmed.Args = call.Args[:len(call.Args)-1]
	return append(inner, &trimmed), nil
}

// isFromCall reports whether call is the `from` transform.
func isFromCall(call *ast.CallExpr) bool {
	fn, ok := lookupFunc(call.Func)
	return ok && fn.Name == "std.from"
}

// describeExpr returns a short human-readable description of an expression for
// error messages.
func describeExpr(e ast.Expr) string {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return fmt.Sprintf("%q", ex.Name)
	case *ast.CallExpr:
		return fmt.Sprintf("call to %q", ex.Func)
	default:
		return fmt.Sprintf("%T", e)
	}
}

// resolveRelation lowers an inline relation literal (`from [{a=1}, {a=2}]`) into
// an ir.Relation. Rows must be tuples with the same named fields in the same
// order; field values are resolved against an empty scope, so they may be
// literals or parameters but not column references.
func resolveRelation(rows []ast.Expr, env *Env) (*ir.Relation, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: must have at least one row", ErrInvalidRelation)
	}
	first, ok := rows[0].(*ast.TupleExpr)
	if !ok {
		return nil, fmt.Errorf("%w: rows must be tuples, got %T", ErrInvalidRelation, rows[0])
	}
	names := make([]string, len(first.Fields))
	for i, f := range first.Fields {
		if f.Name == "" {
			return nil, fmt.Errorf("%w: fields must be named", ErrInvalidRelation)
		}
		names[i] = f.Name
	}

	empty := &scope{env: env}
	out := &ir.Relation{Rows: make([][]ir.Expr, len(rows))}
	for ri, rowExpr := range rows {
		tup, ok := rowExpr.(*ast.TupleExpr)
		if !ok {
			return nil, fmt.Errorf("%w: rows must be tuples, got %T", ErrInvalidRelation, rowExpr)
		}
		if len(tup.Fields) != len(names) {
			return nil, fmt.Errorf(
				"%w: row %d has %d fields, want %d",
				ErrInvalidRelation,
				ri,
				len(tup.Fields),
				len(names),
			)
		}
		row := make([]ir.Expr, len(names))
		for ci, f := range tup.Fields {
			if f.Name != names[ci] {
				return nil, fmt.Errorf(
					"%w: row %d field %d is %q, want %q",
					ErrInvalidRelation,
					ri,
					ci,
					f.Name,
					names[ci],
				)
			}
			e, err := empty.resolveExpr(f.Value)
			if err != nil {
				return nil, err
			}
			row[ci] = e
		}
		out.Rows[ri] = row
	}

	out.Columns = make([]ir.Column, len(names))
	for i, name := range names {
		out.Columns[i] = columnFor(out.Rows[0][i], name)
	}
	return out, nil
}

// ResolveExpr resolves a standalone expression against a column set. It is used
// for expressions outside a pipeline (e.g. DML assignment values).
func ResolveExpr(e ast.Expr, cols []ir.Column) (ir.Expr, error) {
	s := &scope{columns: cols}
	return s.resolveExpr(e)
}

// scope is the resolution environment: the schema provider plus the columns
// visible at the current point in the pipeline. thisCols/thatCols carry the
// current and other relations for PRQL's `this` / `that` qualifiers, and source
// is the name of the starting relation, so its columns can be referenced
// qualified (`users.id`) as well as bare. sourceCols records which visible
// columns came from the starting relation, so `select !{users.*}` can exclude
// them.
type scope struct {
	provider   SchemaProvider
	env        *Env        // `let` bindings visible at this point
	columns    []ir.Column // visible schema for unqualified references
	source     string      // name of the starting relation, for `users.id`
	sourceCols []ir.Column // columns from the source relation
	thisCols   []ir.Column // columns for `this.`; nil means use columns
	thatCols   []ir.Column // columns for `that.`; nil means `that` is invalid
	thatOffset int         // index offset for `that.` into columns

	// excludedCols, when non-nil, enables the `excluded.<col>` qualifier in an
	// `on conflict … do update` assignment: it names the proposed row's
	// columns, resolved to an ExcludedRef rather than a ColumnRef.
	excludedCols []ir.Column

	// params binds a user-defined function's parameters to their argument
	// expressions while its body is being inlined. A parameter shadows a column
	// and a `let` scalar of the same name.
	params map[string]ir.Expr
	// activeFuncs is the stack of user functions currently being inlined, used
	// to reject recursion.
	activeFuncs []string
}

// resolveCall resolves a transform call against the current scope, returning the
// resolved transform and the scope for the next pipeline step. The switch on the
// canonical stdlib name is the backend gate: its default reports the transform
// unimplemented.
func (s *scope) resolveCall(call *ast.CallExpr) (ir.Transform, *scope, error) {
	fn, ok := lookupFunc(call.Func)
	if !ok {
		return nil, nil, unknownFunc(call.Func)
	}
	if fn.Kind != FuncTransform {
		return nil, nil, fmt.Errorf("%w: %q", ErrNotTransform, call.Func)
	}

	switch fn.Name {
	case "std.filter":
		return s.resolveFilter(call)
	case "std.select":
		return s.resolveSelect(call)
	case "std.derive":
		return s.resolveDerive(call)
	case "std.sort":
		return s.resolveSort(call)
	case "std.take":
		return s.resolveTake(call)
	case "std.join":
		return s.resolveJoin(call)
	case "std.aggregate":
		return s.resolveAggregate(call)
	case "std.group":
		return s.resolveGroup(call)
	case "std.window":
		return s.resolveWindow(call)
	case "std.append":
		return s.resolveAppend(call)
	case "std.remove":
		return s.resolveSetOp(call, "remove")
	case "std.intersect":
		return s.resolveSetOp(call, "intersect")
	default:
		return nil, nil, unimplemented(fn.Name)
	}
}

func (s *scope) resolveFilter(call *ast.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `filter` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	pred, err := s.resolveExpr(call.Args[0].Value)
	if err != nil {
		return nil, nil, err
	}
	return &ir.Filter{Predicate: pred}, s, nil
}

func (s *scope) resolveSelect(call *ast.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `select` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	arg := call.Args[0]

	// Exclusion form: `select !{ … }` is `!` applied to a tuple of column paths.
	if un, ok := arg.Value.(*ast.UnaryExpr); ok && un.Op == token.TokenNot {
		tup, ok := un.Expr.(*ast.TupleExpr)
		if !ok {
			return nil, nil, fmt.Errorf(
				"%w: `select !` requires a tuple of column names",
				ErrInvalidArgument,
			)
		}
		excluded, err := exclusionPaths(tup)
		if err != nil {
			return nil, nil, err
		}
		return s.resolveSelectExclude(excluded)
	}

	assigns, err := assignmentsFromArgs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	fields := make([]ir.Expr, len(assigns))
	names := make([]string, len(assigns))
	cols := make([]ir.Column, len(assigns))
	for i, a := range assigns {
		e, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		name := a.Name
		if name == "" {
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
		}
		fields[i] = e
		names[i] = name
		cols[i] = columnFor(e, name)
	}
	next := &scope{provider: s.provider, env: s.env, columns: cols, source: s.source, sourceCols: cols}
	return &ir.Select{Fields: fields, Names: names}, next, nil
}

func (s *scope) resolveDerive(call *ast.CallExpr) (ir.Transform, *scope, error) {
	assigns, err := assignmentsFromArgs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	// PRQL interprets an aggregate used in `derive` as a window function, not an
	// aggregation. A derive that contains one is lowered to ir.Window.
	for _, a := range assigns {
		if isWindowCall(a.Value) {
			return s.resolveWindowDerive(assigns)
		}
	}
	out := make([]ir.Assignment, len(assigns))
	// The derive is a sequence of let-bindings over the frame: each assignment
	// resolves against the frame as extended by the bindings before it, and
	// re-binding a name replaces the column in place — the frame never holds
	// two same-named columns, and column order only grows at the end. work
	// copies s with its own columns slice so appends never alias s.columns.
	work := *s
	work.columns = append([]ir.Column(nil), s.columns...)
	for i, a := range assigns {
		name := a.Name
		if name == "" {
			// Bare shorthand (`derive { id }`) and unnamed arguments infer
			// their name like select does; a nameless column never reaches
			// the frame.
			name, err = work.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
		}
		e, err := work.resolveExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		out[i] = ir.Assignment{Name: name, Value: e}
		col := columnFor(e, name)
		if idx := indexOfColumnFold(work.columns, name); idx >= 0 {
			work.columns[idx] = col
		} else {
			work.columns = append(work.columns, col)
		}
	}
	next := &scope{provider: s.provider, env: s.env, columns: work.columns, source: s.source, sourceCols: s.sourceCols}
	return &ir.Derive{Assignments: out}, next, nil
}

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

func (s *scope) resolveSort(call *ast.CallExpr) (ir.Transform, *scope, error) {
	exprs, err := fieldExprs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	fields := make([]ir.SortField, len(exprs))
	for i, e := range exprs {
		desc := false
		if un, ok := e.(*ast.UnaryExpr); ok && un.Op == token.TokenMinus {
			desc = true
			e = un.Expr
		}
		r, err := s.resolveExpr(e)
		if err != nil {
			return nil, nil, err
		}
		fields[i] = ir.SortField{Expr: r, Desc: desc}
	}
	return &ir.Sort{Fields: fields}, s, nil
}

func (s *scope) resolveTake(call *ast.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `take` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	if rng, ok := call.Args[0].Value.(*ast.RangeExpr); ok {
		t, err := resolveTakeRange(rng)
		if err != nil {
			return nil, nil, err
		}
		return t, s, nil
	}
	// `take n` selects the first n rows: an open start with n as the end.
	end, err := resolveTakeBound(call.Args[0].Value)
	if err != nil {
		return nil, nil, err
	}
	return &ir.Take{End: end}, s, nil
}

// resolveTakeRange lowers a `take start..end` range into a Take transform. The
// bounds are kept as expressions; the offset/limit arithmetic and the range
// validation happen when the plan is built, so a parameterized bound can be
// checked once it is bound.
func resolveTakeRange(rng *ast.RangeExpr) (*ir.Take, error) {
	if rng.Start == nil && rng.End == nil {
		return nil, fmt.Errorf("%w: take range must have a start or an end", ErrInvalidArgument)
	}
	t := &ir.Take{}
	if rng.Start != nil {
		start, err := resolveTakeBound(rng.Start)
		if err != nil {
			return nil, err
		}
		t.Start = start
	}
	if rng.End != nil {
		end, err := resolveTakeBound(rng.End)
		if err != nil {
			return nil, err
		}
		t.End = end
	}
	return t, nil
}

// resolveTakeBound resolves a `take` bound to an integer expression. A bound is
// an integer literal or a parameter; it may not reference columns, because
// `take` counts rows rather than reading them.
func resolveTakeBound(e ast.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ast.LiteralExpr:
		lit, err := literal(ex)
		if err != nil {
			return nil, err
		}
		if l, ok := lit.(*ir.Literal); !ok || l.Type != ir.TypeInt {
			return nil, fmt.Errorf(
				"%w: take bound must be an integer literal or parameter",
				ErrInvalidLiteral,
			)
		}
		return lit, nil
	case *ast.ParamExpr:
		return &ir.Param{Name: ex.Name, Index: ex.Index}, nil
	default:
		return nil, fmt.Errorf(
			"%w: take bound must be an integer literal or parameter",
			ErrInvalidLiteral,
		)
	}
}

// assignmentsFromArgs extracts the assignments of a `select`/`derive` argument
// list: a single tuple argument expands to its fields; otherwise each positional
// argument is one assignment, named by its alias (empty to infer).
func assignmentsFromArgs(args []ast.CallArg) ([]ast.Assignment, error) {
	if len(args) == 1 {
		if tup, ok := args[0].Value.(*ast.TupleExpr); ok {
			out := make([]ast.Assignment, len(tup.Fields))
			for i, f := range tup.Fields {
				out[i] = ast.Assignment(f)
			}
			return out, nil
		}
	}
	out := make([]ast.Assignment, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, fmt.Errorf("%w: unexpected named argument %q", ErrInvalidArgument, a.Name)
		}
		out[i] = ast.Assignment{Name: a.Alias, Value: a.Value}
	}
	return out, nil
}

// fieldExprs flattens a transform's arguments into a list of field expressions:
// a single tuple argument expands to its fields; otherwise each positional
// argument is one field.
func fieldExprs(args []ast.CallArg) ([]ast.Expr, error) {
	if len(args) == 1 {
		if tup, ok := args[0].Value.(*ast.TupleExpr); ok {
			out := make([]ast.Expr, len(tup.Fields))
			for i, f := range tup.Fields {
				out[i] = f.Value
			}
			return out, nil
		}
	}
	out := make([]ast.Expr, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, fmt.Errorf("%w: unexpected named argument %q", ErrInvalidArgument, a.Name)
		}
		out[i] = a.Value
	}
	return out, nil
}

// exclusionPaths extracts the column paths of a `select !{ … }` tuple.
func exclusionPaths(tup *ast.TupleExpr) ([]string, error) {
	out := make([]string, len(tup.Fields))
	for i, f := range tup.Fields {
		if f.Name != "" {
			return nil, fmt.Errorf("%w: `select !` fields must not be named", ErrInvalidArgument)
		}
		p, err := exprName(f.Value)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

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
			side = id.Name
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

	table, err := exprName(relArg.Value)
	if err != nil {
		return nil, nil, err
	}
	inner, err := s.provider.Schema(table)
	if err != nil {
		return nil, nil, err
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
	on, err := onScope.resolveExpr(condArg.Value)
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
		Table:   table,
		Alias:   relArg.Alias,
		On:      on,
		Side:    side,
		Columns: prefixed,
	}, joined, nil
}

// resolveAggregate lowers `aggregate { … }`: each assignment is an aggregate
// function call over the input relation, and the output is one row per group
// (or a single row when the input is not grouped). Only `count` is implemented
// in this slice; every other aggregate function is gated as unimplemented.
func (s *scope) resolveAggregate(call *ast.CallExpr) (ir.Transform, *scope, error) {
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
	return &ir.Aggregate{Assignments: out}, next, nil
}

// resolveGroup lowers `group {keys} (body)`. The keys partition the input and
// the body is applied to each partition. This slice supports only an
// `aggregate` body; any other body is gated as unimplemented.
func (s *scope) resolveGroup(call *ast.CallExpr) (ir.Transform, *scope, error) {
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
	keys := make([]ir.Assignment, len(keyAssigns))
	keyCols := make([]ir.Column, len(keyAssigns))
	for i, a := range keyAssigns {
		e, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		name := a.Name
		if name == "" {
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
		}
		keys[i] = ir.Assignment{Name: name, Value: e}
		keyCols[i] = columnFor(e, name)
	}

	bodyCall, ok := bodyArg.Value.(*ast.CallExpr)
	if !ok {
		return nil, nil, unimplemented("`group` body")
	}
	fn, ok := lookupFunc(bodyCall.Func)
	if !ok {
		return nil, nil, unimplemented("`group` body")
	}
	switch fn.Name {
	case "std.aggregate":
		body, bodyScope, err := s.resolveCall(bodyCall)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := body.(*ir.Aggregate); !ok {
			return nil, nil, unimplemented("`group` body other than `aggregate`")
		}
		cols := make([]ir.Column, 0, len(keyCols)+len(bodyScope.columns))
		cols = append(cols, keyCols...)
		cols = append(cols, bodyScope.columns...)
		next := &scope{provider: s.provider, env: s.env, columns: cols, sourceCols: cols}
		return &ir.Group{Keys: keys, Body: body}, next, nil

	case "std.take":
		// `group <keys> (take N)` keeps the first N rows of each partition in
		// input order — the PRQL idiom for deduplication (`take 1`) and
		// first-N-per-group. `take` does not project, so the output frame is the
		// input frame unchanged.
		body, _, err := s.resolveTake(bodyCall)
		if err != nil {
			return nil, nil, err
		}
		return &ir.Group{Keys: keys, Body: body}, s, nil

	case "std.derive":
		// `group <keys> (derive { … })` computes a window per partition. The
		// derive must contain a window function; a plain derive is not a
		// partition-scoped operation.
		body, bodyScope, err := s.resolveCall(bodyCall)
		if err != nil {
			return nil, nil, err
		}
		win, ok := body.(*ir.Window)
		if !ok {
			return nil, nil, unimplemented("`group` body other than `aggregate`, `take`, or a window `derive`")
		}
		next := &scope{
			provider:   s.provider,
			env:        s.env,
			columns:    bodyScope.columns,
			source:     s.source,
			sourceCols: s.sourceCols,
		}
		return &ir.Group{Keys: keys, Body: win}, next, nil

	default:
		return nil, nil, unimplemented("`group` body other than `aggregate`, `take`, or a window `derive`")
	}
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

// inlineFunc resolves a call to a user-defined function by substituting its
// arguments for its parameters and resolving the body in the caller's scope.
// The body is resolved in a child scope that keeps the caller's columns (late
// binding) and adds the parameter bindings, so a parameter shadows a column of
// the same name.
func (s *scope) inlineFunc(name string, uf *userFunc, call *ast.CallExpr) (ir.Expr, error) {
	for _, active := range s.activeFuncs {
		if active == name {
			return nil, fmt.Errorf(
				"%w: recursive function %q",
				ErrInvalidArgument, name,
			)
		}
	}
	if len(call.Args) != len(uf.params) {
		return nil, fmt.Errorf(
			"%w: function %q expects %d arguments, got %d",
			ErrInvalidArgument, name, len(uf.params), len(call.Args),
		)
	}
	args := make([]ir.Expr, len(call.Args))
	for i, a := range call.Args {
		if a.Name != "" {
			return nil, unimplemented("named function arguments")
		}
		v, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}

	params := make(map[string]ir.Expr, len(s.params)+len(uf.params))
	for k, v := range s.params {
		params[k] = v
	}
	for i, p := range uf.params {
		params[p] = args[i]
	}

	child := *s
	child.params = params
	child.activeFuncs = append(append([]string(nil), s.activeFuncs...), name)
	return child.resolveExpr(uf.body)
}

func (s *scope) resolveExpr(e ast.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ast.LiteralExpr:
		return literal(ex)

	case *ast.ParamExpr:
		return &ir.Param{Name: ex.Name, Index: ex.Index}, nil

	case *ast.IdentExpr:
		// A function parameter shadows everything else while its body is inlined.
		if v, ok := s.params[ex.Name]; ok {
			return v, nil
		}
		// A visible column shadows a `let` binding of the same name; only when
		// no column matches does a bound scalar substitute.
		if e, err := s.resolveColumn(ex.Name); err == nil {
			return e, nil
		} else if bound, ok := s.env.scalar(ex.Name); ok {
			return bound, nil
		} else {
			return nil, err
		}

	case *ast.FieldAccessExpr:
		if ref, ok, err := s.resolveEnumRef(ex); err != nil {
			return nil, err
		} else if ok {
			return ref, nil
		}
		// A nullary stdlib function is written bare (`date.now`), so the parser
		// yields a field access rather than a call. Resolve it as a call.
		if path := dottedPath(ex); nullaryFuncs[strings.ToLower(path)] {
			return s.resolveExpr(&ast.CallExpr{Func: path, Position: ex.Pos()})
		}
		return s.resolveColumn(dottedPath(ex))

	case *ast.UnaryExpr:
		if ex.Op == token.TokenEq {
			return s.resolveSelfEquality(ex)
		}
		sub, err := s.resolveExpr(ex.Expr)
		if err != nil {
			return nil, err
		}
		return &ir.Unary{Op: ex.Op, Expr: sub, Type: unaryType(ex.Op, sub)}, nil

	case *ast.BinaryExpr:
		return s.resolveBinary(ex)

	case *ast.CallExpr:
		// A user-defined function is inlined at its call site before stdlib
		// resolution, so a user function may shadow a stdlib name.
		if uf, ok := s.env.lookupUserFunc(ex.Func); ok {
			return s.inlineFunc(ex.Func, uf, ex)
		}
		fn, ok := lookupFunc(ex.Func)
		if !ok {
			return nil, unknownFunc(ex.Func)
		}
		if fn.Kind == FuncTransform {
			return nil, fmt.Errorf("%w: %q", ErrTransformAsValue, ex.Func)
		}
		// The switch on the canonical stdlib name is the backend gate for scalar
		// functions: its default reports the function unimplemented.
		switch fn.Name {
		case "std.in":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			return &ir.Call{Func: fn.Name, Args: args}, nil
		case "std.text.lower", "std.text.upper", "std.text.length",
			"std.text.ltrim", "std.text.rtrim", "std.text.trim":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 1 {
				return nil, fmt.Errorf(
					"%w: %s takes one argument, got %d",
					ErrInvalidArgument, fn.Name, len(args),
				)
			}
			typ := ir.TypeText
			if fn.Name == "std.text.length" {
				typ = ir.TypeInt
			}
			return &ir.Call{Func: fn.Name, Args: args, Type: typ}, nil
		case "std.text.contains", "std.text.starts_with", "std.text.ends_with":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 2 {
				return nil, fmt.Errorf(
					"%w: %s takes two arguments, got %d",
					ErrInvalidArgument, fn.Name, len(args),
				)
			}
			return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeBool}, nil
		case "std.text.replace", "std.text.extract":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 3 {
				return nil, fmt.Errorf(
					"%w: %s takes three arguments, got %d",
					ErrInvalidArgument, fn.Name, len(args),
				)
			}
			return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeText}, nil
		case "std.date.now":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 0 {
				return nil, fmt.Errorf(
					"%w: date.now takes no arguments, got %d",
					ErrInvalidArgument,
					len(args),
				)
			}
			return &ir.Call{Func: fn.Name, Type: ir.TypeTimestamp}, nil
		case "std.date.trunc":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 2 {
				return nil, fmt.Errorf(
					"%w: date.trunc takes two arguments, got %d",
					ErrInvalidArgument, len(args),
				)
			}
			// The result keeps the column's temporal type.
			return &ir.Call{Func: fn.Name, Args: args, Type: exprType(args[1].Value)}, nil
		case "std.date.diff":
			args, err := s.resolveDateDiffArgs(ex)
			if err != nil {
				return nil, err
			}
			return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeInt}, nil
		case "std.date.to_text":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 2 {
				return nil, fmt.Errorf(
					"%w: date.to_text takes two arguments, got %d",
					ErrInvalidArgument, len(args),
				)
			}
			return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeText}, nil
		case "std.prql.version":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) != 0 {
				return nil, fmt.Errorf(
					"%w: prql.version takes no arguments, got %d",
					ErrInvalidArgument, len(args),
				)
			}
			return &ir.Call{Func: fn.Name, Type: ir.TypeText}, nil
		case "std.math.abs":
			return s.resolveMathCall(ex, fn.Name, 1, ir.TypeUnknown)
		case "std.math.floor", "std.math.ceil":
			return s.resolveMathCall(ex, fn.Name, 1, ir.TypeInt)
		case "std.math.pi":
			return s.resolveMathCall(ex, fn.Name, 0, ir.TypeFloat)
		case "std.math.round", "std.math.pow", "std.math.log":
			return s.resolveMathCall(ex, fn.Name, 2, ir.TypeFloat)
		case "std.math.exp", "std.math.ln", "std.math.log10", "std.math.sqrt",
			"std.math.degrees", "std.math.radians", "std.math.cos", "std.math.acos",
			"std.math.sin", "std.math.asin", "std.math.tan", "std.math.atan":
			return s.resolveMathCall(ex, fn.Name, 1, ir.TypeFloat)
		case "std.coalesce":
			args, err := s.resolveCallArgs(ex)
			if err != nil {
				return nil, err
			}
			if len(args) < 2 {
				return nil, fmt.Errorf(
					"%w: coalesce takes at least two arguments, got %d",
					ErrInvalidArgument, len(args),
				)
			}
			// Fold left-associatively onto the `??` operator, which already
			// short-circuits on null.
			out := args[0].Value
			for _, a := range args[1:] {
				out = &ir.Binary{
					Op:    token.TokenCoalesce,
					Left:  out,
					Right: a.Value,
					Type:  binaryType(token.TokenCoalesce, out, a.Value),
				}
			}
			return out, nil
		default:
			return nil, unimplemented(fn.Name)
		}

	case *ast.FStringExpr:
		return s.resolveInterpolatedString(ex.Parts)

	case *ast.SStringExpr:
		// ZenithDB has no SQL surface, so an s-string cannot carry raw SQL the
		// way PRQL's does. It lowers to the same interpolated-text value as an
		// f-string, so `s"{name} is {id}"` still builds a string.
		return s.resolveInterpolatedString(ex.Parts)

	case *ast.ArrayExpr:
		items := make([]ir.Expr, len(ex.Items))
		for i, it := range ex.Items {
			r, err := s.resolveExpr(it)
			if err != nil {
				return nil, err
			}
			items[i] = r
		}
		return &ir.Array{Items: items, Type: ir.TypeArray}, nil

	case *ast.TupleExpr:
		fields := make([]ir.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			r, err := s.resolveExpr(f.Value)
			if err != nil {
				return nil, err
			}
			fields[i] = ir.TupleField{Name: f.Name, Value: r}
		}
		return &ir.Tuple{Fields: fields, Type: ir.TypeTuple}, nil

	case *ast.RangeExpr:
		return s.resolveRange(ex)

	case *ast.CaseExpr:
		return s.resolveCase(ex)

	default:
		return nil, unimplemented(describeExprNode(e))
	}
}

// resolveInterpolatedString resolves the shared part model of f-strings and
// s-strings into an ir.FString: literal text or an interpolated identifier
// resolved against the current scope.
func (s *scope) resolveInterpolatedString(raw []ast.FStringPart) (ir.Expr, error) {
	parts := make([]ir.FStringPart, len(raw))
	for i, p := range raw {
		if p.Expr == nil {
			parts[i] = ir.FStringPart{Text: p.Text}
			continue
		}
		r, err := s.resolveExpr(p.Expr)
		if err != nil {
			return nil, err
		}
		parts[i] = ir.FStringPart{Expr: r}
	}
	return &ir.FString{Parts: parts, Type: ir.TypeText}, nil
}

// resolveDateDiffArgs resolves `date.diff unit start end`. PRQL writes the unit
// as a bare keyword (`date.diff day start end`), so it is lowered to a text
// literal rather than resolved as a column; a string literal is also accepted.
func (s *scope) resolveDateDiffArgs(ex *ast.CallExpr) ([]ir.CallArg, error) {
	if len(ex.Args) != 3 {
		return nil, fmt.Errorf(
			"%w: date.diff takes three arguments, got %d",
			ErrInvalidArgument, len(ex.Args),
		)
	}
	unit, err := dateDiffUnit(ex.Args[0].Value)
	if err != nil {
		return nil, err
	}
	start, err := s.resolveExpr(ex.Args[1].Value)
	if err != nil {
		return nil, err
	}
	end, err := s.resolveExpr(ex.Args[2].Value)
	if err != nil {
		return nil, err
	}
	return []ir.CallArg{{Value: unit}, {Value: start}, {Value: end}}, nil
}

// dateDiffUnit lowers the unit argument of `date.diff` to a text literal.
func dateDiffUnit(e ast.Expr) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return &ir.Literal{Value: ex.Name, Type: ir.TypeText}, nil
	case *ast.LiteralExpr:
		if ex.Type == token.TokenString {
			return &ir.Literal{Value: ex.Value, Type: ir.TypeText}, nil
		}
	}
	return nil, fmt.Errorf(
		"%w: date.diff unit must be a bare keyword (e.g. `date.diff day start end`)",
		ErrInvalidArgument,
	)
}

// resolveMathCall resolves a math function call, checking arity and assigning
// the result type. A typ of TypeUnknown means "the argument's type", used by
// `abs`, which preserves the argument's integer or float kind.
func (s *scope) resolveMathCall(ex *ast.CallExpr, name string, arity int, typ ir.Type) (ir.Expr, error) {
	args, err := s.resolveCallArgs(ex)
	if err != nil {
		return nil, err
	}
	if len(args) != arity {
		return nil, fmt.Errorf(
			"%w: %s takes %d argument(s), got %d",
			ErrInvalidArgument, strings.TrimPrefix(name, "std."), arity, len(args),
		)
	}
	if typ == ir.TypeUnknown && arity == 1 {
		typ = exprType(args[0].Value)
	}
	return &ir.Call{Func: name, Args: args, Type: typ}, nil
}

// resolveCallArgs resolves a call's arguments in order, preserving named
// arguments.
func (s *scope) resolveCallArgs(ex *ast.CallExpr) ([]ir.CallArg, error) {
	args := make([]ir.CallArg, len(ex.Args))
	for i, a := range ex.Args {
		r, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		args[i] = ir.CallArg{Name: a.Name, Value: r}
	}
	return args, nil
}

// describeExprNode names an expression node for an unimplemented error.
func describeExprNode(e ast.Expr) string {
	switch e.(type) {
	case *ast.CaseExpr:
		return "case expressions"
	case *ast.FuncExpr:
		return "function definitions"
	case *ast.IntoExpr:
		return "into bindings"
	default:
		return fmt.Sprintf("expression %T", e)
	}
}

// resolveSelfEquality lowers PRQL's self-equality operator `==col` (used in join
// conditions) into `this.col == that.col`.
func (s *scope) resolveSelfEquality(ex *ast.UnaryExpr) (ir.Expr, error) {
	path, err := exprName(ex.Expr)
	if err != nil {
		return nil, fmt.Errorf("%w: `==` expects a column name: %w", ErrInvalidArgument, err)
	}
	left, err := s.resolveColumn("this." + path)
	if err != nil {
		return nil, err
	}
	right, err := s.resolveColumn("that." + path)
	if err != nil {
		return nil, err
	}
	return &ir.Binary{Op: token.TokenEq, Left: left, Right: right, Type: ir.TypeBool}, nil
}

// resolveCase lowers a `case [ cond => value, ... ]` expression. The first
// branch whose condition is true wins; with no match the result is null.
func (s *scope) resolveCase(ex *ast.CaseExpr) (ir.Expr, error) {
	if len(ex.Branches) == 0 {
		return nil, fmt.Errorf("%w: case requires at least one branch", ErrInvalidArgument)
	}
	branches := make([]ir.CaseBranch, len(ex.Branches))
	var typ ir.Type
	for i, b := range ex.Branches {
		cond, err := s.resolveExpr(b.Condition)
		if err != nil {
			return nil, err
		}
		val, err := s.resolveExpr(b.Value)
		if err != nil {
			return nil, err
		}
		branches[i] = ir.CaseBranch{Condition: cond, Value: val}
		if i == 0 {
			typ = exprType(val)
		}
	}
	return &ir.Case{Branches: branches, Type: typ}, nil
}

// resolveRange lowers a range literal `start..end`, resolving whichever bounds
// are present. An absent bound stays nil (an open range).
func (s *scope) resolveRange(ex *ast.RangeExpr) (ir.Expr, error) {
	r := &ir.Range{Type: ir.TypeRange}
	if ex.Start != nil {
		start, err := s.resolveExpr(ex.Start)
		if err != nil {
			return nil, err
		}
		r.Start = start
	}
	if ex.End != nil {
		end, err := s.resolveExpr(ex.End)
		if err != nil {
			return nil, err
		}
		r.End = end
	}
	return r, nil
}

// resolveBinary resolves a binary expression, applying PRQL's null-as-value
// normalization: `x == null` / `x != null` become nullness tests, and
// `null == null` / `null != null` fold to constants. Column-to-column
// comparisons keep SQL semantics.
func (s *scope) resolveBinary(ex *ast.BinaryExpr) (ir.Expr, error) {
	if ex.Op == token.TokenEq || ex.Op == token.TokenNeq {
		lNull := isNullLiteral(ex.Left)
		rNull := isNullLiteral(ex.Right)
		if lNull && rNull {
			return &ir.Literal{Value: ex.Op == token.TokenEq, Type: ir.TypeBool}, nil
		}
		if lNull || rNull {
			operand := ex.Left
			if lNull {
				operand = ex.Right
			}
			sub, err := s.resolveExpr(operand)
			if err != nil {
				return nil, err
			}
			return &ir.IsNull{Expr: sub, Not: ex.Op == token.TokenNeq}, nil
		}
	}

	left, err := s.resolveExpr(ex.Left)
	if err != nil {
		return nil, err
	}
	right, err := s.resolveExpr(ex.Right)
	if err != nil {
		return nil, err
	}
	return &ir.Binary{
		Op:    ex.Op,
		Left:  left,
		Right: right,
		Type:  binaryType(ex.Op, left, right),
	}, nil
}

// resolveColumn resolves a (possibly dotted) column path against the scope.
// It honors PRQL's `this` / `that` qualifiers: `this.X` resolves against the
// current relation and `that.X` against the other relation of a join. A path
// qualified with the starting relation's name (`users.id`) resolves against the
// visible columns with the qualifier stripped.
func (s *scope) resolveColumn(path string) (ir.Expr, error) {
	if path == "this" {
		cols := s.thisCols
		if cols == nil {
			cols = s.columns
		}
		return rowRef("this", cols, 0), nil
	}
	if path == "that" {
		if s.thatCols == nil {
			return nil, fmt.Errorf(
				"%w: 'that' is only valid inside a join condition",
				ErrInvalidQualifier,
			)
		}
		return rowRef("that", s.thatCols, s.thatOffset), nil
	}
	if rest, ok := strings.CutPrefix(path, "this."); ok {
		cols := s.thisCols
		if cols == nil {
			cols = s.columns
		}
		return resolveInColumns(cols, rest, path, 0)
	}
	if rest, ok := strings.CutPrefix(path, "that."); ok {
		if s.thatCols == nil {
			return nil, fmt.Errorf(
				"%w: 'that' is only valid inside a join condition",
				ErrInvalidQualifier,
			)
		}
		return resolveInColumns(s.thatCols, rest, path, s.thatOffset)
	}
	if rest, ok := strings.CutPrefix(path, "excluded."); ok {
		if s.excludedCols == nil {
			return nil, fmt.Errorf(
				"%w: 'excluded' is only valid in an `on conflict … do update` assignment",
				ErrInvalidQualifier,
			)
		}
		ref, err := resolveInColumns(s.excludedCols, rest, path, 0)
		if err != nil {
			return nil, err
		}
		cr, ok := ref.(*ir.ColumnRef)
		if !ok {
			return nil, fmt.Errorf("%w: %q is not a column", ErrColumnNotFound, path)
		}
		return &ir.ExcludedRef{Index: cr.Index, Path: cr.Path, Name: cr.Name, Type: cr.Type}, nil
	}
	if s.source != "" {
		if rest, ok := strings.CutPrefix(path, s.source+"."); ok {
			return resolveInColumns(s.columns, rest, path, 0)
		}
	}
	return resolveInColumns(s.columns, path, path, 0)
}

// resolveEnumRef resolves a dotted reference of the form `EnumType.member` to
// an enum member value. It reports ok=false when the parent is not a declared
// enum type, so the caller falls through to ordinary column resolution. A
// declared enum whose member is unknown is a hard error.
func (s *scope) resolveEnumRef(ex *ast.FieldAccessExpr) (ir.Expr, bool, error) {
	parent, ok := ex.Parent.(*ast.IdentExpr)
	if !ok || s.provider == nil {
		return nil, false, nil
	}
	et, ok := s.provider.Enum(parent.Name)
	if !ok {
		return nil, false, nil
	}
	for i, m := range et.Members {
		if strings.EqualFold(m.Name, ex.Field) {
			if m.Value < int64(math.MinInt16) || m.Value > int64(math.MaxInt16) {
				// Defensive: sema's enum range gate rejects this at declaration
				// time. Refuse rather than truncate a stale catalog entry.
				return nil, false, fmt.Errorf(
					"%w: member %q of enum %q has value %d outside the 16-bit range",
					ErrInvalidLiteral, m.Name, parent.Name, m.Value,
				)
			}
			return &ir.EnumRef{
				EnumID: et.ID,
				Member: m.Name,
				Index:  i,
				Value:  int16(m.Value),
				Type:   ir.TypeEnum,
			}, true, nil
		}
	}
	return nil, false, fmt.Errorf(
		"%w: %q is not a member of enum %q",
		ErrFieldNotFound,
		ex.Field,
		parent.Name,
	)
}

// rowRef builds a whole-row reference to cols, which begin at offset in the
// active tuple.
func rowRef(which string, cols []ir.Column, offset int) ir.Expr {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	return &ir.RowRef{Which: which, Offset: offset, Names: names, Type: ir.TypeTuple}
}

// resolveInColumns resolves a dotted path against cols, returning a ColumnRef
// whose Index is offset by base (so `that.` references land in the combined
// join schema). It tries the longest matching column-name prefix first, then
// walks the remainder as composite fields — so both join-prefixed names
// ("profiles.bio") and composite paths ("location.zip") resolve.
func resolveInColumns(cols []ir.Column, path, display string, base int) (ir.Expr, error) {
	// Fast path: a bare column name (no dots) is the common case and needs no
	// splitting or joining.
	if !strings.Contains(path, ".") {
		idx, col, err := lookupColumn(cols, path)
		if err != nil {
			return nil, err
		}
		if idx < 0 {
			return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, display)
		}
		return &ir.ColumnRef{Index: base + idx, Name: display, Type: col.Type}, nil
	}

	// Dotted path: try the longest prefix that names a column, then walk the
	// remaining segments as composite fields. Prefixes are substrings of path,
	// so no splitting or joining is needed.
	for end := len(path); end > 0; {
		idx, col, err := lookupColumn(cols, path[:end])
		if err != nil {
			return nil, err
		}
		if idx >= 0 {
			fieldPath, leaf, err := walkFieldPath(col, path[end:])
			if err != nil {
				return nil, err
			}
			return &ir.ColumnRef{
				Index: base + idx,
				Path:  fieldPath,
				Name:  display,
				Type:  leaf.Type,
			}, nil
		}
		dot := strings.LastIndexByte(path[:end], '.')
		if dot < 0 {
			break
		}
		end = dot
	}
	return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, display)
}

// walkFieldPath resolves the dotted segments in rest (either empty or a
// ".seg.seg" suffix) against col's composite fields, returning their field IDs
// and the leaf column reached.
func walkFieldPath(col ir.Column, rest string) ([]int, ir.Column, error) {
	if rest == "" {
		return nil, col, nil
	}
	fieldPath := make([]int, 0, strings.Count(rest, "."))
	for rest != "" {
		rest = rest[1:] // skip the leading '.'
		seg := rest
		if d := strings.IndexByte(rest, '.'); d >= 0 {
			seg, rest = rest[:d], rest[d:]
		} else {
			rest = ""
		}
		fi := -1
		for i, f := range col.Fields {
			if strings.EqualFold(f.Name, seg) {
				fi = i
				break
			}
		}
		if fi == -1 {
			return nil, ir.Column{}, fmt.Errorf(
				"%w: %q in column %q",
				ErrFieldNotFound,
				seg,
				col.Name,
			)
		}
		fieldPath = append(fieldPath, col.Fields[fi].FieldID)
		col = col.Fields[fi]
	}
	return fieldPath, col, nil
}

// lookupColumn finds the column whose name matches (case-insensitively). It
// returns idx < 0 when no column matches, and an error when the name is
// ambiguous.
func lookupColumn(cols []ir.Column, name string) (int, ir.Column, error) {
	idx := -1
	var col ir.Column
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			if idx != -1 {
				return -1, ir.Column{}, fmt.Errorf("%w: %q", ErrAmbiguousColumn, name)
			}
			idx = i
			col = c
		}
	}
	return idx, col, nil
}

func isNullLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.LiteralExpr)
	return ok && lit.Type == token.TokenKeyword && lit.Value == "null"
}

func dottedPath(fa *ast.FieldAccessExpr) string {
	// Dotted paths are shallow, so collect the segments into a stack buffer and
	// join them root-to-leaf. Only the result string is heap-allocated; a
	// pathologically deep path falls back to a growing slice.
	var buf [8]string
	n := 0
	var cur ast.Expr = fa
	for cur != nil {
		if n == len(buf) {
			return dottedPathDeep(fa)
		}
		switch e := cur.(type) {
		case *ast.FieldAccessExpr:
			buf[n] = e.Field
			n++
			cur = e.Parent
		case *ast.IdentExpr:
			buf[n] = e.Name
			n++
			cur = nil
		default:
			cur = nil
		}
	}
	if n == 1 {
		return buf[0]
	}
	var b strings.Builder
	for i := n - 1; i >= 0; i-- {
		if i != n-1 {
			b.WriteByte('.')
		}
		b.WriteString(buf[i])
	}
	return b.String()
}

// dottedPathDeep handles paths deeper than dottedPath's stack buffer.
func dottedPathDeep(fa *ast.FieldAccessExpr) string {
	var parts []string
	var cur ast.Expr = fa
	for cur != nil {
		switch e := cur.(type) {
		case *ast.FieldAccessExpr:
			parts = append(parts, e.Field)
			cur = e.Parent
		case *ast.IdentExpr:
			parts = append(parts, e.Name)
			cur = nil
		default:
			cur = nil
		}
	}
	var b strings.Builder
	for i := len(parts) - 1; i >= 0; i-- {
		if i != len(parts)-1 {
			b.WriteByte('.')
		}
		b.WriteString(parts[i])
	}
	return b.String()
}

func exprName(e ast.Expr) (string, error) {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return ex.Name, nil
	case *ast.FieldAccessExpr:
		return dottedPath(ex), nil
	default:
		return "", fmt.Errorf("%w: cannot determine a name for %T", ErrInvalidArgument, e)
	}
}

// inferName derives an output column name for a select field, stripping a
// leading source qualifier so `e.first_name` names the column `first_name`.
func (s *scope) inferName(e ast.Expr) (string, error) {
	name, err := exprName(e)
	if err != nil {
		return "", err
	}
	if s.source != "" {
		if rest, ok := strings.CutPrefix(name, s.source+"."); ok {
			return rest, nil
		}
	}
	return name, nil
}

func literal(lit *ast.LiteralExpr) (ir.Expr, error) {
	switch lit.Type {
	case token.TokenNumber:
		return numberLiteral(lit.Value)
	case token.TokenString:
		return &ir.Literal{Value: lit.Value, Type: ir.TypeText}, nil
	case token.TokenDate:
		typ, err := classifyDateLiteral(lit.Value)
		if err != nil {
			return nil, err
		}
		return &ir.Literal{Value: lit.Value, Type: typ}, nil
	case token.TokenKeyword:
		switch lit.Value {
		case "true":
			return &ir.Literal{Value: true, Type: ir.TypeBool}, nil
		case "false":
			return &ir.Literal{Value: false, Type: ir.TypeBool}, nil
		case "null":
			return &ir.Literal{Value: nil, Type: ir.TypeNull}, nil
		}
	}
	return &ir.Literal{Value: lit.Value, Type: ir.TypeUnknown}, nil
}

// numberLiteral parses a numeric literal token into a typed IR literal. It
// honors PRQL's `_` separators, `e` scientific notation, and `0x`/`0o`/`0b`
// radix prefixes.
func numberLiteral(s string) (ir.Expr, error) {
	// Fast path: most literals have no digit separators, so skip the scan that
	// strings.ReplaceAll would perform.
	clean := s
	if strings.IndexByte(s, '_') >= 0 {
		clean = strings.ReplaceAll(s, "_", "")
	}
	if len(clean) > 1 && clean[0] == '0' {
		switch clean[1] {
		case 'x', 'X':
			return parseIntLiteral(clean[2:], 16, s)
		case 'o', 'O':
			return parseIntLiteral(clean[2:], 8, s)
		case 'b', 'B':
			return parseIntLiteral(clean[2:], 2, s)
		}
	}
	if strings.ContainsAny(clean, ".eE") {
		f, err := strconv.ParseFloat(clean, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid number %q: %w", ErrInvalidLiteral, s, err)
		}
		return &ir.Literal{Value: f, Type: ir.TypeFloat}, nil
	}
	i, err := strconv.ParseInt(clean, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid integer %q: %w", ErrInvalidLiteral, s, err)
	}
	return &ir.Literal{Value: i, Type: ir.TypeInt}, nil
}

func parseIntLiteral(digits string, base int, orig string) (ir.Expr, error) {
	i, err := strconv.ParseInt(digits, base, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid integer %q: %w", ErrInvalidLiteral, orig, err)
	}
	return &ir.Literal{Value: i, Type: ir.TypeInt}, nil
}

func exprType(e ir.Expr) ir.Type {
	switch ex := e.(type) {
	case *ir.ColumnRef:
		return ex.Type
	case *ir.Literal:
		return ex.Type
	case *ir.Param:
		return ex.Type
	case *ir.Unary:
		return ex.Type
	case *ir.Binary:
		return ex.Type
	case *ir.IsNull:
		return ir.TypeBool
	case *ir.Call:
		return ex.Type
	case *ir.Range:
		return ir.TypeRange
	case *ir.RowRef:
		return ir.TypeTuple
	default:
		return ir.TypeUnknown
	}
}

func unaryType(op token.Type, operand ir.Expr) ir.Type {
	switch op {
	case token.TokenNot:
		return ir.TypeBool
	case token.TokenMinus:
		return exprType(operand)
	default:
		return ir.TypeUnknown
	}
}

func binaryType(op token.Type, left, right ir.Expr) ir.Type {
	switch op {
	case token.TokenEq,
		token.TokenNeq,
		token.TokenLt,
		token.TokenLte,
		token.TokenGt,
		token.TokenGte,
		token.TokenAnd,
		token.TokenOr,
		token.TokenRegex,
		token.TokenTilde:
		return ir.TypeBool
	case token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash, token.TokenPercent,
		token.TokenIntDiv, token.TokenPow, token.TokenCoalesce:
		lt, rt := exprType(left), exprType(right)
		if lt == rt {
			return lt
		}
		return ir.TypeUnknown
	default:
		return ir.TypeUnknown
	}
}

func columnFor(e ir.Expr, name string) ir.Column {
	return ir.Column{Name: name, Type: exprType(e)}
}
