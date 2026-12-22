package sema

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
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
// inline before transform classification.
func (s *scope) expandUserFuncsAST(e syntax.Expr) (syntax.Expr, error) {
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

func rewriteASTChildrenWithWeight(
	e syntax.Expr,
	budget *int,
	fn func(syntax.Expr, *int) (syntax.Expr, int, error),
) (syntax.Expr, int, error) {
	switch ex := e.(type) {
	case *syntax.CallExpr:
		changed := false
		totalW := 1
		args := make([]syntax.CallArg, len(ex.Args))
		for i, a := range ex.Args {
			v, w, err := fn(a.Value, budget)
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
	case *syntax.FieldAccessExpr:
		p, w, err := fn(ex.Parent, budget)
		if err != nil {
			return nil, 0, err
		}
		if p == ex.Parent {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Parent = p
		return &cp, 1 + w, nil
	case *syntax.UnaryExpr:
		sub, w, err := fn(ex.Expr, budget)
		if err != nil {
			return nil, 0, err
		}
		if sub == ex.Expr {
			return ex, 1 + w, nil
		}
		cp := *ex
		cp.Expr = sub
		return &cp, 1 + w, nil
	case *syntax.BinaryExpr:
		l, lw, err := fn(ex.Left, budget)
		if err != nil {
			return nil, 0, err
		}
		r, rw, err := fn(ex.Right, budget)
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
	case *syntax.RangeExpr:
		st, sw, err := fn(ex.Start, budget)
		if err != nil {
			return nil, 0, err
		}
		en, ew, err := fn(ex.End, budget)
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
	case *syntax.CaseExpr:
		changed := false
		totalW := 1
		branches := make([]syntax.CaseBranch, len(ex.Branches))
		for i, br := range ex.Branches {
			c, cw, err := fn(br.Condition, budget)
			if err != nil {
				return nil, 0, err
			}
			v, vw, err := fn(br.Value, budget)
			if err != nil {
				return nil, 0, err
			}
			totalW += cw + vw
			if c != br.Condition || v != br.Value {
				changed = true
			}
			branches[i] = syntax.CaseBranch{Condition: c, Value: v}
		}
		if !changed {
			return ex, totalW, nil
		}
		cp := *ex
		cp.Branches = branches
		return &cp, totalW, nil
	case *syntax.TupleExpr:
		changed := false
		totalW := 1
		fields := make([]syntax.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			v, w, err := fn(f.Value, budget)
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
	case *syntax.ArrayExpr:
		changed := false
		totalW := 1
		items := make([]syntax.Expr, len(ex.Items))
		for i, it := range ex.Items {
			v, w, err := fn(it, budget)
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
	case *syntax.FStringExpr:
		changed := false
		totalW := 1
		parts := make([]syntax.FStringPart, len(ex.Parts))
		for i, p := range ex.Parts {
			if p.Expr != nil {
				v, w, err := fn(p.Expr, budget)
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
	default:
		return e, 1, nil
	}
}

func (s *scope) expandUserFuncsASTWithWeight(e syntax.Expr, budget *int) (syntax.Expr, int, error) {
	if e == nil {
		return nil, 0, nil
	}
	if err := chargeBudget(budget, 1); err != nil {
		return nil, 0, err
	}
	switch ex := e.(type) {
	case *syntax.CallExpr:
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
				subst := make(map[string]syntax.Expr, len(uf.params))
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
		return rewriteASTChildrenWithWeight(ex, budget, s.expandUserFuncsASTWithWeight)

	case *syntax.FuncExpr:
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

	case *syntax.IdentExpr:
		if !ex.Quoted && s.env != nil && !s.isShadowedFunc(ex.Name) {
			if _, isParam := s.params[ex.Name]; isParam {
				return e, 1, nil
			}
			idx, _, err := lookupColumnSegments(s.columns, []string{ex.Name})
			if err != nil {
				return nil, 0, err
			}
			if idx < 0 {
				if _, isScalar := s.env.scalar(ex.Name); isScalar {
					return e, 1, nil
				}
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
		return rewriteASTChildrenWithWeight(e, budget, s.expandUserFuncsASTWithWeight)
	}
}

func substituteParamsASTWithWeight(
	e syntax.Expr,
	subst map[string]syntax.Expr,
	weights map[string]int,
	budget *int,
) (syntax.Expr, int, error) {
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
	case *syntax.IdentExpr:
		if rep, ok := subst[ex.Name]; ok {
			w := max(weights[ex.Name], 1)
			if err := chargeBudget(budget, w-1); err != nil {
				return nil, 0, err
			}
			return rep, w, nil
		}
		return ex, 1, nil
	case *syntax.FuncExpr:
		filtered := make(map[string]syntax.Expr, len(subst))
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
		return rewriteASTChildrenWithWeight(e, budget, func(sub syntax.Expr, b *int) (syntax.Expr, int, error) {
			return substituteParamsASTWithWeight(sub, subst, weights, b)
		})
	}
}

func chargeIRExpr(e ir.Expr, budget *int) error {
	if budget == nil {
		return nil
	}
	var err error
	ir.WalkExpr(e, func(ir.Expr) bool {
		err = chargeBudget(budget, 1)
		return err == nil
	})
	return err
}

// chargeSyntaxBody debits budget by the AST nodes introduced directly by e,
// skipping references whose expansion is charged separately (parameters,
// unshadowed bound scalars, and inlined user-function wrappers).
func (s *scope) chargeSyntaxBody(e syntax.Expr, budget *int) error {
	if e == nil || budget == nil {
		return nil
	}
	switch ex := e.(type) {
	case *syntax.IdentExpr:
		if _, ok := s.params[ex.Name]; ok {
			return nil
		}
		if !ex.Quoted && s.env != nil {
			if idx, _, err := lookupColumnSegments(s.columns, []string{ex.Name}); err == nil && idx < 0 {
				if _, ok := s.env.scalar(ex.Name); ok {
					return nil
				}
				if uf, ok := s.env.lookupUserFunc(ex.Name); ok && len(uf.params) == 0 && !s.isShadowedFunc(ex.Name) {
					return nil
				}
			}
		}
		return chargeBudget(budget, 1)
	case *syntax.CallExpr:
		inlined := s.env != nil && !s.isShadowedFunc(ex.Func)
		if inlined {
			_, inlined = s.env.lookupUserFunc(ex.Func)
		}
		if !inlined {
			if err := chargeBudget(budget, 1); err != nil {
				return err
			}
		}
		for _, a := range ex.Args {
			if err := s.chargeSyntaxBody(a.Value, budget); err != nil {
				return err
			}
		}
		return nil
	case *syntax.FieldAccessExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		return s.chargeSyntaxBody(ex.Parent, budget)
	case *syntax.UnaryExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		return s.chargeSyntaxBody(ex.Expr, budget)
	case *syntax.BinaryExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		if err := s.chargeSyntaxBody(ex.Left, budget); err != nil {
			return err
		}
		return s.chargeSyntaxBody(ex.Right, budget)
	case *syntax.RangeExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		if err := s.chargeSyntaxBody(ex.Start, budget); err != nil {
			return err
		}
		return s.chargeSyntaxBody(ex.End, budget)
	case *syntax.CaseExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		for _, br := range ex.Branches {
			if err := s.chargeSyntaxBody(br.Condition, budget); err != nil {
				return err
			}
			if err := s.chargeSyntaxBody(br.Value, budget); err != nil {
				return err
			}
		}
		return nil
	case *syntax.TupleExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		for _, f := range ex.Fields {
			if err := s.chargeSyntaxBody(f.Value, budget); err != nil {
				return err
			}
		}
		return nil
	case *syntax.ArrayExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		for _, it := range ex.Items {
			if err := s.chargeSyntaxBody(it, budget); err != nil {
				return err
			}
		}
		return nil
	case *syntax.FStringExpr:
		if err := chargeBudget(budget, 1); err != nil {
			return err
		}
		for _, p := range ex.Parts {
			if p.Expr != nil {
				if err := s.chargeSyntaxBody(p.Expr, budget); err != nil {
					return err
				}
			} else if err := chargeBudget(budget, 1); err != nil {
				return err
			}
		}
		return nil
	default:
		return chargeBudget(budget, 1)
	}
}

// inlineFunc resolves a call to a user-defined function by substituting its
// arguments for its parameters and resolving the body in the caller's scope.
// The body is resolved in a child scope that keeps the caller's columns (late
// binding) and adds the parameter bindings, so a parameter shadows a column of
// the same name.
func (s *scope) inlineFunc(name string, uf *userFunc, call *syntax.CallExpr) (ir.Expr, error) {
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

	params := make(map[string]ir.Expr, len(uf.params))
	for i, p := range uf.params {
		params[p] = args[i]
	}

	budget := s.scalarBudget
	if budget == nil {
		b := MaxExpandedASTNodes
		budget = &b
	}
	child := *s
	child.params = params
	child.scalarBudget = budget
	child.paramUsed = make(map[string]bool, len(uf.params))
	child.activeFuncs = append(append([]string(nil), s.activeFuncs...), name)
	// Charge the body's own AST nodes before resolving; argument, scalar, and
	// nested-call expansions charge scalarBudget separately (and repeated
	// parameter uses charge inside resolveExpr).
	if err := child.chargeSyntaxBody(uf.body, budget); err != nil {
		return nil, err
	}
	return child.resolveExpr(uf.body)
}
