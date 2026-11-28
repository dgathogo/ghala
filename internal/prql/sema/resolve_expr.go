package sema

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// inlineFunc resolves a call to a user-defined function by substituting its
// arguments for its parameters and resolving the body in the caller's scope.
// The body is resolved in a child scope that keeps the caller's columns (late
// binding) and adds the parameter bindings, so a parameter shadows a column of
// the same name.
const maxInlineExpansions = 1024

func (s *scope) inlineFunc(name string, uf *userFunc, call *ast.CallExpr) (ir.Expr, error) {
	if slices.Contains(s.activeFuncs, name) {
		return nil, fmt.Errorf(
			"%w: recursive function %q",
			ErrInvalidArgument, name,
		)
	}
	if s.inlineCount == nil {
		n := 0
		s.inlineCount = &n
	}
	*s.inlineCount++
	if *s.inlineCount > maxInlineExpansions {
		return nil, fmt.Errorf(
			"%w: function inlining exceeded limit (%d)",
			ErrInvalidArgument, maxInlineExpansions,
		)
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
	maps.Copy(params, s.params)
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
		case "std.text.search":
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
		if errors.Is(err, ErrColumnNotFound) && !strings.Contains(path, ".") {
			if matched, merr := resolveUniqueSuffix(s.thisCols, path); merr == nil {
				left, err = matched, nil
			} else if !errors.Is(merr, ErrColumnNotFound) {
				return nil, merr
			}
		}
		if err != nil {
			return nil, err
		}
	}
	right, err := s.resolveColumn("that." + path)
	if err != nil {
		return nil, err
	}
	return &ir.Binary{Op: token.TokenEq, Left: left, Right: right, Type: ir.TypeBool}, nil
}

// resolveUniqueSuffix finds a single prefixed column `<prefix>.<name>` in cols
// matching bare name, used when `==col` joins a 3rd+ table onto a column from
// an earlier joined relation.
func resolveUniqueSuffix(cols []ir.Column, name string) (ir.Expr, error) {
	suffix := "." + name
	matchIdx := -1
	for i, c := range cols {
		if len(c.Name) > len(suffix) && strings.EqualFold(c.Name[len(c.Name)-len(suffix):], suffix) {
			if matchIdx >= 0 {
				return nil, fmt.Errorf("%w: %q matches multiple joined columns", ErrAmbiguousColumn, name)
			}
			matchIdx = i
		}
	}
	if matchIdx < 0 {
		return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, name)
	}
	c := cols[matchIdx]
	return &ir.ColumnRef{Index: matchIdx, Name: c.Name, Type: c.Type}, nil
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
	left, right, err = coerceComparison(ex.Op, left, right)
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
			if len(s.sourceCols) > 0 {
				return resolveInColumns(s.sourceCols, rest, path, 0)
			}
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
	total := n - 1 // separators
	for i := range n {
		total += len(buf[i])
	}
	var b strings.Builder
	b.Grow(total)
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
	total := len(parts) - 1 // separators
	for _, p := range parts {
		total += len(p)
	}
	var b strings.Builder
	b.Grow(total)
	for i, part := range slices.Backward(parts) {
		if i != len(parts)-1 {
			b.WriteByte('.')
		}
		b.WriteString(part)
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
	case *ir.EnumRef:
		return ex.Type
	case *ir.FString:
		return ex.Type
	case *ir.Case:
		return ex.Type
	case *ir.ExcludedRef:
		return ex.Type
	case *ir.Array:
		return ex.Type
	case *ir.Tuple:
		return ex.Type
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

// isComparisonOp reports whether op is a comparison whose operands must share a
// type family.
func isComparisonOp(op token.Type) bool {
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return true
	default:
		return false
	}
}

// coerceComparison enforces the comparison type rule: the two operands must be in
// the same type family. int and float are one numeric family; every other type is
// its own family. A literal or parameter operand is first coerced to the other
// operand's type when the coercion is well defined (a text literal to a temporal
// column, a date literal to a timestamp), so `ts == "2026-09-15"` keeps working
// while `text_col == ts_col` is rejected. A cross-family comparison is an error.
func coerceComparison(op token.Type, left, right ir.Expr) (ir.Expr, ir.Expr, error) {
	if !isComparisonOp(op) {
		return left, right, nil
	}
	lt, rt := exprType(left), exprType(right)
	if isCoercibleOperand(left) && rt != ir.TypeUnknown {
		if c, ok := coerceOperand(left, rt); ok {
			left, lt = c, rt
		}
	}
	if isCoercibleOperand(right) && lt != ir.TypeUnknown {
		if c, ok := coerceOperand(right, lt); ok {
			right, rt = c, lt
		}
	}
	if !sameTypeFamily(lt, rt) {
		return nil, nil, fmt.Errorf("%w: cannot compare %s with %s", ErrTypeMismatch, lt, rt)
	}
	return left, right, nil
}

// isCoercibleOperand reports whether e is a literal or parameter, the operands
// that may be retyped to match the other side of a comparison.
func isCoercibleOperand(e ir.Expr) bool {
	switch e.(type) {
	case *ir.Literal, *ir.Param:
		return true
	default:
		return false
	}
}

// coerceOperand retypes a literal or parameter to the target type when the
// coercion is well defined, returning the retyped expression. An operand whose
// type is not yet known (a bare parameter) takes the target type. The value is
// left as written; the executor parses a temporal value from its string form.
func coerceOperand(e ir.Expr, to ir.Type) (ir.Expr, bool) {
	from := exprType(e)
	if from == to {
		return e, true
	}
	if from != ir.TypeUnknown && !coercibleType(from, to) {
		return nil, false
	}
	switch v := e.(type) {
	case *ir.Literal:
		lit := *v
		lit.Type = to
		return &lit, true
	case *ir.Param:
		p := *v
		p.Type = to
		return &p, true
	default:
		return nil, false
	}
}

// coercibleType reports whether a value of type from can be coerced to type to
// for a comparison. Only well-defined widenings are allowed: a text value to a
// temporal type (parsed at evaluation), a date to a timestamp or back, and a text
// label to an enum column (resolved to the declared member at plan build time).
func coercibleType(from, to ir.Type) bool {
	switch to {
	case ir.TypeTimestamp:
		return from == ir.TypeText || from == ir.TypeDate
	case ir.TypeDate:
		return from == ir.TypeText || from == ir.TypeTimestamp
	case ir.TypeTime:
		return from == ir.TypeText
	case ir.TypeEnum:
		return from == ir.TypeText
	default:
		return false
	}
}

// sameTypeFamily reports whether two types may be compared. int and float are one
// numeric family; every other type is its own family. An unknown or null type is
// allowed through: null comparisons are unknown (SQL semantics), not a type
// error, and an unresolved type is deferred to run time.
func sameTypeFamily(a, b ir.Type) bool {
	if a == ir.TypeUnknown || b == ir.TypeUnknown || a == ir.TypeNull || b == ir.TypeNull {
		return true
	}
	if isNumericType(a) && isNumericType(b) {
		return true
	}
	return a == b
}

// isNumericType reports whether t is an integer or floating-point type.
func isNumericType(t ir.Type) bool {
	return t == ir.TypeInt || t == ir.TypeFloat
}

func columnFor(e ir.Expr, name string) ir.Column {
	return ir.Column{Name: name, Type: exprType(e)}
}
