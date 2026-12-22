package plan

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	maxExprWalkDepth = 256
	dateOnlyLayout   = "2006-01-02"
)

func collectExprColRefs(e ir.Expr, used []bool) {
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch ex := node.(type) {
		case *ir.ColumnRef:
			if ex.Index >= 0 && ex.Index < len(used) {
				used[ex.Index] = true
			}
		case *ir.RowRef:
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

func exprHasColumnOrParam(e ir.Expr) bool {
	found := false
	ir.WalkExpr(e, func(node ir.Expr) bool {
		switch node.(type) {
		case *ir.ColumnRef, *ir.ExcludedRef, *ir.RowRef, *ir.Param:
			found = true
			return false
		}
		return true
	})
	return found
}

// mapExprChildren applies fn to every direct child expression of e, returning e
// unchanged when no child pointer changes.
func mapExprChildren(e ir.Expr, fn func(ir.Expr) (ir.Expr, error)) (ir.Expr, error) {
	switch ex := e.(type) {
	case *ir.Unary:
		sub, err := fn(ex.Expr)
		if err != nil || sub == ex.Expr {
			return ex, err
		}
		cp := *ex
		cp.Expr = sub
		return &cp, nil
	case *ir.IsNull:
		sub, err := fn(ex.Expr)
		if err != nil || sub == ex.Expr {
			return ex, err
		}
		cp := *ex
		cp.Expr = sub
		return &cp, nil
	case *ir.Binary:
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
	case *ir.Call:
		changed := false
		args := make([]ir.CallArg, len(ex.Args))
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
	case *ir.FString:
		changed := false
		parts := make([]ir.FStringPart, len(ex.Parts))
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
	case *ir.Array:
		changed := false
		items := make([]ir.Expr, len(ex.Items))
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
	case *ir.Tuple:
		changed := false
		fields := make([]ir.TupleField, len(ex.Fields))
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
	case *ir.Range:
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
	case *ir.Case:
		changed := false
		branches := make([]ir.CaseBranch, len(ex.Branches))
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
			branches[i] = ir.CaseBranch{Condition: c, Value: v}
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

func remapExprCols(e ir.Expr, colMap []int) ir.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(colMap) || colMap[ex.Index] < 0 || colMap[ex.Index] == ex.Index {
			return ex
		}
		cp := *ex
		cp.Index = colMap[ex.Index]
		return &cp
	case *ir.RowRef:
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
		out, _ := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
			return remapExprCols(ch, colMap), nil
		})
		return out
	}
}

// rewriteExprThroughProject rewrites e (evaluated over a Project's output) into an
// expression over Project's input iff every referenced output column maps directly
// to a pass-through ColumnRef in projExprs.
func rewriteExprThroughProject(e ir.Expr, projExprs []ir.Expr) (ir.Expr, bool) {
	if e == nil {
		return nil, true
	}
	switch ex := e.(type) {
	case *ir.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(projExprs) {
			return nil, false
		}
		target, ok := projExprs[ex.Index].(*ir.ColumnRef)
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
	case *ir.RowRef, *ir.ExcludedRef:
		return nil, false
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
		return e, true
	default:
		okAll := true
		out, _ := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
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

func splitConjuncts(e ir.Expr) []ir.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.Binary:
		if ex.Op == token.TokenAnd {
			out := splitConjuncts(ex.Left)
			return append(out, splitConjuncts(ex.Right)...)
		}
	case *ir.Call:
		if ex.Func == "std.and" && len(ex.Args) == 2 {
			out := splitConjuncts(ex.Args[0].Value)
			return append(out, splitConjuncts(ex.Args[1].Value)...)
		}
	}
	return []ir.Expr{e}
}

func splitDisjuncts(e ir.Expr) []ir.Expr {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.Binary:
		if ex.Op == token.TokenOr {
			out := splitDisjuncts(ex.Left)
			return append(out, splitDisjuncts(ex.Right)...)
		}
	case *ir.Call:
		if ex.Func == "std.or" && len(ex.Args) == 2 {
			out := splitDisjuncts(ex.Args[0].Value)
			return append(out, splitDisjuncts(ex.Args[1].Value)...)
		}
	}
	return []ir.Expr{e}
}

func normalizeExprOpNode(e ir.Expr) ir.Expr {
	switch ex := e.(type) {
	case *ir.Call:
		if tok, ok := ir.StdBinaryOp(ex.Func); ok && len(ex.Args) == 2 {
			return &ir.Binary{Op: tok, Left: ex.Args[0].Value, Right: ex.Args[1].Value, Type: ex.Type}
		}
		if ex.Func == "std.neg" && len(ex.Args) == 1 {
			return &ir.Unary{Op: token.TokenMinus, Expr: ex.Args[0].Value, Type: ex.Type}
		}
		if ex.Func == "std.not" && len(ex.Args) == 1 {
			return &ir.Unary{Op: token.TokenNot, Expr: ex.Args[0].Value, Type: ex.Type}
		}
	}
	return e
}

func exprEqual(a, b ir.Expr) bool {
	return exprEqualDepth(a, b, 0)
}

func exprEqualDepth(a, b ir.Expr, depth int) bool {
	if depth > maxExprWalkDepth {
		return false
	}
	if a == nil || b == nil {
		return a == b
	}
	a = normalizeExprOpNode(a)
	b = normalizeExprOpNode(b)

	switch ax := a.(type) {
	case *ir.ColumnRef:
		bx, ok := b.(*ir.ColumnRef)
		return ok && ax.Index == bx.Index && slices.Equal(ax.Path, bx.Path)
	case *ir.Literal:
		bx, ok := b.(*ir.Literal)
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
	case *ir.BlobLit:
		bx, ok := b.(*ir.BlobLit)
		return ok && slices.Equal(ax.Data, bx.Data)
	case *ir.EnumRef:
		bx, ok := b.(*ir.EnumRef)
		return ok && ax.EnumID == bx.EnumID && ax.Value == bx.Value
	case *ir.Param:
		bx, ok := b.(*ir.Param)
		if !ok {
			return false
		}
		if ax.Index > 0 || bx.Index > 0 {
			return ax.Index == bx.Index
		}
		return ax.Name == bx.Name
	case *ir.Unary:
		bx, ok := b.(*ir.Unary)
		return ok && ax.Op == bx.Op && exprEqualDepth(ax.Expr, bx.Expr, depth+1)
	case *ir.IsNull:
		bx, ok := b.(*ir.IsNull)
		return ok && ax.Not == bx.Not && exprEqualDepth(ax.Expr, bx.Expr, depth+1)
	case *ir.Binary:
		bx, ok := b.(*ir.Binary)
		return ok && ax.Op == bx.Op &&
			exprEqualDepth(ax.Left, bx.Left, depth+1) &&
			exprEqualDepth(ax.Right, bx.Right, depth+1)
	case *ir.Call:
		bx, ok := b.(*ir.Call)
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
	case *ir.FString:
		bx, ok := b.(*ir.FString)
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
	case *ir.Array:
		bx, ok := b.(*ir.Array)
		if !ok || len(ax.Items) != len(bx.Items) {
			return false
		}
		for i := range ax.Items {
			if !exprEqualDepth(ax.Items[i], bx.Items[i], depth+1) {
				return false
			}
		}
		return true
	case *ir.Tuple:
		bx, ok := b.(*ir.Tuple)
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
	case *ir.Range:
		bx, ok := b.(*ir.Range)
		return ok && exprEqualDepth(ax.Start, bx.Start, depth+1) && exprEqualDepth(ax.End, bx.End, depth+1)
	case *ir.Case:
		bx, ok := b.(*ir.Case)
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

func joinConjuncts(preds []ir.Expr) ir.Expr {
	if len(preds) == 0 {
		return nil
	}
	acc := preds[0]
	for _, p := range preds[1:] {
		acc = &ir.Binary{
			Op:    token.TokenAnd,
			Left:  acc,
			Right: p,
			Type:  ir.TypeBool,
		}
	}
	return acc
}

func foldExpr(e ir.Expr, folder ConstantFolder, depth int) (ir.Expr, error) {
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

	mapped, err := mapExprChildren(e, func(ch ir.Expr) (ir.Expr, error) {
		return foldExpr(ch, folder, depth+1)
	})
	if err != nil {
		return nil, err
	}

	switch ex := mapped.(type) {
	case *ir.IsNull:
		if lit, ok := ex.Expr.(*ir.Literal); ok {
			isNull := lit.Type == ir.TypeNull || lit.Value == nil
			if ex.Not {
				return &ir.Literal{Value: !isNull, Type: ir.TypeBool}, nil
			}
			return &ir.Literal{Value: isNull, Type: ir.TypeBool}, nil
		}
		if _, ok := ex.Expr.(*ir.BlobLit); ok {
			return &ir.Literal{Value: ex.Not, Type: ir.TypeBool}, nil
		}
		if _, ok := ex.Expr.(*ir.EnumRef); ok {
			return &ir.Literal{Value: ex.Not, Type: ir.TypeBool}, nil
		}
	case *ir.Binary:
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

func simplifyAndExpr(l, r ir.Expr) (ir.Expr, bool) {
	lb, lKnown, lNull := evalBoolConst(l)
	rb, rKnown, rNull := evalBoolConst(r)
	if lKnown && !lb {
		return &ir.Literal{Value: false, Type: ir.TypeBool}, true
	}
	if lKnown && lb {
		return r, true
	}
	if rKnown && rb {
		return l, true
	}
	if rKnown && !rb && (lKnown || lNull) {
		return &ir.Literal{Value: false, Type: ir.TypeBool}, true
	}
	if lNull && rNull {
		return &ir.Literal{Value: nil, Type: ir.TypeNull}, true
	}
	return nil, false
}

func simplifyOrExpr(l, r ir.Expr) (ir.Expr, bool) {
	lb, lKnown, lNull := evalBoolConst(l)
	rb, rKnown, _ := evalBoolConst(r)
	if lKnown && lb {
		return &ir.Literal{Value: true, Type: ir.TypeBool}, true
	}
	if lKnown && !lb {
		return r, true
	}
	if rKnown && !rb {
		return l, true
	}
	if rKnown && rb && (lKnown || lNull) {
		return &ir.Literal{Value: true, Type: ir.TypeBool}, true
	}
	return nil, false
}

func evalBoolConst(e ir.Expr) (val, isBool, isNull bool) {
	switch ex := e.(type) {
	case *ir.Literal:
		if ex.Type == ir.TypeNull || ex.Value == nil {
			return false, false, true
		}
		if ex.Type == ir.TypeBool {
			if b, ok := ex.Value.(bool); ok {
				return b, true, false
			}
		}
	case *ir.Unary:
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

func recordValueToExpr(v record.Value, orig ir.Expr) (ir.Expr, bool) {
	if v.IsNull() {
		return &ir.Literal{Type: ir.TypeNull, Value: nil}, true
	}
	switch v.Type() {
	case record.TypeBool:
		return &ir.Literal{Type: ir.TypeBool, Value: v.Bool()}, true
	case record.TypeInt:
		return &ir.Literal{Type: ir.TypeInt, Value: v.Int64()}, true
	case record.TypeFloat:
		f := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return &ir.Literal{Type: ir.TypeFloat, Value: f}, true
	case record.TypeText:
		return &ir.Literal{Type: ir.TypeText, Value: v.Text()}, true
	case record.TypeBlob:
		data := v.Bytes()
		return &ir.BlobLit{
			Data: slices.Clone(data),
			Hex:  hex.EncodeToString(data),
			Type: ir.TypeBlob,
		}, true
	case record.TypeDate:
		t := time.Unix(int64(v.DateDays())*record.SecondsPerDay, 0).UTC()
		if t.Year() < 0 || t.Year() > 9999 {
			return nil, false
		}
		return &ir.Literal{Type: ir.TypeDate, Value: t.Format(dateOnlyLayout)}, true
	case record.TypeTime:
		s := time.Unix(0, v.TimeNanos()).UTC().Format("15:04:05.999999999")
		return &ir.Literal{Type: ir.TypeTime, Value: s}, true
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		t := time.Unix(sec, int64(nsec)).UTC()
		if t.Year() < 0 || t.Year() > 9999 {
			return nil, false
		}
		return &ir.Literal{
			Type:  ir.TypeTimestamp,
			Value: t.Format(time.RFC3339Nano),
		}, true
	case record.TypeUUID:
		u := v.UUID()
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
		return &ir.Literal{Type: ir.TypeUUID, Value: s}, true
	case record.TypeEnum:
		if er, ok := orig.(*ir.EnumRef); ok && er.Value == v.Enum() {
			cp := *er
			return &cp, true
		}
		return nil, false
	default:
		return nil, false
	}
}

func exprToRecordValue(e ir.Expr, folder ConstantFolder) (record.Value, bool, error) {
	if e == nil {
		return record.Value{}, false, nil
	}
	switch ex := e.(type) {
	case *ir.Literal:
		val, err := literalToRecordValue(ex)
		if err != nil {
			return record.Value{}, false, err
		}
		return val, true, nil
	case *ir.BlobLit:
		return record.BlobValue(ex.Data), true, nil
	case *ir.EnumRef:
		return record.EnumValue(ex.Value), true, nil
	case *ir.Unary:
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

func literalToRecordValue(lit *ir.Literal) (record.Value, error) {
	if lit.Type == ir.TypeNull || lit.Value == nil {
		return record.NullValue(), nil
	}
	switch lit.Type {
	case ir.TypeBool:
		b, ok := lit.Value.(bool)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid bool literal %T", ErrInvalidPlan, lit.Value)
		}
		return record.BoolValue(b), nil
	case ir.TypeInt:
		return intLiteralToRecordValue(lit.Value)
	case ir.TypeFloat:
		return floatLiteralToRecordValue(lit.Value)
	case ir.TypeText:
		s, ok := lit.Value.(string)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: invalid text literal %T", ErrInvalidPlan, lit.Value)
		}
		if !utf8.ValidString(s) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(s), nil
	case ir.TypeBlob:
		switch v := lit.Value.(type) {
		case []byte:
			return record.BlobValue(v), nil
		case string:
			return record.BlobValue([]byte(v)), nil
		}
	case ir.TypeDate:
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
	case ir.TypeTime:
		switch v := lit.Value.(type) {
		case string:
			return parseTimeLiteral(v)
		case int64:
			return record.TimeValue(v)
		}
	case ir.TypeTimestamp:
		if s, ok := lit.Value.(string); ok {
			return parseTimestampLiteral(s)
		}
	case ir.TypeUUID:
		switch v := lit.Value.(type) {
		case string:
			return parseUUIDLiteral(v)
		case [16]byte:
			return record.UUIDValue(v), nil
		}
	case ir.TypeJSON:
		switch v := lit.Value.(type) {
		case string:
			return record.JSONTextValue([]byte(v))
		case []byte:
			return record.JSONTextValue(v)
		}
	case ir.TypeEnum:
		switch v := lit.Value.(type) {
		case int16:
			return record.EnumValue(v), nil
		case int64:
			if v < math.MinInt16 || v > math.MaxInt16 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			return record.EnumValue(int16(v)), nil
		}
	case ir.TypeUnknown:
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

func wrapRecordParseErr(err error) error {
	if errors.Is(err, record.ErrInvalidArgument) {
		return fmt.Errorf("%w: %w", ErrInvalidPlan, err)
	}
	return err
}

func parseDateLiteral(s string) (record.Value, error) {
	v, err := record.ParseDate(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimeLiteral(s string) (record.Value, error) {
	v, err := record.ParseTime(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimestampLiteral(s string) (record.Value, error) {
	v, err := record.ParseTimestampLiteral(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseUUIDLiteral(s string) (record.Value, error) {
	v, err := record.ParseUUID(s)
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func prqlTypeToRecordType(t ir.Type) (record.Type, bool) {
	switch t {
	case ir.TypeBool:
		return record.TypeBool, true
	case ir.TypeInt:
		return record.TypeInt, true
	case ir.TypeFloat:
		return record.TypeFloat, true
	case ir.TypeText:
		return record.TypeText, true
	case ir.TypeBlob:
		return record.TypeBlob, true
	case ir.TypeDate:
		return record.TypeDate, true
	case ir.TypeTime:
		return record.TypeTime, true
	case ir.TypeTimestamp:
		return record.TypeTimestamp, true
	case ir.TypeUUID:
		return record.TypeUUID, true
	case ir.TypeEnum:
		return record.TypeEnum, true
	case ir.TypeJSON:
		return record.TypeJSON, true
	case ir.TypeComposite, ir.TypeTuple:
		return record.TypeStruct, true
	default:
		return record.TypeNull, false
	}
}

func exprTypeIdentity(
	e ir.Expr,
	schema []ir.Column,
) (typ ir.Type, typeName string, enumID int, fields []ir.Column) {
	switch ex := e.(type) {
	case *ir.ColumnRef:
		if ex.Index >= 0 && ex.Index < len(schema) {
			col := schema[ex.Index]
			for _, fieldID := range ex.Path {
				var found *ir.Column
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
	case *ir.Literal:
		return ex.Type, "", 0, nil
	case *ir.BlobLit:
		return ir.TypeBlob, "", 0, nil
	case *ir.EnumRef:
		return ir.TypeEnum, ex.TypeName, ex.EnumID, nil
	case *ir.Param:
		return ex.Type, ex.TypeName, ex.EnumID, nil
	case *ir.Unary:
		return ex.Type, "", 0, nil
	case *ir.Binary:
		if ex.Op == token.TokenCoalesce {
			return reconcileTwoExprIdentities(ex.Left, ex.Right, ex.Type, schema)
		}
		if ex.Op == token.TokenSlash || ex.Op == token.TokenPow {
			return ir.TypeFloat, "", 0, nil
		}
		return ex.Type, "", 0, nil
	case *ir.IsNull:
		return ir.TypeBool, "", 0, nil
	case *ir.Call:
		switch ex.Func {
		case "std.min", "std.max":
			if len(ex.Args) == 1 {
				return exprTypeIdentity(ex.Args[0].Value, schema)
			}
		case "std.first", "std.last", "std.lag", "std.lead":
			if len(ex.Args) >= 1 {
				return exprTypeIdentity(ex.Args[0].Value, schema)
			}
		case "std.concat_array":
			if ex.Type == ir.TypeUnknown {
				return ir.TypeJSON, "", 0, nil
			}
		}
		return ex.Type, "", 0, nil
	case *ir.FString:
		return ir.TypeText, "", 0, nil
	case *ir.Array:
		return ir.TypeArray, "", 0, nil
	case *ir.Tuple:
		return ir.TypeTuple, "", 0, nil
	case *ir.Range:
		return ir.TypeRange, "", 0, nil
	case *ir.RowRef:
		return ex.Type, "", 0, nil
	case *ir.Case:
		var acc typeIdentity
		have := false
		for _, br := range ex.Branches {
			t, tn, eid, flds := exprTypeIdentity(br.Value, schema)
			if t == ir.TypeNull {
				continue
			}
			if t == ir.TypeUnknown {
				return ir.TypeUnknown, "", 0, nil
			}
			cand := typeIdentity{typ: t, typeName: tn, enumID: eid, fields: flds}
			if !have {
				acc = cand
				have = true
				continue
			}
			acc = mergeTypeIdentity(acc, cand)
			if acc.typ == ir.TypeUnknown {
				return ir.TypeUnknown, "", 0, nil
			}
		}
		if have {
			return acc.typ, acc.typeName, acc.enumID, acc.fields
		}
		return ex.Type, "", 0, nil
	default:
		return ir.TypeUnknown, "", 0, nil
	}
}

type typeIdentity struct {
	typ      ir.Type
	typeName string
	enumID   int
	fields   []ir.Column
}

func reconcileTwoExprIdentities(
	a, b ir.Expr,
	fallback ir.Type,
	schema []ir.Column,
) (ir.Type, string, int, []ir.Column) {
	at, aName, aEnum, aFields := exprTypeIdentity(a, schema)
	bt, bName, bEnum, bFields := exprTypeIdentity(b, schema)
	aNull := at == ir.TypeNull
	bNull := bt == ir.TypeNull
	switch {
	case aNull && bNull:
		return fallback, "", 0, nil
	case at == ir.TypeUnknown || bt == ir.TypeUnknown:
		return ir.TypeUnknown, "", 0, nil
	case aNull:
		return bt, bName, bEnum, bFields
	case bNull:
		return at, aName, aEnum, aFields
	default:
		m := mergeTypeIdentity(
			typeIdentity{typ: at, typeName: aName, enumID: aEnum, fields: aFields},
			typeIdentity{typ: bt, typeName: bName, enumID: bEnum, fields: bFields},
		)
		return m.typ, m.typeName, m.enumID, m.fields
	}
}

func mergeTypeIdentity(a, b typeIdentity) typeIdentity {
	if a.typ == b.typ {
		if a.typ == ir.TypeEnum {
			if a.enumID != 0 && b.enumID != 0 && a.enumID != b.enumID {
				return typeIdentity{typ: ir.TypeUnknown}
			}
			enumID := a.enumID
			if enumID == 0 {
				enumID = b.enumID
			}
			typeName := a.typeName
			if typeName == "" {
				typeName = b.typeName
			}
			return typeIdentity{typ: ir.TypeEnum, typeName: typeName, enumID: enumID}
		}
		if a.typ == ir.TypeComposite || a.typ == ir.TypeTuple {
			if len(a.fields) == 0 || len(a.fields) != len(b.fields) {
				return typeIdentity{typ: a.typ}
			}
			merged := make([]ir.Column, len(a.fields))
			for i := range a.fields {
				af, bf := a.fields[i], b.fields[i]
				if af.FieldID != bf.FieldID || !strings.EqualFold(af.Name, bf.Name) {
					return typeIdentity{typ: a.typ}
				}
				mf := mergeTypeIdentity(
					typeIdentity{typ: af.Type, typeName: af.TypeName, enumID: af.EnumID, fields: af.Fields},
					typeIdentity{typ: bf.Type, typeName: bf.TypeName, enumID: bf.EnumID, fields: bf.Fields},
				)
				if mf.typ == ir.TypeUnknown {
					return typeIdentity{typ: a.typ}
				}
				col := cloneColumn(af)
				col.Type = mf.typ
				col.TypeName = mf.typeName
				col.EnumID = mf.enumID
				col.Fields = mf.fields
				merged[i] = col
			}
			typeName := a.typeName
			if typeName != b.typeName {
				typeName = ""
			}
			return typeIdentity{typ: a.typ, typeName: typeName, fields: merged}
		}
		return a
	}
	if (a.typ == ir.TypeInt && b.typ == ir.TypeFloat) || (a.typ == ir.TypeFloat && b.typ == ir.TypeInt) {
		return typeIdentity{typ: ir.TypeFloat}
	}
	return typeIdentity{typ: ir.TypeUnknown}
}

func columnForExpr(e ir.Expr, name string, segs []string, schema []ir.Column) ir.Column {
	typ, typeName, enumID, fields := exprTypeIdentity(e, schema)
	if len(segs) == 0 && name != "" {
		segs = []string{name}
	}
	return ir.Column{
		Name:     name,
		Segments: slices.Clone(segs),
		Type:     typ,
		TypeName: typeName,
		EnumID:   enumID,
		Fields:   fields,
	}
}

func foldIntBound(e ir.Expr, folder ConstantFolder) (val int64, isConst, isNull bool, err error) {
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

func isPureErrorFreeExpr(e ir.Expr) bool {
	if e == nil {
		return true
	}
	switch ex := e.(type) {
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.ColumnRef, *ir.RowRef:
		return true
	case *ir.IsNull:
		return isPureErrorFreeExpr(ex.Expr)
	case *ir.Unary:
		switch ex.Op {
		case token.TokenNot, token.TokenPlus:
			return isPureErrorFreeExpr(ex.Expr)
		default:
			return false
		}
	case *ir.Binary:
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

func allErrorFreeExprs(exprs []ir.Expr) bool {
	return slices.IndexFunc(exprs, func(e ir.Expr) bool {
		return !isPureErrorFreeExpr(e)
	}) < 0
}
