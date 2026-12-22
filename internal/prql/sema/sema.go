// Package sema performs semantic analysis on the PRQL AST: it resolves names
// against a schema and lowers the syntax tree into the resolved, typed IR.
//
// It handles semantic analysis: name resolution, scoping,
// null normalization, stdlib resolution, and type checking. It depends only on
// the front-end packages (ir, syntax, token) and never on storage.
package sema

import (
	"fmt"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

// SchemaProvider supplies the resolved schema of a named relation and the
// declared enum/composite types and unique constraints. The engine adapts its
// catalog to this interface; the front-end never imports the catalog.
type SchemaProvider interface {
	// Schema returns the columns of the named relation, or an error if the
	// relation is unknown.
	Schema(name string) ([]ir.Column, error)

	// UniqueConstraints returns the primary-key and single/multi-column unique
	// key column sets for the named table, for `on conflict` validation.
	UniqueConstraints(table string) ([][]string, bool)

	// Enum returns a declared enum type by name. ok is false if the name is not
	// a declared enum.
	Enum(name string) (ir.EnumType, bool)

	// Composite returns the declared fields of a composite type by name. ok is
	// false if the name is not a declared composite type.
	Composite(name string) ([]ir.Column, bool)
}

// UniqueConstraintSegmentsProvider is an optional extension of SchemaProvider
// that returns unique constraint keys as discrete identifier segment paths so
// backtick-quoted names containing dots (e.g., `a.b`) never collide with
// composite paths (e.g., a.b).
type UniqueConstraintSegmentsProvider interface {
	UniqueConstraintSegments(table string) ([][][]string, bool)
}

// Resolve lowers a parsed pipeline into a resolved IR pipeline.
func Resolve(stmt *syntax.PipelineStmt, provider SchemaProvider) (*ir.Pipeline, error) {
	return resolvePipeline(stmt, provider, NewEnv())
}

// resolvePipeline lowers a pipeline against env, so `let` bindings resolve in
// its expressions and its source.
func resolvePipeline(
	stmt *syntax.PipelineStmt,
	provider SchemaProvider,
	env *Env,
) (*ir.Pipeline, error) {
	return resolvePipelineWithCount(stmt, provider, env, new(int), nil)
}

func resolvePipelineWithCount(
	stmt *syntax.PipelineStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (*ir.Pipeline, error) {
	if stmt == nil {
		return nil, fmt.Errorf("%w: nil pipeline", ErrInvalidPipeline)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: no schema provider", ErrInvalidPipeline)
	}
	if inlineCount == nil {
		inlineCount = new(int)
	}
	if scalarBudget == nil {
		b := MaxExpandedASTNodes
		scalarBudget = &b
	}
	p, err := resolvePipelineCallsWithCount(stmt.Calls, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}
	p.Explain = stmt.Explain
	p.Analyze = stmt.Analyze
	return p, nil
}

func resolvePipelineCallsWithCount(
	calls []syntax.Expr,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (*ir.Pipeline, error) {
	if provider == nil {
		return nil, fmt.Errorf("%w: no schema provider", ErrInvalidPipeline)
	}
	if len(calls) == 0 {
		return nil, fmt.Errorf("%w: empty pipeline", ErrInvalidPipeline)
	}
	if inlineCount == nil {
		inlineCount = new(int)
	}
	if scalarBudget == nil {
		b := MaxExpandedASTNodes
		scalarBudget = &b
	}

	head, ok := calls[0].(*syntax.CallExpr)
	if !ok || !isFromCall(head) {
		if ok && strings.EqualFold(head.Func, "select") {
			return nil, fmt.Errorf(
				"%w, got %s (start pipelines with 'from <table> | select { ... }')",
				ErrPipelineSource,
				describeExpr(calls[0]),
			)
		}
		return nil, fmt.Errorf("%w, got %s", ErrPipelineSource, describeExpr(calls[0]))
	}
	p, scope, err := resolveFromWithCount(head, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}

	for _, c := range calls[1:] {
		call, ok := c.(*syntax.CallExpr)
		if !ok {
			return nil, fmt.Errorf(
				"%w: expected a transform call, got %s",
				ErrInvalidPipeline,
				describeExpr(c),
			)
		}
		rts, next, err := scope.resolveCallMulti(call)
		if err != nil {
			return nil, err
		}
		for _, rt := range rts {
			p.Transforms = append(p.Transforms, rt)
			if err := attachWindowOrder(p.Transforms); err != nil {
				return nil, err
			}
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

func resolveFromWithCount(
	call *syntax.CallExpr,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (*ir.Pipeline, *scope, error) {
	if len(call.Args) != 1 {
		hint := ""
		if len(call.Args) > 1 {
			if id, ok := call.Args[1].Value.(*syntax.IdentExpr); ok && !id.Quoted {
				switch strings.ToLower(id.Name) {
				case "where":
					hint = " (use '| filter ...')"
				case "order":
					hint = " (use '| sort { ... }')"
				case "limit":
					hint = " (use '| take <n>')"
				}
			}
		}
		return nil, nil, fmt.Errorf(
			"%w: `from` takes one argument, got %d%s",
			ErrInvalidArgument,
			len(call.Args),
			hint,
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
	if inlineCount == nil {
		inlineCount = new(int)
	}
	if scalarBudget == nil {
		b := MaxExpandedASTNodes
		scalarBudget = &b
	}

	p := &ir.Pipeline{}
	var cols []ir.Column
	sourceName := ""

	val := arg.Value
	if callVal, ok := val.(*syntax.CallExpr); ok && env != nil {
		if _, isUF := env.lookupUserFunc(callVal.Func); isUF {
			helper := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
			expanded, err := helper.expandUserFuncsAST(callVal)
			if err != nil {
				return nil, nil, err
			}
			val = expanded
		}
	} else if idVal, ok := val.(*syntax.IdentExpr); ok && !idVal.Quoted && env != nil {
		if _, isRel := env.relation(idVal.Name); !isRel {
			if uf, isUF := env.lookupUserFunc(idVal.Name); isUF && len(uf.params) == 0 {
				helper := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
				expanded, err := helper.expandUserFuncsAST(idVal)
				if err != nil {
					return nil, nil, err
				}
				val = expanded
			}
		}
	}

	switch v := val.(type) {
	case *syntax.ArrayExpr:
		rel, err := resolveRelationWithCount(v.Items, env, inlineCount, scalarBudget)
		if err != nil {
			return nil, nil, err
		}
		p.Relation = rel
		cols = rel.Columns

	case *syntax.CallExpr:
		inner, err := flattenPipelineExprWithScope(v, &scope{
			provider:     provider,
			env:          env,
			inlineCount:  inlineCount,
			scalarBudget: scalarBudget,
		})
		if err != nil {
			return nil, nil, err
		}
		sub, err := resolvePipelineCallsWithCount(inner, provider, env, inlineCount, scalarBudget)
		if err != nil {
			return nil, nil, err
		}
		p.Subquery = sub
		cols = sub.Columns

	case *syntax.IdentExpr:
		// A `let`-bound relation shadows a table of the same name when unquoted:
		// the local binding is inlined as a subquery.
		if !v.Quoted {
			if rel, ok := env.relation(v.Name); ok {
				helper := &scope{inlineCount: inlineCount, scalarBudget: scalarBudget}
				if err := helper.bumpInlineCount(); err != nil {
					return nil, nil, err
				}
				p.Subquery = rel
				p.SourceAlias = v.Name
				cols = rel.Columns
				sourceName = v.Name
				break
			}
		}
		p.Source = v.Name
		p.SourceSegments = []string{v.Name}
		sourceName = v.Name

	case *syntax.FieldAccessExpr:
		idents, ok := fieldAccessIdents(v)
		if !ok {
			return nil, nil, fmt.Errorf("%w: invalid relation path %s", ErrPipelineSource, describeExpr(v))
		}
		p.SourceSegments = identsToStrings(idents)
		p.Source = joinStrings(p.SourceSegments)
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
		cols = enrichColumns(c, provider)
	}
	// An alias (`from e = employees`) replaces the source name for qualified
	// references; the planner still reads the real relation.
	if arg.Alias != "" && sourceName != "" {
		sourceName = arg.Alias
		p.SourceAlias = arg.Alias
	} else if arg.Alias != "" {
		sourceName = arg.Alias
		p.SourceAlias = arg.Alias
	}

	return p, &scope{
		provider:     provider,
		columns:      cols,
		source:       sourceName,
		sourceCols:   cols,
		env:          env,
		inlineCount:  inlineCount,
		scalarBudget: scalarBudget,
	}, nil
}

func enrichColumns(cols []ir.Column, provider SchemaProvider) []ir.Column {
	if len(cols) == 0 {
		return cols
	}
	out := make([]ir.Column, len(cols))
	for i, c := range cols {
		out[i] = c
		if len(out[i].Segments) == 0 && out[i].Name != "" {
			out[i].Segments = []string{out[i].Name}
		}
		if provider != nil {
			if out[i].Type == ir.TypeEnum && out[i].EnumID == 0 && out[i].TypeName != "" {
				if et, ok := provider.Enum(out[i].TypeName); ok {
					out[i].EnumID = et.ID
				}
			}
			if out[i].Type == ir.TypeComposite && len(out[i].Fields) == 0 && out[i].TypeName != "" {
				if fields, ok := provider.Composite(out[i].TypeName); ok {
					out[i].Fields = fields
				}
			}
		}
	}
	return out
}

// flattenPipelineExprWithScope lowers a nested call chain (the result of
// parsing a parenthesized pipeline such as `from (from x | take 1)` or
// `from (user_fn 5 | filter id > 0)`) into a flat list of pipeline calls.
func flattenPipelineExprWithScope(e syntax.Expr, s *scope) ([]syntax.Expr, error) {
	if id, ok := e.(*syntax.IdentExpr); ok && !id.Quoted && s != nil && s.env != nil {
		if uf, isUF := s.env.lookupUserFunc(id.Name); isUF && len(uf.params) == 0 {
			expanded, err := s.expandUserFuncsAST(id)
			if err != nil {
				return nil, err
			}
			return flattenPipelineExprWithScope(expanded, s)
		}
	}
	call, ok := e.(*syntax.CallExpr)
	if !ok {
		return nil, fmt.Errorf(
			"%w: expected a pipeline, got %s",
			ErrInvalidPipeline,
			describeExpr(e),
		)
	}
	if isFromCall(call) {
		return []syntax.Expr{call}, nil
	}
	if s != nil && s.env != nil {
		if _, isUF := s.env.lookupUserFunc(call.Func); isUF {
			expanded, err := s.expandUserFuncsAST(call)
			if err != nil {
				return nil, err
			}
			return flattenPipelineExprWithScope(expanded, s)
		}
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
	inner, err := flattenPipelineExprWithScope(last.Value, s)
	if err != nil {
		return nil, err
	}
	trimmed := *call
	trimmed.Args = call.Args[:len(call.Args)-1]
	return append(inner, &trimmed), nil
}

// isFromCall reports whether call is the `from` transform.
func isFromCall(call *syntax.CallExpr) bool {
	fn, ok := lookupFunc(call.Func)
	return ok && fn.Name == "std.from"
}

// describeExpr returns a short human-readable description of an expression for
// error messages.
func describeExpr(e syntax.Expr) string {
	switch ex := e.(type) {
	case *syntax.IdentExpr:
		return fmt.Sprintf("%q", ex.Name)
	case *syntax.CallExpr:
		return fmt.Sprintf("call to %q", ex.Func)
	default:
		return fmt.Sprintf("%T", e)
	}
}

// resolveRelationWithCount lowers an inline relation literal (`from [{a=1}, {a=2}]`) into
// an ir.Relation. Rows must be tuples with the same named fields in the same
// order; field values are resolved against an empty scope, so they may be
// literals or parameters but not column references.
func resolveRelationWithCount(rows []syntax.Expr, env *Env, inlineCount, scalarBudget *int) (*ir.Relation, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: must have at least one row", ErrInvalidRelation)
	}
	first, ok := rows[0].(*syntax.TupleExpr)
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

	empty := &scope{env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
	out := &ir.Relation{Rows: make([][]ir.Expr, len(rows))}
	for ri, rowExpr := range rows {
		tup, ok := rowExpr.(*syntax.TupleExpr)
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
func ResolveExpr(e syntax.Expr, cols []ir.Column) (ir.Expr, error) {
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
	// shadowedFuncs tracks inner lambda parameter names that shadow outer
	// `let` functions during AST expansion.
	shadowedFuncs map[string]bool
	// scalarBudget bounds total expanded IR nodes when resolving `let` scalars.
	scalarBudget *int
	// paramUsed tracks which parameters of the current inlineFunc call have
	// already been substituted once (so repeated uses charge scalarBudget).
	paramUsed map[string]bool
}

// resolveCallMulti resolves a transform call that may desugar into one or more
// IR transforms (e.g., composite expressions over aggregates/windows, or
// multi-step pipeline bodies inside `group`).
func (s *scope) resolveCallMulti(call *syntax.CallExpr) ([]ir.Transform, *scope, error) {
	fn, ok := lookupFunc(call.Func)
	if !ok {
		return nil, nil, unknownTransform(call.Func)
	}
	if fn.Kind != FuncTransform {
		return nil, nil, fmt.Errorf("%w: %q", ErrNotTransform, call.Func)
	}

	switch fn.Name {
	case "std.derive":
		return s.resolveDeriveMulti(call)
	case "std.aggregate":
		return s.resolveAggregateMulti(call)
	case "std.group":
		return s.resolveGroupMulti(call)
	case "std.window":
		return s.resolveWindowMulti(call)
	default:
		rt, next, err := s.resolveCall(call)
		if err != nil {
			return nil, nil, err
		}
		return []ir.Transform{rt}, next, nil
	}
}

// resolveCall resolves a single-transform call against the current scope.
func (s *scope) resolveCall(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	fn, ok := lookupFunc(call.Func)
	if !ok {
		return nil, nil, unknownTransform(call.Func)
	}
	if fn.Kind != FuncTransform {
		return nil, nil, fmt.Errorf("%w: %q", ErrNotTransform, call.Func)
	}

	switch fn.Name {
	case "std.filter":
		return s.resolveFilter(call)
	case "std.select":
		return s.resolveSelect(call)
	case "std.sort":
		return s.resolveSort(call)
	case "std.take":
		return s.resolveTake(call)
	case "std.join":
		return s.resolveJoin(call)
	case "std.append":
		return s.resolveAppend(call)
	case "std.remove":
		return s.resolveSetOp(call, "remove")
	case "std.intersect":
		return s.resolveSetOp(call, "intersect")
	case "std.search":
		return s.resolveSearch(call)
	default:
		return nil, nil, unimplemented(fn.Name)
	}
}

func (s *scope) resolveFilter(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `filter` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	badCol := call.Args[0].Name
	if badCol == "" {
		badCol = call.Args[0].Alias
	}
	if badCol != "" {
		return nil, nil, fmt.Errorf(
			"%w: `filter` does not take named argument %q (use '==' for equality, e.g. `filter %s == ...`)",
			ErrInvalidArgument,
			badCol,
			badCol,
		)
	}
	if tup, ok := call.Args[0].Value.(*syntax.TupleExpr); ok && len(tup.Fields) == 1 && tup.Fields[0].Name != "" {
		return nil, nil, fmt.Errorf(
			"%w: `filter` expects a boolean predicate, got assignment %q (use '==' for equality)",
			ErrInvalidArgument,
			tup.Fields[0].Name,
		)
	}
	pred, err := s.resolveExpr(call.Args[0].Value)
	if err != nil {
		return nil, nil, err
	}
	return &ir.Filter{Predicate: pred}, s, nil
}

func (s *scope) resolveSelect(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `select` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	arg := call.Args[0]

	// Exclusion form: `select !{ … }` is `!` applied to a tuple of column paths.
	if un, ok := arg.Value.(*syntax.UnaryExpr); ok && un.Op == token.TokenNot {
		tup, ok := un.Expr.(*syntax.TupleExpr)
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
	segsList := make([][]string, len(assigns))
	cols := make([]ir.Column, len(assigns))
	for i, a := range assigns {
		e, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		name := a.Name
		var segs []string
		if name == "" {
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
		fields[i] = e
		names[i] = name
		segsList[i] = segs
		cols[i] = s.columnForSegments(e, name, segs)
	}
	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      cols,
		source:       s.source,
		sourceCols:   cols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return &ir.Select{Fields: fields, Names: names, Segments: segsList}, next, nil
}

func (s *scope) resolveDeriveMulti(call *syntax.CallExpr) ([]ir.Transform, *scope, error) {
	assigns, err := assignmentsFromArgs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	// Window derives evaluate every assignment against the input scope s, so
	// earlier assignments must not shadow zero-arg user functions in later ones.
	hasRawWindow := false
	for _, a := range assigns {
		if s.isWindowCall(a.Value) {
			hasRawWindow = true
			break
		}
	}
	rawAssigns := append([]syntax.Assignment(nil), assigns...)
	var savedInline int
	if s.inlineCount != nil {
		savedInline = *s.inlineCount
	}
	expandAssigns := func(src []syntax.Assignment, sequential bool) ([]syntax.Assignment, bool, error) {
		out := append([]syntax.Assignment(nil), src...)
		expScope := *s
		expScope.columns = append([]ir.Column(nil), s.columns...)
		hasWin := false
		for i := range out {
			expanded, err := expScope.expandUserFuncsAST(out[i].Value)
			if err != nil {
				return nil, false, err
			}
			out[i].Value = expanded
			if expScope.isWindowCall(expanded) {
				hasWin = true
			}
			if sequential && out[i].Name != "" {
				segs := identsToStrings(out[i].Segments)
				if len(segs) == 0 {
					segs = []string{out[i].Name}
				}
				if idx, _, lerr := lookupColumnSegments(expScope.columns, segs); lerr == nil && idx < 0 {
					expScope.columns = append(expScope.columns, ir.Column{Name: out[i].Name, Segments: segs})
				}
			}
		}
		return out, hasWin, nil
	}
	var hasExpandedWindow bool
	assigns, hasExpandedWindow, err = expandAssigns(rawAssigns, !hasRawWindow)
	if err != nil {
		return nil, nil, err
	}
	// If the raw window classification flipped after macro expansion, re-expand
	// from rawAssigns using the matching scoping mode without double-charging.
	if hasRawWindow != hasExpandedWindow {
		if s.inlineCount != nil {
			*s.inlineCount = savedInline
		}
		assigns, hasExpandedWindow, err = expandAssigns(rawAssigns, !hasExpandedWindow)
		if err != nil {
			return nil, nil, err
		}
	}
	// PRQL interprets an aggregate used in `derive` as a window function, not an
	// aggregation. A derive that contains one is lowered to ir.Window (plus a
	// post-Select when wrapped in a composite expression).
	if hasExpandedWindow {
		return s.resolveWindowDeriveMulti(assigns)
	}
	out := make([]ir.Assignment, len(assigns))
	work := *s
	work.columns = append([]ir.Column(nil), s.columns...)
	work.sourceCols = append([]ir.Column(nil), s.sourceCols...)
	for i, a := range assigns {
		name := a.Name
		var segs []string
		if name == "" {
			name, err = work.inferName(a.Value)
			if err != nil {
				return nil, nil, err
			}
			segs = work.inferSegments(a.Value, name)
		} else {
			segs = identsToStrings(a.Segments)
			if len(segs) == 0 {
				segs = []string{name}
			}
		}
		e, err := work.resolveExpr(a.Value)
		if err != nil {
			return nil, nil, err
		}
		out[i] = ir.Assignment{Name: name, Segments: segs, Value: e}
		col := work.columnForSegments(e, name, segs)
		if idx, _, err := lookupColumnSegments(work.columns, segs); err != nil {
			return nil, nil, err
		} else if idx >= 0 {
			work.columns[idx] = col
		} else {
			work.columns = append(work.columns, col)
		}
		s.updateSourceCols(work.sourceCols, segs, col)
	}
	next := &scope{
		provider:     s.provider,
		env:          s.env,
		columns:      work.columns,
		source:       s.source,
		sourceCols:   work.sourceCols,
		inlineCount:  s.inlineCount,
		scalarBudget: s.scalarBudget,
	}
	return []ir.Transform{&ir.Derive{Assignments: out}}, next, nil
}

// updateSourceCols overwrites any entry in a cloned sourceCols slice whose
// discrete segments match segs.
func (s *scope) updateSourceCols(srcCols []ir.Column, segs []string, col ir.Column) {
	if sidx, _, err := lookupColumnSegments(srcCols, segs); err == nil && sidx >= 0 {
		srcCols[sidx] = col
	}
}

func (s *scope) resolveSort(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	exprs, err := fieldExprs(call.Args)
	if err != nil {
		return nil, nil, err
	}
	fields := make([]ir.SortField, len(exprs))
	for i, e := range exprs {
		desc := false
		if un, ok := e.(*syntax.UnaryExpr); ok && un.Op == token.TokenMinus {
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

func (s *scope) resolveTake(call *syntax.CallExpr) (ir.Transform, *scope, error) {
	if len(call.Args) != 1 {
		return nil, nil, fmt.Errorf(
			"%w: `take` takes one argument, got %d",
			ErrInvalidArgument,
			len(call.Args),
		)
	}
	if rng, ok := call.Args[0].Value.(*syntax.RangeExpr); ok {
		t, err := resolveTakeRange(rng, s.env)
		if err != nil {
			return nil, nil, err
		}
		return t, s, nil
	}
	// `take n` selects the first n rows: an open start with n as the end.
	end, err := resolveTakeBound(call.Args[0].Value, s.env)
	if err != nil {
		return nil, nil, err
	}
	return &ir.Take{End: end}, s, nil
}

// resolveTakeRange lowers a `take start..end` range into a Take transform.
func resolveTakeRange(rng *syntax.RangeExpr, env *Env) (*ir.Take, error) {
	if rng.Start == nil && rng.End == nil {
		return nil, fmt.Errorf("%w: take range must have a start or an end", ErrInvalidArgument)
	}
	t := &ir.Take{}
	if rng.Start != nil {
		start, err := resolveTakeBound(rng.Start, env)
		if err != nil {
			return nil, err
		}
		t.Start = start
	}
	if rng.End != nil {
		end, err := resolveTakeBound(rng.End, env)
		if err != nil {
			return nil, err
		}
		t.End = end
	}
	return t, nil
}

// resolveTakeBound resolves a `take` bound to an integer expression.
func resolveTakeBound(e syntax.Expr, env *Env) (ir.Expr, error) {
	switch ex := e.(type) {
	case *syntax.LiteralExpr:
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
	case *syntax.ParamExpr:
		return &ir.Param{Name: ex.Name, Index: ex.Index}, nil
	case *syntax.IdentExpr:
		if !ex.Quoted && env != nil {
			if v, ok := env.scalar(ex.Name); ok {
				if l, ok := v.(*ir.Literal); ok && l.Type == ir.TypeInt {
					return l, nil
				}
				if p, ok := v.(*ir.Param); ok {
					return p, nil
				}
			}
		}
		return nil, fmt.Errorf(
			"%w: take bound must be an integer literal or parameter",
			ErrInvalidLiteral,
		)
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
func assignmentsFromArgs(args []syntax.CallArg) ([]syntax.Assignment, error) {
	if len(args) == 1 {
		if tup, ok := args[0].Value.(*syntax.TupleExpr); ok {
			out := make([]syntax.Assignment, len(tup.Fields))
			for i, f := range tup.Fields {
				out[i] = syntax.Assignment(f)
			}
			return out, nil
		}
	}
	out := make([]syntax.Assignment, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, fmt.Errorf("%w: unexpected named argument %q", ErrInvalidArgument, a.Name)
		}
		out[i] = syntax.Assignment{Name: a.Alias, Segments: a.AliasSegments, Value: a.Value}
	}
	return out, nil
}

// fieldExprs flattens a transform's arguments into a list of field expressions:
// a single tuple argument expands to its fields; otherwise each positional
// argument is one field.
func fieldExprs(args []syntax.CallArg) ([]syntax.Expr, error) {
	if len(args) == 1 {
		if tup, ok := args[0].Value.(*syntax.TupleExpr); ok {
			out := make([]syntax.Expr, len(tup.Fields))
			for i, f := range tup.Fields {
				out[i] = f.Value
			}
			return out, nil
		}
	}
	out := make([]syntax.Expr, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, fmt.Errorf("%w: unexpected named argument %q", ErrInvalidArgument, a.Name)
		}
		out[i] = a.Value
	}
	return out, nil
}

// exclusionPaths extracts the discrete column segment paths of a `select !{ … }` tuple.
func exclusionPaths(tup *syntax.TupleExpr) ([][]string, error) {
	out := make([][]string, len(tup.Fields))
	for i, f := range tup.Fields {
		if f.Name != "" {
			return nil, fmt.Errorf("%w: `select !` fields must not be named", ErrInvalidArgument)
		}
		idents, ok := exprIdents(f.Value)
		if !ok {
			return nil, fmt.Errorf("%w: cannot determine a name for %T", ErrInvalidArgument, f.Value)
		}
		out[i] = identsToStrings(idents)
	}
	return out, nil
}
