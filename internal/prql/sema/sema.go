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
	p.Analyze = stmt.Analyze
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
	// inlineCount bounds total function inlining expansions across a resolution
	// to prevent exponential AST blowup.
	inlineCount *int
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
		Table:   table,
		Alias:   relArg.Alias,
		On:      on,
		Side:    side,
		Columns: prefixed,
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
