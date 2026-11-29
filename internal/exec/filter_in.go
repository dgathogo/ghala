package exec

import (
	"slices"

	"github.com/dgathogo/zenithdb/internal/prql"
)

type compiledInKind uint8

const (
	compiledInNone compiledInKind = iota
	compiledInStrings
	compiledInInt64s
)

type compiledInPredicate struct {
	colIdx  int
	kind    compiledInKind
	strList []string
	strSet  map[string]struct{}
	intList []int64
	intSet  map[int64]struct{}
}

func isStaticInItemExpr(e prql.Expr) bool {
	switch n := e.(type) {
	case *prql.Literal, *prql.Param, *prql.EnumRef:
		return true
	case *prql.Unary:
		return isStaticInItemExpr(n.Expr)
	case *prql.Binary:
		return isStaticInItemExpr(n.Left) && isStaticInItemExpr(n.Right)
	default:
		return false
	}
}

func compileInPredicate(pred prql.Expr, params []any) *compiledInPredicate {
	call, ok := pred.(*prql.Call)
	if !ok || call.Func != "std.in" || len(call.Args) != 2 {
		return nil
	}
	ref, ok := call.Args[1].Value.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 || ref.Index < 0 {
		return nil
	}
	arr, ok := call.Args[0].Value.(*prql.Array)
	if !ok {
		return nil
	}

	evalCtx := EvalContext{Params: params}
	const listCap = 8

	var kind compiledInKind
	var strs []string
	var ints []int64

	for _, item := range arr.Items {
		if !isStaticInItemExpr(item) {
			return nil
		}
		val, err := Eval(item, &evalCtx)
		if err != nil {
			return nil
		}
		if isNullValue(val) {
			continue
		}
		switch v := val.(type) {
		case string:
			if kind == compiledInNone {
				kind = compiledInStrings
			} else if kind != compiledInStrings {
				return nil
			}
			strs = append(strs, v)
		case int64:
			if kind == compiledInNone {
				kind = compiledInInt64s
			} else if kind != compiledInInt64s {
				return nil
			}
			ints = append(ints, v)
		default:
			return nil
		}
	}

	if kind == compiledInNone {
		// All items were null or the array was empty: nothing can match.
		return &compiledInPredicate{
			colIdx: ref.Index,
			kind:   compiledInStrings,
		}
	}
	if kind == compiledInStrings {
		p := &compiledInPredicate{colIdx: ref.Index, kind: compiledInStrings}
		if len(strs) <= listCap {
			p.strList = strs
		} else {
			p.strSet = make(map[string]struct{}, len(strs))
			for _, s := range strs {
				p.strSet[s] = struct{}{}
			}
		}
		return p
	}
	p := &compiledInPredicate{colIdx: ref.Index, kind: compiledInInt64s}
	if len(ints) <= listCap {
		p.intList = ints
	} else {
		p.intSet = make(map[int64]struct{}, len(ints))
		for _, n := range ints {
			p.intSet[n] = struct{}{}
		}
	}
	return p
}

func (p *compiledInPredicate) match(tuple *Tuple) (matched, handled bool) {
	if tuple == nil || p.colIdx >= len(tuple.Values) {
		return false, false
	}
	v := tuple.Values[p.colIdx]
	if isNullValue(v) {
		return false, true
	}
	switch p.kind {
	case compiledInStrings:
		s, ok := v.(string)
		if !ok {
			return false, true
		}
		if len(p.strList) > 0 {
			return slices.Contains(p.strList, s), true
		}
		if len(p.strSet) > 0 {
			_, hit := p.strSet[s]
			return hit, true
		}
		return false, true

	case compiledInInt64s:
		n, ok := v.(int64)
		if !ok {
			return false, false
		}
		if len(p.intList) > 0 {
			return slices.Contains(p.intList, n), true
		}
		if len(p.intSet) > 0 {
			_, hit := p.intSet[n]
			return hit, true
		}
		return false, true
	}
	return false, false
}
