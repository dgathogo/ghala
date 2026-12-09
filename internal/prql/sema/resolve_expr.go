package sema

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

const (
	// MaxInlineExpansions bounds total user function and relation inlining
	// expansions across a statement to prevent cycles and exponential AST blowup.
	MaxInlineExpansions = 128
	// MaxExpandedASTNodes bounds the expanded AST/IR node budget across macro
	// and expression resolution to prevent exponential DAG DoS.
	MaxExpandedASTNodes = 4096
)

var errScalarFieldAccess = errors.New("sema: field access on non-composite column")

func (s *scope) bumpInlineCount() error {
	if s.inlineCount == nil {
		n := 0
		s.inlineCount = &n
	}
	*s.inlineCount++
	if *s.inlineCount > MaxInlineExpansions {
		return fmt.Errorf(
			"%w: inlining exceeded MaxInlineExpansions (%d)",
			ErrInvalidArgument, MaxInlineExpansions,
		)
	}
	return nil
}

func chargeBudget(budget *int, cost int) error {
	if budget == nil {
		return nil
	}
	*budget -= cost
	if *budget < 0 {
		return fmt.Errorf(
			"%w: expression expansion exceeded MaxExpandedASTNodes (%d)",
			ErrInvalidArgument, MaxExpandedASTNodes,
		)
	}
	return nil
}

// expandUserFuncsAST macro-expands user-defined `let` function calls inside an
// AST expression so window/aggregate calls and relation-producing functions
// inline cleanly before transform classification.
func (s *scope) expandUserFuncsAST(e ast.Expr) (ast.Expr, error) {
	if e == nil || s.env == nil || len(s.env.funcs) == 0 {
		return e, nil
	}
	budget := MaxExpandedASTNodes
	out, _, err := s.expandUserFuncsASTWithWeight(e, &budget)
	return out, err
}

func (s *scope) isShadowedFunc(name string) bool {
	return len(s.shadowedFuncs) > 0 && s.shadowedFuncs[strings.ToLower(name)]
}

func (s *scope) expandUserFuncsASTWithWeight(e ast.Expr, budget *int) (ast.Expr, int, error) {
	if e == nil {
		return nil, 0, nil
	}
	if err := chargeBudget(budget, 1); err != nil {
		return nil, 0, err
	}
	switch ex := e.(type) {
	case *ast.CallExpr:
		if !s.isShadowedFunc(ex.Func) {
			if uf, ok := s.env.lookupUserFunc(ex.Func); ok {
				if slices.Contains(s.activeFuncs, ex.Func) {
					return nil, 0, fmt.Errorf("%w: recursive function %q", ErrInvalidArgument, ex.Func)
				}
				if err := s.bumpInlineCount(); err != nil {
					return nil, 0, err
				}
				if len(ex.Args) != len(uf.params) {
					return nil, 0, fmt.Errorf(
						"%w: function %q expects %d arguments, got %d",
						ErrInvalidArgument, ex.Func, len(uf.params), len(ex.Args),
					)
				}
				subst := make(map[string]ast.Expr, len(uf.params))
				weights := make(map[string]int, len(uf.params))
				for i, a := range ex.Args {
					if a.Name != "" {
						return nil, 0, unimplemented("named function arguments")
					}
					expandedArg, argW, err := s.expandUserFuncsASTWithWeight(a.Value, budget)
					if err != nil {
						return nil, 0, err
					}
					subst[uf.params[i]] = expandedArg
					weights[uf.params[i]] = argW
				}
				body, _, err := substituteParamsASTWithWeight(uf.body, subst, weights, budget)
				if err != nil {
					return nil, 0, err
				}
				child := *s
				child.activeFuncs = append(append([]string(nil), s.activeFuncs...), ex.Func)
				return child.expandUserFuncsASTWithWeight(body, budget)
			}
		}
		changed := false
		totalW := 1
		newArgs := make([]ast.CallArg, len(ex.Args))
		for i, a := range ex.Args {
			v, w, err := s.expandUserFuncsASTWithWeight(a.Value, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != a.Value {
				changed = true
			}
			a.Value = v
			newArgs[i] = a
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Args = newArgs
		return &cp, totalW, nil

	case *ast.FieldAccessExpr:
		p, w, err := s.expandUserFuncsASTWithWeight(ex.Parent, budget)
		if err != nil {
			return nil, 0, err
		}
		if p == ex.Parent {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Parent = p
		return &cp, 1 + w, nil

	case *ast.BinaryExpr:
		l, lw, err := s.expandUserFuncsASTWithWeight(ex.Left, budget)
		if err != nil {
			return nil, 0, err
		}
		r, rw, err := s.expandUserFuncsASTWithWeight(ex.Right, budget)
		if err != nil {
			return nil, 0, err
		}
		if l == ex.Left && r == ex.Right {
			return ex, 1 + lw + rw, nil
		}
		cp := *ex
		cp.Left = l
		cp.Right = r
		return &cp, 1 + lw + rw, nil

	case *ast.UnaryExpr:
		sub, w, err := s.expandUserFuncsASTWithWeight(ex.Expr, budget)
		if err != nil {
			return nil, 0, err
		}
		if sub == ex.Expr {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Expr = sub
		return &cp, 1 + w, nil

	case *ast.RangeExpr:
		st, sw, err := s.expandUserFuncsASTWithWeight(ex.Start, budget)
		if err != nil {
			return nil, 0, err
		}
		en, ew, err := s.expandUserFuncsASTWithWeight(ex.End, budget)
		if err != nil {
			return nil, 0, err
		}
		if st == ex.Start && en == ex.End {
			return ex, 1 + sw + ew, nil
		}
		cp := *ex
		cp.Start = st
		cp.End = en
		return &cp, 1 + sw + ew, nil

	case *ast.CaseExpr:
		changed := false
		totalW := 1
		branches := make([]ast.CaseBranch, len(ex.Branches))
		for i, br := range ex.Branches {
			c, cw, err := s.expandUserFuncsASTWithWeight(br.Condition, budget)
			if err != nil {
				return nil, 0, err
			}
			v, vw, err := s.expandUserFuncsASTWithWeight(br.Value, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += cw + vw
			if c != br.Condition || v != br.Value {
				changed = true
			}
			branches[i] = ast.CaseBranch{Condition: c, Value: v}
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Branches = branches
		return &cp, totalW, nil

	case *ast.TupleExpr:
		changed := false
		totalW := 1
		fields := make([]ast.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			v, w, err := s.expandUserFuncsASTWithWeight(f.Value, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != f.Value {
				changed = true
			}
			f.Value = v
			fields[i] = f
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Fields = fields
		return &cp, totalW, nil

	case *ast.ArrayExpr:
		changed := false
		totalW := 1
		items := make([]ast.Expr, len(ex.Items))
		for i, it := range ex.Items {
			v, w, err := s.expandUserFuncsASTWithWeight(it, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != it {
				changed = true
			}
			items[i] = v
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Items = items
		return &cp, totalW, nil

	case *ast.FStringExpr:
		changed := false
		totalW := 1
		parts := make([]ast.FStringPart, len(ex.Parts))
		for i, p := range ex.Parts {
			if p.Expr != nil {
				v, w, err := s.expandUserFuncsASTWithWeight(p.Expr, budget)
				if err != nil {
					return nil, 0, err
				}
				totalW += w
				if v != p.Expr {
					changed = true
				}
				p.Expr = v
			} else {
				totalW++
			}
			parts[i] = p
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Parts = parts
		return &cp, totalW, nil

	case *ast.FuncExpr:
		child := *s
		if len(ex.Params) > 0 {
			shadow := make(map[string]bool, len(s.shadowedFuncs)+len(ex.Params))
			maps.Copy(shadow, s.shadowedFuncs)
			for _, p := range ex.Params {
				shadow[strings.ToLower(p.Name)] = true
			}
			child.shadowedFuncs = shadow
		}
		b, w, err := child.expandUserFuncsASTWithWeight(ex.Body, budget)
		if err != nil {
			return nil, 0, err
		}
		if b == ex.Body {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Body = b
		return &cp, 1 + w, nil

	case *ast.IdentExpr:
		if !ex.Quoted && s.env != nil && !s.isShadowedFunc(ex.Name) {
			idx, _, err := lookupColumnSegments(s.columns, []string{ex.Name})
			if err != nil {
				return nil, 0, err
			}
			if idx < 0 {
				if uf, ok := s.env.lookupUserFunc(ex.Name); ok && len(uf.params) == 0 {
					if slices.Contains(s.activeFuncs, ex.Name) {
						return nil, 0, fmt.Errorf("%w: recursive function %q", ErrInvalidArgument, ex.Name)
					}
					if err := s.bumpInlineCount(); err != nil {
						return nil, 0, err
					}
					child := *s
					child.activeFuncs = append(append([]string(nil), s.activeFuncs...), ex.Name)
					return child.expandUserFuncsASTWithWeight(uf.body, budget)
				}
			}
		}
		return e, 1, nil

	default:
		return e, 1, nil
	}
}

func substituteParamsASTWithWeight(
	e ast.Expr,
	subst map[string]ast.Expr,
	weights map[string]int,
	budget *int,
) (ast.Expr, int, error) {
	if e == nil {
		return nil, 0, nil
	}
	if len(subst) == 0 {
		return e, 1, nil
	}
	if err := chargeBudget(budget, 1); err != nil {
		return nil, 0, err
	}
	switch ex := e.(type) {
	case *ast.IdentExpr:
		if rep, ok := subst[ex.Name]; ok {
			w := max(weights[ex.Name], 1)
			if err := chargeBudget(budget, w-1); err != nil {
				return nil, 0, err
			}
			return rep, w, nil
		}
		return ex, 1, nil
	case *ast.FieldAccessExpr:
		p, w, err := substituteParamsASTWithWeight(ex.Parent, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		if p == ex.Parent {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Parent = p
		return &cp, 1 + w, nil
	case *ast.UnaryExpr:
		sub, w, err := substituteParamsASTWithWeight(ex.Expr, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		if sub == ex.Expr {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Expr = sub
		return &cp, 1 + w, nil
	case *ast.BinaryExpr:
		l, lw, err := substituteParamsASTWithWeight(ex.Left, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		r, rw, err := substituteParamsASTWithWeight(ex.Right, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		if l == ex.Left && r == ex.Right {
			return ex, 1 + lw + rw, nil
		}
		cp := *ex
		cp.Left = l
		cp.Right = r
		return &cp, 1 + lw + rw, nil
	case *ast.CallExpr:
		args := make([]ast.CallArg, len(ex.Args))
		changed := false
		totalW := 1
		for i, a := range ex.Args {
			v, w, err := substituteParamsASTWithWeight(a.Value, subst, weights, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != a.Value {
				changed = true
			}
			a.Value = v
			args[i] = a
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Args = args
		return &cp, totalW, nil
	case *ast.TupleExpr:
		fields := make([]ast.TupleField, len(ex.Fields))
		changed := false
		totalW := 1
		for i, f := range ex.Fields {
			v, w, err := substituteParamsASTWithWeight(f.Value, subst, weights, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != f.Value {
				changed = true
			}
			f.Value = v
			fields[i] = f
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Fields = fields
		return &cp, totalW, nil
	case *ast.ArrayExpr:
		items := make([]ast.Expr, len(ex.Items))
		changed := false
		totalW := 1
		for i, it := range ex.Items {
			v, w, err := substituteParamsASTWithWeight(it, subst, weights, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += w
			if v != it {
				changed = true
			}
			items[i] = v
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Items = items
		return &cp, totalW, nil
	case *ast.RangeExpr:
		st, sw, err := substituteParamsASTWithWeight(ex.Start, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		en, ew, err := substituteParamsASTWithWeight(ex.End, subst, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		if st == ex.Start && en == ex.End {
			return ex, 1 + sw + ew, nil
		}
		cp := *ex
		cp.Start = st
		cp.End = en
		return &cp, 1 + sw + ew, nil
	case *ast.CaseExpr:
		branches := make([]ast.CaseBranch, len(ex.Branches))
		changed := false
		totalW := 1
		for i, br := range ex.Branches {
			c, cw, err := substituteParamsASTWithWeight(br.Condition, subst, weights, budget)
			if err != nil {
				return nil, 0, err
			}
			v, vw, err := substituteParamsASTWithWeight(br.Value, subst, weights, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += cw + vw
			if c != br.Condition || v != br.Value {
				changed = true
			}
			branches[i] = ast.CaseBranch{Condition: c, Value: v}
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Branches = branches
		return &cp, totalW, nil
	case *ast.FStringExpr:
		parts := make([]ast.FStringPart, len(ex.Parts))
		changed := false
		totalW := 1
		for i, p := range ex.Parts {
			if p.Expr != nil {
				v, w, err := substituteParamsASTWithWeight(p.Expr, subst, weights, budget)
				if err != nil {
					return nil, 0, err
				}
				totalW += w
				if v != p.Expr {
					changed = true
				}
				p.Expr = v
			} else {
				totalW++
			}
			parts[i] = p
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Parts = parts
		return &cp, totalW, nil
	case *ast.FuncExpr:
		filtered := make(map[string]ast.Expr, len(subst))
		maps.Copy(filtered, subst)
		for _, p := range ex.Params {
			delete(filtered, p.Name)
		}
		if len(filtered) == 0 {
			return ex, 1, nil
		}
		b, w, err := substituteParamsASTWithWeight(ex.Body, filtered, weights, budget)
		if err != nil {
			return nil, 0, err
		}
		if b == ex.Body {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Body = b
		return &cp, 1 + w, nil
	default:
		return e, 1, nil
	}
}

func chargeIRExpr(e ir.Expr, budget *int) error {
	if e == nil || budget == nil {
		return nil
	}
	if err := chargeBudget(budget, 1); err != nil {
		return err
	}
	switch ex := e.(type) {
	case *ir.Unary:
		return chargeIRExpr(ex.Expr, budget)
	case *ir.Binary:
		if err := chargeIRExpr(ex.Left, budget); err != nil {
			return err
		}
		return chargeIRExpr(ex.Right, budget)
	case *ir.IsNull:
		return chargeIRExpr(ex.Expr, budget)
	case *ir.Call:
		for _, a := range ex.Args {
			if err := chargeIRExpr(a.Value, budget); err != nil {
				return err
			}
		}
	case *ir.FString:
		for _, p := range ex.Parts {
			if err := chargeIRExpr(p.Expr, budget); err != nil {
				return err
			}
		}
	case *ir.Array:
		for _, it := range ex.Items {
			if err := chargeIRExpr(it, budget); err != nil {
				return err
			}
		}
	case *ir.Tuple:
		for _, f := range ex.Fields {
			if err := chargeIRExpr(f.Value, budget); err != nil {
				return err
			}
		}
	case *ir.Range:
		if err := chargeIRExpr(ex.Start, budget); err != nil {
			return err
		}
		return chargeIRExpr(ex.End, budget)
	case *ir.Case:
		for _, br := range ex.Branches {
			if err := chargeIRExpr(br.Condition, budget); err != nil {
				return err
			}
			if err := chargeIRExpr(br.Value, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

// inlineFunc resolves a call to a user-defined function by substituting its
// arguments for its parameters and resolving the body in the caller's scope.
// The body is resolved in a child scope that keeps the caller's columns (late
// binding) and adds the parameter bindings, so a parameter shadows a column of
// the same name.
func (s *scope) inlineFunc(name string, uf *userFunc, call *ast.CallExpr) (ir.Expr, error) {
	if slices.Contains(s.activeFuncs, name) {
		return nil, fmt.Errorf(
			"%w: recursive function %q",
			ErrInvalidArgument, name,
		)
	}
	if err := s.bumpInlineCount(); err != nil {
		return nil, err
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
	res, err := child.resolveExpr(uf.body)
	if err != nil {
		return nil, err
	}
	budget := MaxExpandedASTNodes
	if err := chargeIRExpr(res, &budget); err != nil {
		return nil, err
	}
	return res, nil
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
		if res, err := s.resolveColumnIdents([]ast.Ident{{Name: ex.Name, Quoted: ex.Quoted}}); err == nil {
			return res, nil
		} else if !ex.Quoted && errors.Is(err, ErrColumnNotFound) {
			if bound, ok := s.env.scalar(ex.Name); ok {
				if s.scalarBudget != nil {
					if cerr := chargeIRExpr(bound, s.scalarBudget); cerr != nil {
						return nil, cerr
					}
				}
				return bound, nil
			}
			if uf, ok := s.env.lookupUserFunc(ex.Name); ok && len(uf.params) == 0 {
				return s.inlineFunc(ex.Name, uf, &ast.CallExpr{Func: ex.Name})
			}
			return nil, err
		} else {
			return nil, err
		}

	case *ast.FieldAccessExpr:
		idents, ok := fieldAccessIdents(ex)
		if !ok {
			expanded, eerr := s.expandUserFuncsAST(ex)
			if eerr != nil {
				return nil, eerr
			}
			if expanded != ex {
				return s.resolveExpr(expanded)
			}
			return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, dottedPath(ex))
		}
		// Resolve visible columns BEFORE EnumRef and nullary stdlib functions.
		colRes, colErr := s.resolveColumnIdents(idents)
		if colErr == nil {
			return colRes, nil
		}
		if !errors.Is(colErr, ErrColumnNotFound) && !errors.Is(colErr, errScalarFieldAccess) {
			return nil, colErr
		}

		if ref, ok, err := s.resolveEnumRef(ex); err != nil {
			return nil, err
		} else if ok {
			return ref, nil
		}
		if idents[0].Quoted {
			// A backtick-quoted root that is not a visible column or declared
			// enum must not fall through to built-in nullary functions.
			if errors.Is(colErr, errScalarFieldAccess) {
				return nil, fmt.Errorf("%w: %q", ErrFieldNotFound, dottedPath(ex))
			}
			return nil, colErr
		}
		// A nullary stdlib function is written bare (`date.now`), so the parser
		// yields a field access rather than a call. Resolve it as a call.
		if path := dottedPath(ex); nullaryFuncs[strings.ToLower(path)] {
			return s.resolveExpr(&ast.CallExpr{Func: path, Position: ex.Pos()})
		}
		if errors.Is(colErr, errScalarFieldAccess) {
			return nil, fmt.Errorf("%w: %q", ErrFieldNotFound, dottedPath(ex))
		}
		return nil, colErr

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
		return s.resolveBinaryWith(ex, s.resolveExpr)

	case *ast.CallExpr:
		// A user-defined function is inlined at its call site before stdlib
		// resolution, so a user function may shadow a stdlib name.
		if !s.isShadowedFunc(ex.Func) {
			if uf, ok := s.env.lookupUserFunc(ex.Func); ok {
				return s.inlineFunc(ex.Func, uf, ex)
			}
		}
		return s.resolveBuiltinCallWith(ex, s.resolveExpr)

	case *ast.FStringExpr:
		return s.resolveInterpolatedStringWith(ex.Parts, s.resolveExpr)

	case *ast.ArrayExpr:
		return s.resolveArrayWith(ex, s.resolveExpr)

	case *ast.TupleExpr:
		return s.resolveTupleWith(ex, s.resolveExpr)

	case *ast.RangeExpr:
		return s.resolveRangeWith(ex, s.resolveExpr)

	case *ast.CaseExpr:
		return s.resolveCaseWith(ex, s.resolveExpr)

	default:
		return nil, unimplemented(describeExprNode(e))
	}
}

func (s *scope) resolveBuiltinCallWith(
	ex *ast.CallExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
		if err != nil {
			return nil, err
		}
		return &ir.Call{Func: fn.Name, Args: args}, nil
	case "std.text.lower", "std.text.upper", "std.text.length",
		"std.text.ltrim", "std.text.rtrim", "std.text.trim":
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
	case "std.json.get":
		args, err := s.resolveCallArgsWith(ex, resolveChild)
		if err != nil {
			return nil, err
		}
		if len(args) != 2 {
			return nil, fmt.Errorf(
				"%w: %s takes two arguments, got %d",
				ErrInvalidArgument, fn.Name, len(args),
			)
		}
		return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeUnknown}, nil
	case "std.text.replace", "std.text.extract":
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveDateDiffArgsWith(ex, resolveChild)
		if err != nil {
			return nil, err
		}
		return &ir.Call{Func: fn.Name, Args: args, Type: ir.TypeInt}, nil
	case "std.date.to_text":
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
		return s.resolveMathCallWith(ex, fn.Name, 1, ir.TypeUnknown, resolveChild)
	case "std.math.floor", "std.math.ceil":
		return s.resolveMathCallWith(ex, fn.Name, 1, ir.TypeInt, resolveChild)
	case "std.math.pi":
		return s.resolveMathCallWith(ex, fn.Name, 0, ir.TypeFloat, resolveChild)
	case "std.math.round", "std.math.pow", "std.math.log":
		return s.resolveMathCallWith(ex, fn.Name, 2, ir.TypeFloat, resolveChild)
	case "std.math.exp", "std.math.ln", "std.math.log10", "std.math.sqrt",
		"std.math.degrees", "std.math.radians", "std.math.cos", "std.math.acos",
		"std.math.sin", "std.math.asin", "std.math.tan", "std.math.atan":
		return s.resolveMathCallWith(ex, fn.Name, 1, ir.TypeFloat, resolveChild)
	case "std.coalesce":
		args, err := s.resolveCallArgsWith(ex, resolveChild)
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
			l, r, err := s.coerceComparison(token.TokenCoalesce, out, a.Value)
			if err != nil {
				return nil, err
			}
			out = &ir.Binary{
				Op:    token.TokenCoalesce,
				Left:  l,
				Right: r,
				Type:  binaryType(token.TokenCoalesce, l, r),
			}
		}
		return out, nil
	default:
		return nil, unimplemented(fn.Name)
	}
}

func (s *scope) resolveArrayWith(
	ex *ast.ArrayExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	items := make([]ir.Expr, len(ex.Items))
	for i, it := range ex.Items {
		r, err := resolveChild(it)
		if err != nil {
			return nil, err
		}
		items[i] = r
	}
	return &ir.Array{Items: items, Type: ir.TypeArray}, nil
}

func (s *scope) resolveTupleWith(
	ex *ast.TupleExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	fields := make([]ir.TupleField, len(ex.Fields))
	for i, f := range ex.Fields {
		r, err := resolveChild(f.Value)
		if err != nil {
			return nil, err
		}
		typ, typeName, enumID := exprTypeIdentity(r)
		segs := identsToStrings(f.Segments)
		if len(segs) == 0 && f.Name != "" {
			segs = []string{f.Name}
		}
		fields[i] = ir.TupleField{
			Name:     f.Name,
			Segments: segs,
			Value:    r,
			Type:     typ,
			TypeName: typeName,
			EnumID:   enumID,
		}
	}
	return &ir.Tuple{Fields: fields, Type: ir.TypeTuple}, nil
}

// resolveInterpolatedStringWith resolves f-strings using resolveChild for each
// interpolated part.
func (s *scope) resolveInterpolatedStringWith(
	raw []ast.FStringPart,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	parts := make([]ir.FStringPart, len(raw))
	for i, p := range raw {
		if p.Expr == nil {
			parts[i] = ir.FStringPart{Text: p.Text}
			continue
		}
		r, err := resolveChild(p.Expr)
		if err != nil {
			return nil, err
		}
		parts[i] = ir.FStringPart{Expr: r}
	}
	return &ir.FString{Parts: parts, Type: ir.TypeText}, nil
}

// resolveDateDiffArgsWith resolves `date.diff unit start end` using resolveChild.
func (s *scope) resolveDateDiffArgsWith(
	ex *ast.CallExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) ([]ir.CallArg, error) {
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
	start, err := resolveChild(ex.Args[1].Value)
	if err != nil {
		return nil, err
	}
	end, err := resolveChild(ex.Args[2].Value)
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
func (s *scope) resolveMathCallWith(
	ex *ast.CallExpr,
	name string,
	arity int,
	typ ir.Type,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	args, err := s.resolveCallArgsWith(ex, resolveChild)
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

// resolveCallArgsWith resolves a call's arguments in order using resolveChild.
func (s *scope) resolveCallArgsWith(
	ex *ast.CallExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) ([]ir.CallArg, error) {
	args := make([]ir.CallArg, len(ex.Args))
	for i, a := range ex.Args {
		r, err := resolveChild(a.Value)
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
	default:
		return fmt.Sprintf("expression %T", e)
	}
}

// resolveSelfEquality lowers PRQL's self-equality operator `==col` (used in join
// conditions) into `this.col == that.col`.
func (s *scope) resolveSelfEquality(ex *ast.UnaryExpr) (ir.Expr, error) {
	idents, ok := exprIdents(ex.Expr)
	if !ok {
		return nil, fmt.Errorf("%w: `==` expects a column name", ErrInvalidArgument)
	}
	thisIdents := append([]ast.Ident{{Name: "this"}}, idents...)
	left, err := s.resolveColumnIdents(thisIdents)
	if err != nil {
		if errors.Is(err, ErrColumnNotFound) && len(idents) == 1 {
			if matched, merr := resolveUniqueSuffix(s.thisCols, idents[0].Name, s.provider); merr == nil {
				left, err = matched, nil
			} else if !errors.Is(merr, ErrColumnNotFound) {
				return nil, merr
			}
		}
		if err != nil {
			return nil, err
		}
	}
	thatIdents := append([]ast.Ident{{Name: "that"}}, idents...)
	right, err := s.resolveColumnIdents(thatIdents)
	if err != nil {
		return nil, err
	}
	left, right, err = s.coerceComparison(token.TokenEq, left, right)
	if err != nil {
		return nil, err
	}
	return &ir.Binary{Op: token.TokenEq, Left: left, Right: right, Type: ir.TypeBool}, nil
}

// resolveUniqueSuffix finds a single prefixed column `<prefix>.<name>` in cols
// matching bare name, used when `==col` joins a 3rd+ table onto a column from
// an earlier joined relation.
func resolveUniqueSuffix(cols []ir.Column, name string, provider SchemaProvider) (ir.Expr, error) {
	matchIdx := -1
	for i, c := range cols {
		segs := effectiveSegments(c)
		if len(segs) >= 2 && strings.EqualFold(segs[len(segs)-1], name) {
			if matchIdx >= 0 {
				return nil, fmt.Errorf("%w: %q matches multiple joined columns", ErrAmbiguousColumn, name)
			}
			matchIdx = i
			continue
		}
		if len(c.Segments) == 0 {
			suffix := "." + name
			if len(c.Name) > len(suffix) && strings.EqualFold(c.Name[len(c.Name)-len(suffix):], suffix) {
				if matchIdx >= 0 {
					return nil, fmt.Errorf("%w: %q matches multiple joined columns", ErrAmbiguousColumn, name)
				}
				matchIdx = i
			}
		}
	}
	if matchIdx < 0 {
		return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, name)
	}
	c := cols[matchIdx]
	segs := effectiveSegments(c)
	return &ir.ColumnRef{
		Index:      matchIdx,
		Name:       c.Name,
		Segments:   segs,
		RootQuoted: segsNeedsRootQuoted(segs, provider),
		Type:       c.Type,
		TypeName:   c.TypeName,
		EnumID:     c.EnumID,
	}, nil
}

// resolveCaseWith lowers a `case [ cond => value, ... ]` expression using resolveChild.
func (s *scope) resolveCaseWith(
	ex *ast.CaseExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	if len(ex.Branches) == 0 {
		return nil, fmt.Errorf("%w: case requires at least one branch", ErrInvalidArgument)
	}
	branches := make([]ir.CaseBranch, len(ex.Branches))
	for i, b := range ex.Branches {
		cond, err := resolveChild(b.Condition)
		if err != nil {
			return nil, err
		}
		val, err := resolveChild(b.Value)
		if err != nil {
			return nil, err
		}
		branches[i] = ir.CaseBranch{Condition: cond, Value: val}
	}
	typ, err := s.unifyCaseBranches(branches)
	if err != nil {
		return nil, err
	}
	return &ir.Case{Branches: branches, Type: typ}, nil
}

func (s *scope) unifyCaseBranches(branches []ir.CaseBranch) (ir.Type, error) {
	var (
		anchorType   ir.Type
		anchorName   string
		anchorEnumID int
	)
	for _, br := range branches {
		vt, vn, ve := exprTypeIdentity(br.Value)
		if vt == ir.TypeNull || vt == ir.TypeUnknown {
			continue
		}
		if !isCoercibleOperand(br.Value) || anchorType == ir.TypeUnknown {
			anchorType, anchorName, anchorEnumID = vt, vn, ve
			if !isCoercibleOperand(br.Value) {
				break
			}
		}
	}
	if anchorType == ir.TypeUnknown {
		if len(branches) > 0 {
			return exprType(branches[0].Value), nil
		}
		return ir.TypeUnknown, nil
	}
	for i := range branches {
		v := branches[i].Value
		if isCoercibleOperand(v) {
			c, ok, err := s.coerceOperandTo(v, anchorType, anchorName, anchorEnumID)
			if err != nil {
				return ir.TypeUnknown, err
			}
			if ok {
				branches[i].Value = c
				v = c
			}
		}
		vt, vn, ve := exprTypeIdentity(v)
		if !sameTypeFamily(vt, anchorType) {
			return ir.TypeUnknown, fmt.Errorf(
				"%w: case branch type %s mismatches %s",
				ErrTypeMismatch, vt, anchorType,
			)
		}
		if !sameTypeIdentity(vt, vn, ve, anchorType, anchorName, anchorEnumID, s.provider) {
			return ir.TypeUnknown, fmt.Errorf(
				"%w: case branch %s (%s) mismatches %s (%s)",
				ErrTypeMismatch, vt, vn, anchorType, anchorName,
			)
		}
	}
	return anchorType, nil
}

// resolveCompositeExpr lowers a composite expression containing aggregate or
// window leaves (provided by leafFn), applying PRQL's null normalization,
// type-identity coercions, and case branch unification uniformly.
func (s *scope) resolveCompositeExpr(
	e ast.Expr,
	leafFn func(ast.Expr) (ir.Expr, bool, error),
	fallbackFn func(ast.Expr) (ir.Expr, bool, error),
) (ir.Expr, bool, error) {
	if leaf, handled, err := leafFn(e); err != nil {
		return nil, false, err
	} else if handled {
		return leaf, true, nil
	}
	has := false
	subResolve := func(child ast.Expr) (ir.Expr, error) {
		r, childHas, err := s.resolveCompositeExpr(child, leafFn, fallbackFn)
		if err != nil {
			return nil, err
		}
		if childHas {
			has = true
		}
		return r, nil
	}

	var (
		out ir.Expr
		err error
	)
	switch ex := e.(type) {
	case *ast.BinaryExpr:
		out, err = s.resolveBinaryWith(ex, subResolve)
	case *ast.UnaryExpr:
		if ex.Op == token.TokenEq {
			return fallbackFn(e)
		}
		var inner ir.Expr
		inner, err = subResolve(ex.Expr)
		if err == nil {
			out = &ir.Unary{Op: ex.Op, Expr: inner, Type: unaryType(ex.Op, inner)}
		}
	case *ast.CaseExpr:
		out, err = s.resolveCaseWith(ex, subResolve)
	case *ast.CallExpr:
		out, err = s.resolveBuiltinCallWith(ex, subResolve)
	case *ast.FStringExpr:
		out, err = s.resolveInterpolatedStringWith(ex.Parts, subResolve)
	case *ast.ArrayExpr:
		out, err = s.resolveArrayWith(ex, subResolve)
	case *ast.TupleExpr:
		out, err = s.resolveTupleWith(ex, subResolve)
	case *ast.RangeExpr:
		out, err = s.resolveRangeWith(ex, subResolve)
	default:
		return fallbackFn(e)
	}
	if err != nil {
		return nil, false, err
	}
	return out, has, nil
}

// resolveRangeWith lowers a range literal `start..end` using resolveChild.
func (s *scope) resolveRangeWith(
	ex *ast.RangeExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
	r := &ir.Range{Type: ir.TypeRange}
	if ex.Start != nil {
		start, err := resolveChild(ex.Start)
		if err != nil {
			return nil, err
		}
		r.Start = start
	}
	if ex.End != nil {
		end, err := resolveChild(ex.End)
		if err != nil {
			return nil, err
		}
		r.End = end
	}
	return r, nil
}

// resolveBinaryWith resolves a binary expression using resolveChild, applying
// PRQL's null-as-value normalization and comparison coercions.
func (s *scope) resolveBinaryWith(
	ex *ast.BinaryExpr,
	resolveChild func(ast.Expr) (ir.Expr, error),
) (ir.Expr, error) {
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
			sub, err := resolveChild(operand)
			if err != nil {
				return nil, err
			}
			return &ir.IsNull{Expr: sub, Not: ex.Op == token.TokenNeq}, nil
		}
	}

	left, err := resolveChild(ex.Left)
	if err != nil {
		return nil, err
	}
	right, err := resolveChild(ex.Right)
	if err != nil {
		return nil, err
	}
	left, right, err = s.coerceComparison(ex.Op, left, right)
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

func isBuiltinPrefix(name string) bool {
	switch strings.ToLower(name) {
	case "date", "math", "prql", "std":
		return true
	default:
		return false
	}
}

func isDeclaredEnum(provider SchemaProvider, name string) bool {
	if provider == nil {
		return false
	}
	_, ok := provider.Enum(name)
	return ok
}

func segsNeedsRootQuoted(segs []string, provider SchemaProvider) bool {
	if len(segs) < 2 {
		return false
	}
	return isBuiltinPrefix(segs[0]) || isDeclaredEnum(provider, segs[0])
}

func pathNeedsRootQuoted(idents []ast.Ident, provider SchemaProvider) bool {
	if len(idents) < 2 {
		return false
	}
	root := idents[0]
	return root.Quoted || isBuiltinPrefix(root.Name) || isDeclaredEnum(provider, root.Name)
}

// resolveColumnIdents resolves discrete identifier segments against the scope.
func (s *scope) resolveColumnIdents(idents []ast.Ident) (ir.Expr, error) {
	if len(idents) == 0 {
		return nil, fmt.Errorf("%w: empty column path", ErrColumnNotFound)
	}
	segs := identsToStrings(idents)
	display := joinStrings(segs)
	rootQuoted := pathNeedsRootQuoted(idents, s.provider)

	if len(idents) == 1 && !idents[0].Quoted {
		switch strings.ToLower(idents[0].Name) {
		case "this":
			cols := s.thisCols
			if cols == nil {
				cols = s.columns
			}
			return rowRef("this", cols, 0), nil
		case "that":
			if s.thatCols == nil {
				return nil, fmt.Errorf(
					"%w: 'that' is only valid inside a join condition",
					ErrInvalidQualifier,
				)
			}
			return rowRef("that", s.thatCols, s.thatOffset), nil
		}
	}

	if len(idents) > 1 && !idents[0].Quoted {
		switch strings.ToLower(idents[0].Name) {
		case "this":
			cols := s.thisCols
			if cols == nil {
				cols = s.columns
			}
			res, err := resolveInColumnsSegments(cols, segs[1:], display, 0, false, s.provider)
			if err != nil {
				return nil, err
			}
			if cr, ok := res.(*ir.ColumnRef); ok {
				cr.Segments = append([]string{"this"}, cr.Segments...)
				cr.RootQuoted = false
			}
			return res, nil
		case "that":
			if s.thatCols == nil {
				return nil, fmt.Errorf(
					"%w: 'that' is only valid inside a join condition",
					ErrInvalidQualifier,
				)
			}
			res, err := resolveInColumnsSegments(s.thatCols, segs[1:], display, s.thatOffset, false, s.provider)
			if err != nil {
				return nil, err
			}
			if cr, ok := res.(*ir.ColumnRef); ok {
				cr.Segments = append([]string{"that"}, cr.Segments...)
				cr.RootQuoted = false
			}
			return res, nil
		case "excluded":
			if s.excludedCols == nil {
				return nil, fmt.Errorf(
					"%w: 'excluded' is only valid in an `on conflict … do update` assignment",
					ErrInvalidQualifier,
				)
			}
			subRootQuoted := pathNeedsRootQuoted(idents[1:], s.provider)
			ref, err := resolveInColumnsSegments(s.excludedCols, segs[1:], display, 0, subRootQuoted, s.provider)
			if err != nil {
				return nil, err
			}
			cr, ok := ref.(*ir.ColumnRef)
			if !ok {
				return nil, fmt.Errorf("%w: %q is not a column", ErrColumnNotFound, display)
			}
			return &ir.ExcludedRef{
				Index:      cr.Index,
				Path:       cr.Path,
				Name:       cr.Name,
				Segments:   cr.Segments,
				RootQuoted: cr.RootQuoted,
				Type:       cr.Type,
				TypeName:   cr.TypeName,
				EnumID:     cr.EnumID,
			}, nil
		}
	}

	if s.source != "" && len(idents) > 1 && strings.EqualFold(idents[0].Name, s.source) {
		srcCols := s.sourceCols
		if len(srcCols) == 0 {
			srcCols = s.columns
		}
		if res, err := resolveInColumnsSegments(srcCols, segs[1:], display, 0, rootQuoted, s.provider); err == nil {
			if cr, ok := res.(*ir.ColumnRef); ok {
				cr.Segments = segs
			}
			return res, nil
		} else if !errors.Is(err, ErrColumnNotFound) {
			return nil, err
		}
	}

	return resolveInColumnsSegments(s.columns, segs, display, 0, rootQuoted, s.provider)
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
	ref, found, err := resolveEnumMemberByName(s.provider, parent.Name, ex.Field)
	if !found {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return ref, true, nil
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

func effectiveSegments(col ir.Column) []string {
	if len(col.Segments) > 0 {
		return col.Segments
	}
	if col.Name == "" {
		return nil
	}
	return []string{col.Name}
}

func segmentsEqualFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func lookupColumnSegments(cols []ir.Column, segs []string) (int, ir.Column, error) {
	idx := -1
	var col ir.Column
	for i, c := range cols {
		cSegs := effectiveSegments(c)
		if segmentsEqualFold(cSegs, segs) {
			if idx != -1 {
				return -1, ir.Column{}, fmt.Errorf("%w: %q", ErrAmbiguousColumn, joinStrings(segs))
			}
			idx = i
			col = c
		}
	}
	return idx, col, nil
}

// resolveInColumnsSegments resolves discrete path segments against cols,
// trying the longest segment prefix matching a column first and then walking the
// remaining segments as composite fields.
func resolveInColumnsSegments(
	cols []ir.Column,
	segs []string,
	display string,
	base int,
	rootQuoted bool,
	provider SchemaProvider,
) (ir.Expr, error) {
	for end := len(segs); end > 0; end-- {
		idx, col, err := lookupColumnSegments(cols, segs[:end])
		if err != nil {
			return nil, err
		}
		if idx < 0 {
			continue
		}
		if end == len(segs) {
			enumID := col.EnumID
			if col.Type == ir.TypeEnum && enumID == 0 && col.TypeName != "" && provider != nil {
				if et, ok := provider.Enum(col.TypeName); ok {
					enumID = et.ID
				}
			}
			return &ir.ColumnRef{
				Index:      base + idx,
				Name:       display,
				Segments:   segs,
				RootQuoted: rootQuoted,
				Type:       col.Type,
				TypeName:   col.TypeName,
				EnumID:     enumID,
			}, nil
		}
		if len(col.Fields) == 0 && col.TypeName != "" && provider != nil {
			if fields, ok := provider.Composite(col.TypeName); ok {
				col.Fields = fields
			}
		}
		if len(col.Fields) == 0 {
			return nil, fmt.Errorf("%w: %q in column %q", errScalarFieldAccess, segs[end], col.Name)
		}
		fieldPath, leaf, err := walkFieldPathSegments(col, segs[end:], provider)
		if err != nil {
			return nil, err
		}
		enumID := leaf.EnumID
		if leaf.Type == ir.TypeEnum && enumID == 0 && leaf.TypeName != "" && provider != nil {
			if et, ok := provider.Enum(leaf.TypeName); ok {
				enumID = et.ID
			}
		}
		return &ir.ColumnRef{
			Index:      base + idx,
			Path:       fieldPath,
			Name:       display,
			Segments:   segs,
			RootQuoted: rootQuoted,
			Type:       leaf.Type,
			TypeName:   leaf.TypeName,
			EnumID:     enumID,
		}, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrColumnNotFound, display)
}

// walkFieldPathSegments resolves composite field segments against col.Fields.
func walkFieldPathSegments(col ir.Column, rest []string, provider SchemaProvider) ([]int, ir.Column, error) {
	fieldPath := make([]int, 0, len(rest))
	for _, seg := range rest {
		if len(col.Fields) == 0 && col.TypeName != "" && provider != nil {
			if fields, ok := provider.Composite(col.TypeName); ok {
				col.Fields = fields
			}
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
