package plan

import (
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	secondsPerDay       = 86_400
	nanosPerSecond      = 1_000_000_000
	nanosPerMicrosecond = 1_000
	nanosPerMillisecond = 1_000_000
	nanosPerMinute      = 60 * nanosPerSecond
	nanosPerHour        = 3600 * nanosPerSecond
	maxExprWalkDepth    = 256
)

var (
	dateOnlyLayout   = "2006-01-02"
	timeOfDayLayouts = []string{"15:04:05.999999999", "15:04:05", "15:04"}
	timestampLayouts = []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
)

var stdBinaryOpMap = map[string]token.Type{
	"std.add":          token.TokenPlus,
	"std.sub":          token.TokenMinus,
	"std.mul":          token.TokenStar,
	"std.div_i":        token.TokenIntDiv,
	"std.div_f":        token.TokenSlash,
	"std.mod":          token.TokenPercent,
	"std.eq":           token.TokenEq,
	"std.ne":           token.TokenNeq,
	"std.gt":           token.TokenGt,
	"std.lt":           token.TokenLt,
	"std.gte":          token.TokenGte,
	"std.lte":          token.TokenLte,
	"std.and":          token.TokenAnd,
	"std.or":           token.TokenOr,
	"std.regex_search": token.TokenRegex,
}

// walkExpr visits e and its children in pre-order; returning false from fn stops the walk early.
func walkExpr(e prql.Expr, fn func(prql.Expr) bool) bool {
	if e == nil {
		return true
	}
	if !fn(e) {
		return false
	}
	switch ex := e.(type) {
	case *prql.Unary:
		return walkExpr(ex.Expr, fn)
	case *prql.IsNull:
		return walkExpr(ex.Expr, fn)
	case *prql.Binary:
		return walkExpr(ex.Left, fn) && walkExpr(ex.Right, fn)
	case *prql.Call:
		for _, a := range ex.Args {
			if !walkExpr(a.Value, fn) {
				return false
			}
		}
	case *prql.FString:
		for _, p := range ex.Parts {
			if !walkExpr(p.Expr, fn) {
				return false
			}
		}
	case *prql.Array:
		for _, it := range ex.Items {
			if !walkExpr(it, fn) {
				return false
			}
		}
	case *prql.Tuple:
		for _, f := range ex.Fields {
			if !walkExpr(f.Value, fn) {
				return false
			}
		}
	case *prql.Range:
		return walkExpr(ex.Start, fn) && walkExpr(ex.End, fn)
	case *prql.Case:
		for _, br := range ex.Branches {
			if !walkExpr(br.Condition, fn) || !walkExpr(br.Value, fn) {
				return false
			}
		}
	}
	return true
}

func collectExprColRefs(e prql.Expr, used []bool) {
	walkExpr(e, func(node prql.Expr) bool {
		switch ex := node.(type) {
		case *prql.ColumnRef:
			if ex.Index >= 0 && ex.Index < len(used) {
				used[ex.Index] = true
			}
		case *prql.RowRef:
			for i := range ex.Names {
				idx := ex.Offset + i
				if idx >= 0 && idx < len(used) {
					used[idx] = true
				}
			}
		}
		return true
	})
}

func exprHasColumnOrParam(e prql.Expr) bool {
	found := false
	walkExpr(e, func(node prql.Expr) bool {
		switch node.(type) {
		case *prql.ColumnRef, *prql.ExcludedRef, *prql.RowRef, *prql.Param:
			found = true
			return false
		}
		return true
	})
	return found
}

// mapExprChildren applies fn to every direct child expression of e, returning e
// unchanged when no child pointer changes.
func mapExprChildren(e prql.Expr, fn func(prql.Expr) (prql.Expr, error)) (prql.Expr, error) {
	switch ex := e.(type) {
	case *prql.Unary:
		sub, err := fn(ex.Expr)
		if err != nil || sub == ex.Expr {
			return ex, err
		}
		cp := *ex
		cp.Expr = sub
		return &cp, nil
	case *prql.IsNull:
		sub, err := fn(ex.Expr)
		if err != nil || sub == ex.Expr {
			return ex, err
		}
		cp := *ex
		cp.Expr = sub
		return &cp, nil
	case *prql.Binary:
		l, err := fn(ex.Left)
		if err != nil {
			return nil, err
		}
		r, err := fn(ex.Right)
		if err != nil {
			return nil, err
		}
		if l == ex.Left && r == ex.Right {
			return ex, nil
		}
		cp := *ex
		cp.Left, cp.Right = l, r
		return &cp, nil
	case *prql.Call:
		changed := false
		args := make([]prql.CallArg, len(ex.Args))
		for i, a := range ex.Args {
			v, err := fn(a.Value)
			if err != nil {
				return nil, err
			}
			if v != a.Value {
				changed = true
			}
			a.Value = v
			args[i] = a
		}
		if !changed {
			return ex, nil
		}
		cp := *ex
		cp.Args = args
		return &cp, nil
	case *prql.FString:
		changed := false
		parts := make([]prql.FStringPart, len(ex.Parts))
		for i, p := range ex.Parts {
			v, err := fn(p.Expr)
			if err != nil {
				return nil, err
			}
			if v != p.Expr {
				changed = true
			}
			p.Expr = v
			parts[i] = p
		}
		if !changed {
			return ex, nil
		}
		cp := *ex
		cp.Parts = parts
		return &cp, nil
	case *prql.Array:
		changed := false
		items := make([]prql.Expr, len(ex.Items))
		for i, it := range ex.Items {
			v, err := fn(it)
			if err != nil {
				return nil, err
			}
			if v != it {
				changed = true
			}
			items[i] = v
		}
		if !changed {
			return ex, nil
		}
		cp := *ex
		cp.Items = items
		return &cp, nil
	case *prql.Tuple:
		changed := false
		fields := make([]prql.TupleField, len(ex.Fields))
		for i, f := range ex.Fields {
			v, err := fn(f.Value)
			if err != nil {
				return nil, err
			}
			if v != f.Value {
				changed = true
			}
			f.Value = v
			fields[i] = f
		}
		if !changed {
			return ex, nil
		}
		cp := *ex
		cp.Fields = fields
		return &cp, nil
	case *prql.Range:
		s, err := fn(ex.Start)
		if err != nil {
			return nil, err
		}
		en, err := fn(ex.End)
		if err != nil {
			return nil, err
		}
		if s == ex.Start && en == ex.End {
			return ex, nil
		}
		cp := *ex
		cp.Start, cp.End = s, en
		return &cp, nil
	case *prql.Case:
		changed := false
		branches := make([]prql.CaseBranch, len(ex.Branches))
		for i, br := range ex.Branches {
			c, err := fn(br.Condition)
			if err != nil {
				return nil, err
			}
			v, err := fn(br.Value)
			if err != nil {
				return nil, err
			}
			if c != br.Condition || v != br.Value {
				changed = true
			}
			branches[i] = prql.CaseBranch{Condition: c, Value: v}
		}
		if !changed {
			return ex, nil
		}
		cp := *ex
		cp.Branches = branches
		return &cp, nil
	default:
		return e, nil
	}
}

func remapExprCols(e prql.Expr, colMap []int) prql.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *prql.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(colMap) || colMap[ex.Index] < 0 || colMap[ex.Index] == ex.Index {
			return ex
		}
		cp := *ex
		cp.Index = colMap[ex.Index]
		return &cp
	case *prql.RowRef:
		if len(ex.Names) == 0 || ex.Offset < 0 || ex.Offset >= len(colMap) {
			return ex
		}
		newOff := colMap[ex.Offset]
		if newOff < 0 || newOff == ex.Offset {
			return ex
		}
		cp := *ex
		cp.Offset = newOff
		return &cp
	default:
		out, _ := mapExprChildren(e, func(ch prql.Expr) (prql.Expr, error) {
			return remapExprCols(ch, colMap), nil
		})
		return out
	}
}

// rewriteExprThroughProject rewrites e (evaluated over a Project's output) into an
// expression over Project's input iff every referenced output column maps cleanly
// to a pass-through ColumnRef in projExprs.
func rewriteExprThroughProject(e prql.Expr, projExprs []prql.Expr) (prql.Expr, bool) {
	if e == nil {
		return nil, true
	}
	switch ex := e.(type) {
	case *prql.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(projExprs) {
			return nil, false
		}
		target, ok := projExprs[ex.Index].(*prql.ColumnRef)
		if !ok {
			return nil, false
		}
		cp := *ex
		cp.Index = target.Index
		if len(target.Path) > 0 {
			combined := make([]int, 0, len(target.Path)+len(ex.Path))
			combined = append(combined, target.Path...)
			combined = append(combined, ex.Path...)
			cp.Path = combined
		}
		return &cp, true
	case *prql.RowRef, *prql.ExcludedRef:
		return nil, false
	case *prql.Literal, *prql.BlobLit, *prql.EnumRef, *prql.Param:
		return e, true
	default:
		okAll := true
		out, _ := mapExprChildren(e, func(ch prql.Expr) (prql.Expr, error) {
			r, ok := rewriteExprThroughProject(ch, projExprs)
			if !ok {
				okAll = false
				return ch, nil
			}
			return r, nil
		})
		if !okAll {
			return nil, false
		}
		return out, true
	}
}

func splitConjuncts(e prql.Expr) []prql.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *prql.Binary:
		if ex.Op == token.TokenAnd {
			out := splitConjuncts(ex.Left)
			return append(out, splitConjuncts(ex.Right)...)
		}
	case *prql.Call:
		if ex.Func == "std.and" && len(ex.Args) == 2 {
			out := splitConjuncts(ex.Args[0].Value)
			return append(out, splitConjuncts(ex.Args[1].Value)...)
		}
	}
	return []prql.Expr{e}
}

func splitDisjuncts(e prql.Expr) []prql.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *prql.Binary:
		if ex.Op == token.TokenOr {
			out := splitDisjuncts(ex.Left)
			return append(out, splitDisjuncts(ex.Right)...)
		}
	case *prql.Call:
		if ex.Func == "std.or" && len(ex.Args) == 2 {
			out := splitDisjuncts(ex.Args[0].Value)
			return append(out, splitDisjuncts(ex.Args[1].Value)...)
		}
	}
	return []prql.Expr{e}
}

func normalizeExprOpNode(e prql.Expr) prql.Expr {
	switch ex := e.(type) {
	case *prql.Call:
		if tok, ok := stdBinaryOpMap[ex.Func]; ok && len(ex.Args) == 2 {
			return &prql.Binary{Op: tok, Left: ex.Args[0].Value, Right: ex.Args[1].Value, Type: ex.Type}
		}
		if ex.Func == "std.neg" && len(ex.Args) == 1 {
			return &prql.Unary{Op: token.TokenMinus, Expr: ex.Args[0].Value, Type: ex.Type}
		}
		if ex.Func == "std.not" && len(ex.Args) == 1 {
			return &prql.Unary{Op: token.TokenNot, Expr: ex.Args[0].Value, Type: ex.Type}
		}
	}
	return e
}

func exprEqual(a, b prql.Expr) bool {
	return exprEqualDepth(a, b, 0)
}

func exprEqualDepth(a, b prql.Expr, depth int) bool {
	if depth > maxExprWalkDepth {
		return false
	}
	if a == nil || b == nil {
		return a == b
	}
	a = normalizeExprOpNode(a)
	b = normalizeExprOpNode(b)

	switch ax := a.(type) {
	case *prql.ColumnRef:
		bx, ok := b.(*prql.ColumnRef)
		return ok && ax.Index == bx.Index && slices.Equal(ax.Path, bx.Path)
	case *prql.Literal:
		bx, ok := b.(*prql.Literal)
		if !ok {
			return false
		}
		av, errA := literalToRecordValue(ax)
		bv, errB := literalToRecordValue(bx)
		if errA != nil || errB != nil {
			return ax.Type == bx.Type && fmt.Sprint(ax.Value) == fmt.Sprint(bx.Value)
		}
		if av.IsNull() || bv.IsNull() {
			return av.IsNull() && bv.IsNull()
		}
		if av.Type() != bv.Type() {
			return false
		}
		c, err := valcmp.CompareOrder(av, bv, valcmp.OrderOptions{})
		return err == nil && c == 0
	case *prql.BlobLit:
		bx, ok := b.(*prql.BlobLit)
		return ok && slices.Equal(ax.Data, bx.Data)
	case *prql.EnumRef:
		bx, ok := b.(*prql.EnumRef)
		return ok && ax.EnumID == bx.EnumID && ax.Value == bx.Value
	case *prql.Param:
		bx, ok := b.(*prql.Param)
		if !ok {
			return false
		}
		if ax.Index > 0 || bx.Index > 0 {
			return ax.Index == bx.Index
		}
		return ax.Name == bx.Name
	case *prql.Unary:
		bx, ok := b.(*prql.Unary)
		return ok && ax.Op == bx.Op && exprEqualDepth(ax.Expr, bx.Expr, depth+1)
	case *prql.IsNull:
		bx, ok := b.(*prql.IsNull)
		return ok && ax.Not == bx.Not && exprEqualDepth(ax.Expr, bx.Expr, depth+1)
	case *prql.Binary:
		bx, ok := b.(*prql.Binary)
		return ok && ax.Op == bx.Op &&
			exprEqualDepth(ax.Left, bx.Left, depth+1) &&
			exprEqualDepth(ax.Right, bx.Right, depth+1)
	case *prql.Call:
		bx, ok := b.(*prql.Call)
		if !ok || ax.Func != bx.Func || len(ax.Args) != len(bx.Args) {
			return false
		}
		for i := range ax.Args {
			if !strings.EqualFold(ax.Args[i].Name, bx.Args[i].Name) ||
				!exprEqualDepth(ax.Args[i].Value, bx.Args[i].Value, depth+1) {
				return false
			}
		}
		return true
	case *prql.FString:
		bx, ok := b.(*prql.FString)
		if !ok || len(ax.Parts) != len(bx.Parts) {
			return false
		}
		for i := range ax.Parts {
			if ax.Parts[i].Text != bx.Parts[i].Text ||
				!exprEqualDepth(ax.Parts[i].Expr, bx.Parts[i].Expr, depth+1) {
				return false
			}
		}
		return true
	case *prql.Array:
		bx, ok := b.(*prql.Array)
		if !ok || len(ax.Items) != len(bx.Items) {
			return false
		}
		for i := range ax.Items {
			if !exprEqualDepth(ax.Items[i], bx.Items[i], depth+1) {
				return false
			}
		}
		return true
	case *prql.Tuple:
		bx, ok := b.(*prql.Tuple)
		if !ok || len(ax.Fields) != len(bx.Fields) {
			return false
		}
		for i := range ax.Fields {
			if !strings.EqualFold(ax.Fields[i].Name, bx.Fields[i].Name) ||
				!exprEqualDepth(ax.Fields[i].Value, bx.Fields[i].Value, depth+1) {
				return false
			}
		}
		return true
	case *prql.Range:
		bx, ok := b.(*prql.Range)
		return ok && exprEqualDepth(ax.Start, bx.Start, depth+1) && exprEqualDepth(ax.End, bx.End, depth+1)
	case *prql.Case:
		bx, ok := b.(*prql.Case)
		if !ok || len(ax.Branches) != len(bx.Branches) {
			return false
		}
		for i := range ax.Branches {
			if !exprEqualDepth(ax.Branches[i].Condition, bx.Branches[i].Condition, depth+1) ||
				!exprEqualDepth(ax.Branches[i].Value, bx.Branches[i].Value, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func joinConjuncts(preds []prql.Expr) prql.Expr {
	if len(preds) == 0 {
		return nil
	}
	acc := preds[0]
	for _, p := range preds[1:] {
		acc = &prql.Binary{
			Op:    token.TokenAnd,
			Left:  acc,
			Right: p,
			Type:  prql.TypeBool,
		}
	}
	return acc
}

func foldExpr(e prql.Expr, folder ConstantFolder, depth int) (prql.Expr, error) {
	if e == nil || depth > maxExprWalkDepth {
		return e, nil
	}
	if folder != nil && !exprHasColumnOrParam(e) {
		val, ok, err := folder.FoldConst(e)
		if err == nil && ok {
			if folded, convOK := recordValueToExpr(val, e); convOK {
				return folded, nil
			}
		}
	}

	mapped, err := mapExprChildren(e, func(ch prql.Expr) (prql.Expr, error) {
		return foldExpr(ch, folder, depth+1)
	})
	if err != nil {
		return nil, err
	}

	switch ex := mapped.(type) {
	case *prql.IsNull:
		if lit, ok := ex.Expr.(*prql.Literal); ok {
			isNull := lit.Type == prql.TypeNull || lit.Value == nil
			if ex.Not {
				return &prql.Literal{Value: !isNull, Type: prql.TypeBool}, nil
			}
			return &prql.Literal{Value: isNull, Type: prql.TypeBool}, nil
		}
		if _, ok := ex.Expr.(*prql.BlobLit); ok {
			return &prql.Literal{Value: ex.Not, Type: prql.TypeBool}, nil
		}
		if _, ok := ex.Expr.(*prql.EnumRef); ok {
			return &prql.Literal{Value: ex.Not, Type: prql.TypeBool}, nil
		}
	case *prql.Binary:
		switch ex.Op {
		case token.TokenAnd:
			if simplified, ok := simplifyAndExpr(ex.Left, ex.Right); ok {
				return simplified, nil
			}
		case token.TokenOr:
			if simplified, ok := simplifyOrExpr(ex.Left, ex.Right); ok {
				return simplified, nil
			}
		}
	}
	return mapped, nil
}

func simplifyAndExpr(l, r prql.Expr) (prql.Expr, bool) {
	lb, lKnown, lNull := evalBoolConst(l)
	rb, rKnown, rNull := evalBoolConst(r)
	if lKnown && !lb {
		return &prql.Literal{Value: false, Type: prql.TypeBool}, true
	}
	if lKnown && lb {
		return r, true
	}
	if rKnown && rb {
		return l, true
	}
	if rKnown && !rb && (lKnown || lNull) {
		return &prql.Literal{Value: false, Type: prql.TypeBool}, true
	}
	if lNull && rNull {
		return &prql.Literal{Value: nil, Type: prql.TypeNull}, true
	}
	return nil, false
}

func simplifyOrExpr(l, r prql.Expr) (prql.Expr, bool) {
	lb, lKnown, lNull := evalBoolConst(l)
	rb, rKnown, _ := evalBoolConst(r)
	if lKnown && lb {
		return &prql.Literal{Value: true, Type: prql.TypeBool}, true
	}
	if lKnown && !lb {
		return r, true
	}
	if rKnown && !rb {
		return l, true
	}
	if rKnown && rb && (lKnown || lNull) {
		return &prql.Literal{Value: true, Type: prql.TypeBool}, true
	}
	return nil, false
}

func evalBoolConst(e prql.Expr) (val, isBool, isNull bool) {
	switch ex := e.(type) {
	case *prql.Literal:
		if ex.Type == prql.TypeNull || ex.Value == nil {
			return false, false, true
		}
		if ex.Type == prql.TypeBool {
			if b, ok := ex.Value.(bool); ok {
				return b, true, false
			}
		}
	case *prql.Unary:
		if ex.Op == token.TokenNot {
			subVal, subBool, subNull := evalBoolConst(ex.Expr)
			if subNull {
				return false, false, true
			}
			if subBool {
				return !subVal, true, false
			}
		}
	}
	return false, false, false
}

func recordValueToExpr(v record.Value, orig prql.Expr) (prql.Expr, bool) {
	if v.IsNull() {
		return &prql.Literal{Type: prql.TypeNull, Value: nil}, true
	}
	switch v.Type() {
	case record.TypeBool:
		return &prql.Literal{Type: prql.TypeBool, Value: v.Bool()}, true
	case record.TypeInt:
		return &prql.Literal{Type: prql.TypeInt, Value: v.Int64()}, true
	case record.TypeFloat:
		f := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return &prql.Literal{Type: prql.TypeFloat, Value: f}, true
	case record.TypeText:
		return &prql.Literal{Type: prql.TypeText, Value: v.Text()}, true
	case record.TypeBlob:
		data := v.Bytes()
		return &prql.BlobLit{
			Data: slices.Clone(data),
			Hex:  hex.EncodeToString(data),
			Type: prql.TypeBlob,
		}, true
	case record.TypeDate:
		t := time.Unix(int64(v.DateDays())*secondsPerDay, 0).UTC()
		if t.Year() < 0 || t.Year() > 9999 {
			return nil, false
		}
		return &prql.Literal{Type: prql.TypeDate, Value: t.Format(dateOnlyLayout)}, true
	case record.TypeTime:
		s := time.Unix(0, v.TimeNanos()).UTC().Format("15:04:05.999999999")
		return &prql.Literal{Type: prql.TypeTime, Value: s}, true
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		t := time.Unix(sec, int64(nsec)).UTC()
		if t.Year() < 0 || t.Year() > 9999 {
			return nil, false
		}
		return &prql.Literal{
			Type:  prql.TypeTimestamp,
			Value: t.Format(time.RFC3339Nano),
		}, true
	case record.TypeUUID:
		u := v.UUID()
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
		return &prql.Literal{Type: prql.TypeUUID, Value: s}, true
	case record.TypeEnum:
		if er, ok := orig.(*prql.EnumRef); ok && er.Value == v.Enum() {
			cp := *er
			return &cp, true
		}
		return nil, false
	default:
		return nil, false
	}
}

func exprToRecordValue(e prql.Expr, folder ConstantFolder) (record.Value, bool, error) {
	if e == nil {
		return record.Value{}, false, nil
	}
	switch ex := e.(type) {
	case *prql.Literal:
		val, err := literalToRecordValue(ex)
		if err != nil {
			return record.Value{}, false, err
		}
		return val, true, nil
	case *prql.BlobLit:
		return record.BlobValue(ex.Data), true, nil
	case *prql.EnumRef:
		return record.EnumValue(ex.Value), true, nil
	case *prql.Unary:
		if ex.Op == token.TokenPlus || ex.Op == token.TokenMinus {
			sub, ok, err := exprToRecordValue(ex.Expr, folder)
			if err != nil || !ok {
				return record.Value{}, false, err
			}
			if ex.Op == token.TokenPlus {
				if sub.Type() == record.TypeInt || sub.Type() == record.TypeFloat {
					return sub, true, nil
				}
				return record.Value{}, false, nil
			}
			switch sub.Type() {
			case record.TypeInt:
				if sub.Int64() == math.MinInt64 {
					return record.Value{}, false, nil
				}
				return record.IntValue(-sub.Int64()), true, nil
			case record.TypeFloat:
				return record.FloatValue(-sub.Float64()), true, nil
			}
		}
	}
	if folder != nil && !exprHasColumnOrParam(e) {
		val, ok, err := folder.FoldConst(e)
		if err == nil && ok {
			return val, true, nil
		}
	}
	return record.Value{}, false, nil
}

func literalToRecordValue(lit *prql.Literal) (record.Value, error) {
	if lit.Type == prql.TypeNull || lit.Value == nil {
		return record.NullValue(), nil
	}
	switch lit.Type {
	case prql.TypeBool:
		b, ok := lit.Value.(bool)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid bool literal %T", ErrInvalidPlan, lit.Value)
		}
		return record.BoolValue(b), nil
	case prql.TypeInt:
		return intLiteralToRecordValue(lit.Value)
	case prql.TypeFloat:
		return floatLiteralToRecordValue(lit.Value)
	case prql.TypeText:
		s, ok := lit.Value.(string)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid text literal %T", ErrInvalidPlan, lit.Value)
		}
		if !utf8.ValidString(s) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(s), nil
	case prql.TypeBlob:
		switch v := lit.Value.(type) {
		case []byte:
			return record.BlobValue(v), nil
		case string:
			return record.BlobValue([]byte(v)), nil
		}
	case prql.TypeDate:
		switch v := lit.Value.(type) {
		case string:
			return parseDateLiteral(v)
		case int32:
			return record.DateValue(v), nil
		case int64:
			if v < math.MinInt32 || v > math.MaxInt32 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			return record.DateValue(int32(v)), nil
		}
	case prql.TypeTime:
		switch v := lit.Value.(type) {
		case string:
			return parseTimeLiteral(v)
		case int64:
			return record.TimeValue(v)
		}
	case prql.TypeTimestamp:
		if s, ok := lit.Value.(string); ok {
			return parseTimestampLiteral(s)
		}
	case prql.TypeUUID:
		switch v := lit.Value.(type) {
		case string:
			return parseUUIDLiteral(v)
		case [16]byte:
			return record.UUIDValue(v), nil
		}
	case prql.TypeEnum:
		switch v := lit.Value.(type) {
		case int16:
			return record.EnumValue(v), nil
		case int64:
			if v < math.MinInt16 || v > math.MaxInt16 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			return record.EnumValue(int16(v)), nil
		}
	case prql.TypeUnknown:
		return dynamicLiteralToRecordValue(lit.Value)
	}
	return record.Value{}, fmt.Errorf("%w: unsupported literal type %s", ErrInvalidPlan, lit.Type)
}

func intLiteralToRecordValue(v any) (record.Value, error) {
	switch n := v.(type) {
	case int64:
		return record.IntValue(n), nil
	case int:
		return record.IntValue(int64(n)), nil
	case int32:
		return record.IntValue(int64(n)), nil
	default:
		return record.Value{}, fmt.Errorf("%w: invalid int literal %T", ErrInvalidPlan, v)
	}
}

func floatLiteralToRecordValue(v any) (record.Value, error) {
	switch f := v.(type) {
	case float64:
		return record.FloatValue(f), nil
	case float32:
		return record.FloatValue(float64(f)), nil
	case int64:
		return record.FloatValue(float64(f)), nil
	case int:
		return record.FloatValue(float64(f)), nil
	default:
		return record.Value{}, fmt.Errorf("%w: invalid float literal %T", ErrInvalidPlan, v)
	}
}

func dynamicLiteralToRecordValue(v any) (record.Value, error) {
	switch x := v.(type) {
	case nil:
		return record.NullValue(), nil
	case bool:
		return record.BoolValue(x), nil
	case int64:
		return record.IntValue(x), nil
	case int:
		return record.IntValue(int64(x)), nil
	case float64:
		return record.FloatValue(x), nil
	case string:
		if !utf8.ValidString(x) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(x), nil
	case []byte:
		return record.BlobValue(x), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported literal %T", ErrInvalidPlan, v)
	}
}

func floorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if (r != 0) && ((r < 0) != (b < 0)) {
		q--
	}
	return q
}

func parseDateLiteral(s string) (record.Value, error) {
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		days := floorDivInt64(t.UTC().Unix(), secondsPerDay)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		_, off := t.Zone()
		if off < -record.MaxTimezoneOffsetSec || off > record.MaxTimezoneOffsetSec {
			return record.Value{}, record.ErrValueOutOfRange
		}
		days := floorDivInt64(t.UTC().Unix(), secondsPerDay)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	return record.Value{}, fmt.Errorf("%w: invalid date literal %q", ErrInvalidPlan, s)
}

func parseTimeLiteral(s string) (record.Value, error) {
	for _, layout := range timeOfDayLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			nanos := int64(t.Hour())*nanosPerHour +
				int64(t.Minute())*nanosPerMinute +
				int64(t.Second())*nanosPerSecond +
				int64(t.Nanosecond())
			return record.TimeValue(nanos)
		}
	}
	return record.Value{}, fmt.Errorf("%w: invalid time literal %q", ErrInvalidPlan, s)
}

func parseTimestampLiteral(s string) (record.Value, error) {
	if v, err := record.ParseTimestamp(s); err == nil {
		return v, nil
	}
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		utc := t.UTC()
		return record.TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return record.TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
		}
	}
	return record.Value{}, fmt.Errorf("%w: invalid timestamp literal %q", ErrInvalidPlan, s)
}

func parseUUIDLiteral(s string) (record.Value, error) {
	var raw [32]byte
	n := 0
	for i := range len(s) {
		c := s[i]
		if c == '-' {
			continue
		}
		if n >= len(raw) {
			return record.Value{}, fmt.Errorf("%w: invalid uuid %q", ErrInvalidPlan, s)
		}
		raw[n] = c
		n++
	}
	if n != len(raw) {
		return record.Value{}, fmt.Errorf("%w: invalid uuid %q", ErrInvalidPlan, s)
	}
	var u [16]byte
	if _, err := hex.Decode(u[:], raw[:]); err != nil {
		return record.Value{}, fmt.Errorf("%w: invalid uuid %q: %w", ErrInvalidPlan, s, err)
	}
	return record.UUIDValue(u), nil
}

func prqlTypeToRecordType(t prql.Type) (record.Type, bool) {
	switch t {
	case prql.TypeBool:
		return record.TypeBool, true
	case prql.TypeInt:
		return record.TypeInt, true
	case prql.TypeFloat:
		return record.TypeFloat, true
	case prql.TypeText:
		return record.TypeText, true
	case prql.TypeBlob:
		return record.TypeBlob, true
	case prql.TypeDate:
		return record.TypeDate, true
	case prql.TypeTime:
		return record.TypeTime, true
	case prql.TypeTimestamp:
		return record.TypeTimestamp, true
	case prql.TypeUUID:
		return record.TypeUUID, true
	case prql.TypeEnum:
		return record.TypeEnum, true
	case prql.TypeJSON:
		return record.TypeJSON, true
	case prql.TypeComposite, prql.TypeTuple:
		return record.TypeStruct, true
	default:
		return record.TypeNull, false
	}
}

func exprTypeIdentity(
	e prql.Expr,
	schema []prql.Column,
) (typ prql.Type, typeName string, enumID int, fields []prql.Column) {
	switch ex := e.(type) {
	case *prql.ColumnRef:
		if ex.Index >= 0 && ex.Index < len(schema) {
			col := schema[ex.Index]
			for _, fieldID := range ex.Path {
				var found *prql.Column
				for i := range col.Fields {
					if col.Fields[i].FieldID == fieldID {
						found = &col.Fields[i]
						break
					}
				}
				if found == nil {
					return ex.Type, ex.TypeName, ex.EnumID, nil
				}
				col = *found
			}
			return col.Type, col.TypeName, col.EnumID, cloneColumns(col.Fields)
		}
		return ex.Type, ex.TypeName, ex.EnumID, nil
	case *prql.Literal:
		return ex.Type, "", 0, nil
	case *prql.BlobLit:
		return prql.TypeBlob, "", 0, nil
	case *prql.EnumRef:
		return prql.TypeEnum, ex.TypeName, ex.EnumID, nil
	case *prql.Param:
		return ex.Type, ex.TypeName, ex.EnumID, nil
	case *prql.Unary:
		return ex.Type, "", 0, nil
	case *prql.Binary:
		if ex.Op == token.TokenSlash || ex.Op == token.TokenPow {
			return prql.TypeFloat, "", 0, nil
		}
		return ex.Type, "", 0, nil
	case *prql.IsNull:
		return prql.TypeBool, "", 0, nil
	case *prql.Call:
		switch ex.Func {
		case "std.min", "std.max":
			if len(ex.Args) == 1 {
				return exprTypeIdentity(ex.Args[0].Value, schema)
			}
		case "std.concat_array":
			if ex.Type == prql.TypeUnknown {
				return prql.TypeJSON, "", 0, nil
			}
		}
		return ex.Type, "", 0, nil
	case *prql.FString:
		return prql.TypeText, "", 0, nil
	case *prql.Array:
		return prql.TypeArray, "", 0, nil
	case *prql.Tuple:
		return prql.TypeTuple, "", 0, nil
	case *prql.Range:
		return prql.TypeRange, "", 0, nil
	case *prql.RowRef:
		return ex.Type, "", 0, nil
	case *prql.Case:
		return ex.Type, "", 0, nil
	default:
		return prql.TypeUnknown, "", 0, nil
	}
}

func columnForExpr(e prql.Expr, name string, segs []string, schema []prql.Column) prql.Column {
	typ, typeName, enumID, fields := exprTypeIdentity(e, schema)
	if len(segs) == 0 && name != "" {
		segs = []string{name}
	}
	return prql.Column{
		Name:     name,
		Segments: slices.Clone(segs),
		Type:     typ,
		TypeName: typeName,
		EnumID:   enumID,
		Fields:   fields,
	}
}

func foldIntBound(e prql.Expr, folder ConstantFolder) (val int64, isConst, isNull bool, err error) {
	if e == nil {
		return 0, false, false, nil
	}
	v, ok, err := exprToRecordValue(e, folder)
	if err != nil {
		return 0, false, false, err
	}
	if !ok {
		return 0, false, false, nil
	}
	if v.IsNull() {
		return 0, true, true, nil
	}
	if v.Type() != record.TypeInt {
		return 0, false, false, fmt.Errorf("%w: bound expression has type %s, want int", ErrInvalidPlan, v.Type())
	}
	return v.Int64(), true, false, nil
}

func formatIntBoundDebug(v record.Value) string {
	switch v.Type() {
	case record.TypeInt:
		return strconv.FormatInt(v.Int64(), 10)
	case record.TypeFloat:
		return strconv.FormatFloat(v.Float64(), 'g', -1, 64)
	case record.TypeText:
		return strconv.Quote(v.Text())
	case record.TypeBool:
		return strconv.FormatBool(v.Bool())
	default:
		return strings.ToLower(v.Type().String())
	}
}

func isPureErrorFreeExpr(e prql.Expr) bool {
	if e == nil {
		return true
	}
	switch ex := e.(type) {
	case *prql.Literal, *prql.BlobLit, *prql.EnumRef, *prql.ColumnRef, *prql.RowRef, *prql.Param:
		return true
	case *prql.IsNull:
		return isPureErrorFreeExpr(ex.Expr)
	case *prql.Unary:
		switch ex.Op {
		case token.TokenNot, token.TokenPlus, token.TokenMinus:
			return isPureErrorFreeExpr(ex.Expr)
		default:
			return false
		}
	case *prql.Binary:
		switch ex.Op {
		case token.TokenAnd, token.TokenOr,
			token.TokenEq, token.TokenNeq,
			token.TokenLt, token.TokenLte,
			token.TokenGt, token.TokenGte:
			return isPureErrorFreeExpr(ex.Left) && isPureErrorFreeExpr(ex.Right)
		default:
			return false
		}
	default:
		return false
	}
}

func allErrorFreeExprs(exprs []prql.Expr) bool {
	return slices.IndexFunc(exprs, func(e prql.Expr) bool {
		return !isPureErrorFreeExpr(e)
	}) < 0
}
