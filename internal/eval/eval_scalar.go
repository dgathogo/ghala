package eval

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// Scalar evaluation
// ---------------------------------------------------------------------------

func evalScalarCompiled(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if node.hasConst {
		return node.constVal.Clone(), nil
	}
	switch ex := node.expr.(type) {
	case *ir.Literal:
		return evalLiteral(ex)
	case *ir.BlobLit:
		return record.BlobValue(ex.Data), nil
	case *ir.EnumRef:
		return record.EnumValue(ex.Value), nil
	case *ir.Param:
		return coerceParamValue(ex, ectx.Params)
	case *ir.ColumnRef:
		return evalColumnRefScalar(ex.Index, ex.Path, ectx.Row, ectx.Schema)
	case *ir.ExcludedRef:
		return evalExcludedRefScalar(ex.Index, ex.Path, ectx)
	case *ir.RowRef:
		return evalRowRefScalar(ex, ectx.Row)
	case *ir.Tuple:
		fields := make([]record.Value, len(node.children))
		for i, ch := range node.children {
			v, err := evalScalarCompiled(ch, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			fields[i] = v
		}
		return record.StructValue(fields), nil
	case *ir.Unary:
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		return evalUnaryScalar(ex.Op, v)
	case *ir.IsNull:
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		isNull := v.IsNull()
		if ex.Not {
			return record.BoolValue(!isNull), nil
		}
		return record.BoolValue(isNull), nil
	case *ir.Binary:
		return evalBinaryScalar(node, ex, ectx, rc)
	case *ir.Case:
		for _, br := range node.branches {
			cv, err := evalScalarCompiled(br.cond, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			tri, err := ValToTriBool(cv)
			if err != nil {
				return record.Value{}, err
			}
			if tri.IsTrue() {
				return evalScalarCompiled(br.val, ectx, rc)
			}
		}
		return record.NullValue(), nil
	case *ir.FString:
		return evalFStringScalar(node, ex, ectx, rc)
	case *ir.Array, *ir.Range:
		return record.Value{}, fmt.Errorf(
			"%w: collection literal %T is only valid inside `in`",
			record.ErrTypeMismatch,
			ex,
		)
	case *ir.Call:
		return evalCallScalar(node, ex, ectx, rc)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported expression %T", ErrUnimplemented, node.expr)
	}
}

func evalColumnRefScalar(colIdx int, path []int, row RowView, schema []ir.Column) (record.Value, error) {
	if row == nil {
		return record.Value{}, fmt.Errorf("%w: column reference requires row", ErrInvalidArgument)
	}
	val, err := row.Col(colIdx)
	if err != nil {
		return record.Value{}, err
	}
	var colMeta *ir.Column
	if colIdx >= 0 && colIdx < len(schema) {
		colMeta = &schema[colIdx]
	}
	return walkStructPath(val, path, colMeta)
}

func evalExcludedRefScalar(colIdx int, path []int, ectx *EvalContext) (record.Value, error) {
	var val record.Value
	var err error
	if ectx.Excluded != nil {
		val, err = ectx.Excluded.Col(colIdx)
	} else if exRow, ok := ectx.Row.(ExcludedRowView); ok {
		val, err = exRow.ExcludedCol(colIdx)
	} else {
		return record.Value{}, fmt.Errorf("%w: excluded reference requires excluded row", ErrInvalidArgument)
	}
	if err != nil {
		return record.Value{}, err
	}
	var colMeta *ir.Column
	if colIdx >= 0 && colIdx < len(ectx.Schema) {
		colMeta = &ectx.Schema[colIdx]
	}
	return walkStructPath(val, path, colMeta)
}

func walkStructPath(val record.Value, path []int, colMeta *ir.Column) (record.Value, error) {
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	for _, fid := range path {
		if val.IsNull() {
			return record.NullValue(), nil
		}
		if val.Type() != record.TypeStruct {
			return record.Value{}, fmt.Errorf(
				"%w: field access requires struct, got %s",
				record.ErrTypeMismatch,
				val.Type(),
			)
		}
		fields := val.StructFields()
		childIdx := resolveStructFieldIdx(fid, len(fields), colMeta)
		if childIdx < 0 || childIdx >= len(fields) {
			return record.Value{}, fmt.Errorf("%w: struct field ID %d out of bounds", ErrInvalidArgument, fid)
		}
		val = fields[childIdx]
		if val.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if colMeta != nil && childIdx < len(colMeta.Fields) {
			colMeta = &colMeta.Fields[childIdx]
		} else {
			colMeta = nil
		}
	}
	return val, nil
}

func evalRowRefScalar(ex *ir.RowRef, row RowView) (record.Value, error) {
	if row == nil {
		return record.Value{}, fmt.Errorf("%w: row reference %q requires row", ErrInvalidArgument, ex.Which)
	}
	n := len(ex.Names)
	if ex.Offset < 0 || ex.Offset+n > row.NumCols() {
		return record.Value{}, ErrRowOutOfBounds
	}
	fields := make([]record.Value, n)
	for i := range n {
		v, err := row.Col(ex.Offset + i)
		if err != nil {
			return record.Value{}, err
		}
		fields[i] = v
	}
	return record.StructValue(fields), nil
}

func evalBinaryScalar(
	node *evalNode,
	ex *ir.Binary,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	leftNode, rightNode := node.children[0], node.children[1]
	switch ex.Op {
	case token.TokenAnd:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lt, err := ValToTriBool(lv)
		if err != nil {
			return record.Value{}, err
		}
		if lt == valcmp.TriFalse {
			return record.BoolValue(false), nil
		}
		rv, err := evalScalarCompiled(rightNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		rt, err := ValToTriBool(rv)
		if err != nil {
			return record.Value{}, err
		}
		return triBoolToValue(lt.And(rt)), nil
	case token.TokenOr:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lt, err := ValToTriBool(lv)
		if err != nil {
			return record.Value{}, err
		}
		if lt == valcmp.TriTrue {
			return record.BoolValue(true), nil
		}
		rv, err := evalScalarCompiled(rightNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		rt, err := ValToTriBool(rv)
		if err != nil {
			return record.Value{}, err
		}
		return triBoolToValue(lt.Or(rt)), nil
	case token.TokenCoalesce:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if !lv.IsNull() {
			return lv, nil
		}
		return evalScalarCompiled(rightNode, ectx, rc)
	}

	lv, err := evalScalarCompiled(leftNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	rv, err := evalScalarCompiled(rightNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}

	switch ex.Op {
	case token.TokenPlus, token.TokenMinus, token.TokenStar,
		token.TokenSlash, token.TokenIntDiv, token.TokenPercent, token.TokenPow:
		return evalArithBinary(ex.Op, lv, rv)
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		opts := compareOptionsForNodes(node.children[0], node.children[1])
		return evalCompareBinary(ex.Op, lv, rv, opts, isDynamicComparePair(ex.Left, ex.Right))
	case token.TokenTilde:
		return evalMatchBinary(token.TokenTilde, lv, rv, rc)
	case token.TokenRegex:
		if node.hasPattern {
			return evalCompiledRegex(lv, rv, node.re, node.reErr)
		}
		return evalMatchBinary(token.TokenRegex, lv, rv, rc)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported binary operator %s", ErrUnimplemented, ex.Op)
	}
}

func evalCompiledRegex(lv, rv record.Value, re *regexp.Regexp, reErr error) (record.Value, error) {
	if reErr != nil {
		return record.Value{}, reErr
	}
	if lv.IsToast() || rv.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if lv.IsNull() || rv.IsNull() {
		return record.NullValue(), nil
	}
	if lv.Type() != record.TypeText || rv.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: regex match requires text operands", record.ErrTypeMismatch)
	}
	if !utf8.ValidString(lv.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.BoolValue(re.MatchString(lv.Text())), nil
}

func nodeEnumID(n *evalNode) int {
	if n == nil {
		return 0
	}
	if n.outType.EnumID != 0 {
		return n.outType.EnumID
	}
	return ir.ExprEnumID(n.expr)
}

func compareOptionsForNodes(l, r *evalNode) valcmp.CompareOptions {
	return valcmp.CompareOptions{
		LeftEnumID:  nodeEnumID(l),
		RightEnumID: nodeEnumID(r),
	}
}

func isDynamicCompareExpr(e ir.Expr) bool {
	switch ex := e.(type) {
	case *ir.Call:
		return ex.Func == "std.json.get" || ex.Type == ir.TypeUnknown
	case *ir.ColumnRef:
		return ex.Type == ir.TypeUnknown
	case *ir.ExcludedRef:
		return ex.Type == ir.TypeUnknown
	case *ir.Binary:
		return ex.Type == ir.TypeUnknown
	case *ir.Unary:
		return ex.Type == ir.TypeUnknown
	case *ir.Case:
		return ex.Type == ir.TypeUnknown
	default:
		return false
	}
}

func isDynamicComparePair(l, r ir.Expr) bool {
	return isDynamicCompareExpr(l) || isDynamicCompareExpr(r)
}

func evalFStringScalar(
	node *evalNode,
	ex *ir.FString,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	var b strings.Builder
	for i, part := range ex.Parts {
		if part.Expr == nil {
			b.WriteString(part.Text)
			continue
		}
		val, err := evalScalarCompiled(node.children[i], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if val.IsNull() {
			return record.NullValue(), nil
		}
		s, err := formatValueText(val)
		if err != nil {
			return record.Value{}, err
		}
		b.WriteString(s)
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.TextValue(out), nil
}

func evalCallScalar(
	node *evalNode,
	ex *ir.Call,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if op, ok := ir.StdBinaryOp(ex.Func); ok {
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf(
				"%w: %s expects 2 arguments, got %d",
				ErrInvalidArgument,
				ex.Func,
				len(node.children),
			)
		}
		synth := &ir.Binary{
			Op:    op,
			Left:  ex.Args[0].Value,
			Right: ex.Args[1].Value,
			Type:  ex.Type,
		}
		synthNode := &evalNode{
			expr:       synth,
			children:   node.children,
			hasPattern: node.hasPattern,
			re:         node.re,
			reErr:      node.reErr,
		}
		return evalBinaryScalar(synthNode, synth, ectx, rc)
	}

	switch ex.Func {
	case "std.neg":
		return evalUnaryCall(node, token.TokenMinus, ectx, rc)
	case "std.not":
		return evalUnaryCall(node, token.TokenNot, ectx, rc)
	case "std.coalesce":
		return evalCoalesceCall(node, ectx, rc)
	case "std.in":
		return evalInCall(node, ectx, rc)
	case "std.as":
		return evalAsCall(node, ex, ectx, rc)
	case "std.prql.version":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: prql.version takes 0 arguments", ErrInvalidArgument)
		}
		return record.TextValue(PRQLVersion), nil
	case "std.date.now":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: date.now takes 0 arguments", ErrInvalidArgument)
		}
		if ectx.DisallowVolatile {
			return record.Value{}, fmt.Errorf("%w: date.now is volatile", ErrNonConstant)
		}
		now := ectx.Now
		if !ectx.HasNow && now.IsZero() {
			now = time.Now().UTC()
		}
		return record.TimestampValue(now.Unix(), uint32(now.Nanosecond()))
	case "std.math.pi":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: math.pi takes 0 arguments", ErrInvalidArgument)
		}
		return record.FloatValue(math.Pi), nil
	case "std.math.abs", "std.math.floor", "std.math.ceil",
		"std.math.round", "std.math.pow", "std.math.log":
		return evalMathSpecialCall(node, ex.Func, ectx, rc)
	case "std.text.length", "std.text.extract", "std.text.replace":
		return evalTextSpecialCall(node, ex.Func, ectx, rc)
	case "std.date.trunc", "std.date.diff", "std.date.to_text":
		return evalDateCall(node, ex.Func, ectx, rc)
	case "std.json.get":
		return evalJSONGetCall(node, ectx, rc)
	}

	if fn, ok := mathUnaryFuncs[ex.Func]; ok {
		return evalMathUnaryCall(node, ex.Func, fn, ectx, rc)
	}
	if fn, ok := textUnaryFuncs[ex.Func]; ok {
		return evalTextUnaryCall(node, ex.Func, fn, ectx, rc)
	}
	if fn, ok := textPredFuncs[ex.Func]; ok {
		return evalTextPredCall(node, ex.Func, fn, ectx, rc)
	}
	return record.Value{}, fmt.Errorf("%w: scalar function %s", ErrUnimplemented, ex.Func)
}

func evalUnaryCall(node *evalNode, op token.Type, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: unary function expects 1 argument", ErrInvalidArgument)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	return evalUnaryScalar(op, v)
}

func evalCoalesceCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) < 2 {
		return record.Value{}, fmt.Errorf("%w: coalesce requires at least 2 arguments", ErrInvalidArgument)
	}
	for _, ch := range node.children {
		v, err := evalScalarCompiled(ch, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if !v.IsNull() {
			return v, nil
		}
	}
	return record.NullValue(), nil
}

func evalInCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: in expects 2 arguments, got %d", ErrInvalidArgument, len(node.children))
	}
	collNode := node.children[0]
	needle, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if needle.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}

	switch coll := collNode.expr.(type) {
	case *ir.Array:
		if node.inSet != nil {
			return node.inSet.evalScalar(nodeEnumID(node.children[1]), needle)
		}
		if len(collNode.children) == 0 {
			return record.BoolValue(false), nil
		}
		acc := valcmp.TriFalse
		for _, itemNode := range collNode.children {
			iv, err := evalScalarCompiled(itemNode, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForNodes(node.children[1], itemNode)
			eq, err := valcmp.Equal3VL(needle, iv, opts)
			if err != nil {
				return record.Value{}, err
			}
			acc = acc.Or(eq)
			if acc == valcmp.TriTrue {
				return record.BoolValue(true), nil
			}
		}
		return triBoolToValue(acc), nil
	case *ir.Range:
		_ = coll
		acc := valcmp.TriTrue
		if collNode.children[0] != nil {
			sv, err := evalScalarCompiled(collNode.children[0], ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForNodes(node.children[1], collNode.children[0])
			tri, cmpRes, err := valcmp.Compare3VL(needle, sv, opts)
			if err != nil {
				return record.Value{}, err
			}
			var cond valcmp.TriBool
			if tri == valcmp.TriUnknown {
				cond = valcmp.TriUnknown
			} else if cmpRes >= 0 {
				cond = valcmp.TriTrue
			} else {
				cond = valcmp.TriFalse
			}
			acc = acc.And(cond)
			if acc == valcmp.TriFalse {
				return record.BoolValue(false), nil
			}
		}
		if collNode.children[1] != nil {
			ev, err := evalScalarCompiled(collNode.children[1], ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForNodes(node.children[1], collNode.children[1])
			tri, cmpRes, err := valcmp.Compare3VL(needle, ev, opts)
			if err != nil {
				return record.Value{}, err
			}
			var cond valcmp.TriBool
			if tri == valcmp.TriUnknown {
				cond = valcmp.TriUnknown
			} else if cmpRes <= 0 {
				cond = valcmp.TriTrue
			} else {
				cond = valcmp.TriFalse
			}
			acc = acc.And(cond)
		}
		if collNode.children[0] == nil && collNode.children[1] == nil && needle.IsNull() {
			return record.NullValue(), nil
		}
		return triBoolToValue(acc), nil
	default:
		return record.Value{}, fmt.Errorf(
			"%w: `in` collection must be array or range, got %T",
			record.ErrTypeMismatch,
			collNode.expr,
		)
	}
}

func evalAsCall(node *evalNode, ex *ir.Call, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	target, ok := resolveAsTargetType(ex)
	if !ok {
		return record.Value{}, fmt.Errorf("%w: invalid target type for `as`", ErrInvalidArgument)
	}
	var valNode *evalNode
	switch len(node.children) {
	case 1:
		valNode = node.children[0]
	case 2:
		valNode = node.children[1]
	default:
		return record.Value{}, fmt.Errorf(
			"%w: `as` expects 1 or 2 arguments, got %d",
			ErrInvalidArgument,
			len(node.children),
		)
	}
	v, err := evalScalarCompiled(valNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	return castValue(v, target)
}

func evalMathUnaryCall(
	node *evalNode,
	fnName string,
	fn func(float64) float64,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if v.IsNull() {
		return record.NullValue(), nil
	}
	_, f, _, err := asNumeric(v)
	if err != nil {
		return record.Value{}, err
	}
	return record.FloatValue(fn(f)), nil
}

func evalMathSpecialCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.math.abs":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: math.abs expects 1 argument", ErrInvalidArgument)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil || v.IsNull() {
			return v, err
		}
		switch v.Type() {
		case record.TypeInt:
			x := v.Int64()
			if x == math.MinInt64 {
				return record.Value{}, ErrOverflow
			}
			if x < 0 {
				x = -x
			}
			return record.IntValue(x), nil
		case record.TypeFloat:
			return record.FloatValue(math.Abs(v.Float64())), nil
		default:
			return record.Value{}, fmt.Errorf(
				"%w: math.abs requires numeric operand, got %s",
				record.ErrTypeMismatch,
				v.Type(),
			)
		}
	case "std.math.floor", "std.math.ceil":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil || v.IsNull() {
			return v, err
		}
		switch v.Type() {
		case record.TypeInt:
			return v, nil
		case record.TypeFloat:
			f := math.Floor(v.Float64())
			if fnName == "std.math.ceil" {
				f = math.Ceil(v.Float64())
			}
			i, err := floatToInt64Checked(f)
			if err != nil {
				return record.Value{}, err
			}
			return record.IntValue(i), nil
		default:
			return record.Value{}, fmt.Errorf(
				"%w: %s requires numeric operand, got %s",
				record.ErrTypeMismatch,
				fnName,
				v.Type(),
			)
		}
	case "std.math.round":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: math.round expects 2 arguments", ErrInvalidArgument)
		}
		dVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		xVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if dVal.IsNull() || xVal.IsNull() {
			return record.NullValue(), nil
		}
		if dVal.Type() != record.TypeInt {
			return record.Value{}, fmt.Errorf(
				"%w: math.round digits must be int, got %s",
				record.ErrTypeMismatch,
				dVal.Type(),
			)
		}
		_, xf, _, err := asNumeric(xVal)
		if err != nil {
			return record.Value{}, err
		}
		return record.FloatValue(mathRound(dVal.Int64(), xf)), nil
	case "std.math.pow", "std.math.log":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: %s expects 2 arguments", ErrInvalidArgument, fnName)
		}
		aVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		bVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if aVal.IsNull() || bVal.IsNull() {
			return record.NullValue(), nil
		}
		_, af, _, err := asNumeric(aVal)
		if err != nil {
			return record.Value{}, err
		}
		_, bf, _, err := asNumeric(bVal)
		if err != nil {
			return record.Value{}, err
		}
		if fnName == "std.math.pow" {
			return record.FloatValue(math.Pow(bf, af)), nil
		}
		denom := math.Log(af)
		if denom == 0 {
			return record.Value{}, ErrDivisionByZero
		}
		return record.FloatValue(math.Log(bf) / denom), nil
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalTextUnaryCall(
	node *evalNode,
	fnName string,
	fn func(string) string,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if v.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if v.IsNull() {
		return v, nil
	}
	if v.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: %s requires text, got %s", record.ErrTypeMismatch, fnName, v.Type())
	}
	s := v.Text()
	if !utf8.ValidString(s) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.TextValue(fn(s)), nil
}

func evalTextPredCall(
	node *evalNode,
	fnName string,
	fn func(s, sub string) bool,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: %s expects 2 arguments", ErrInvalidArgument, fnName)
	}
	subVal, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	strVal, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if subVal.IsToast() || strVal.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if subVal.IsNull() || strVal.IsNull() {
		return record.NullValue(), nil
	}
	if subVal.Type() != record.TypeText || strVal.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: %s requires text arguments", record.ErrTypeMismatch, fnName)
	}
	if !utf8.ValidString(subVal.Text()) || !utf8.ValidString(strVal.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.BoolValue(fn(strVal.Text(), subVal.Text())), nil
}

func evalTextSpecialCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.text.length":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: text.length expects 1 argument", ErrInvalidArgument)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if v.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if v.IsNull() {
			return v, nil
		}
		if v.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.length requires text, got %s", record.ErrTypeMismatch, v.Type())
		}
		if !utf8.ValidString(v.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.IntValue(int64(utf8.RuneCountInString(v.Text()))), nil
	case "std.text.extract":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: text.extract expects 3 arguments", ErrInvalidArgument)
		}
		offVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lenVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if offVal.IsToast() || lenVal.IsToast() || sVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if offVal.IsNull() || lenVal.IsNull() || sVal.IsNull() {
			return record.NullValue(), nil
		}
		if offVal.Type() != record.TypeInt || lenVal.Type() != record.TypeInt || sVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.extract requires (int, int, text)", record.ErrTypeMismatch)
		}
		if !utf8.ValidString(sVal.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		out, err := textExtract(offVal.Int64(), lenVal.Int64(), sVal.Text())
		if err != nil {
			return record.Value{}, err
		}
		return record.TextValue(out), nil
	case "std.text.replace":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: text.replace expects 3 arguments", ErrInvalidArgument)
		}
		beforeVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		afterVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if beforeVal.IsToast() || afterVal.IsToast() || sVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if beforeVal.IsNull() || afterVal.IsNull() || sVal.IsNull() {
			return record.NullValue(), nil
		}
		if beforeVal.Type() != record.TypeText || afterVal.Type() != record.TypeText || sVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.replace requires text arguments", record.ErrTypeMismatch)
		}
		s, before, after := sVal.Text(), beforeVal.Text(), afterVal.Text()
		if !utf8.ValidString(before) || !utf8.ValidString(after) || !utf8.ValidString(s) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		if len(after) > len(before) {
			var count int
			if before == "" {
				count = utf8.RuneCountInString(s) + 1
			} else {
				count = strings.Count(s, before)
			}
			if count > 0 {
				delta := int64(len(after) - len(before))
				maxBytes := int64(record.DefaultMaxValueBytes)
				if int64(len(s)) > maxBytes ||
					int64(count) > (maxBytes-int64(len(s)))/delta {
					return record.Value{}, fmt.Errorf("%w: text.replace output exceeds limit", record.ErrValueTooLarge)
				}
			}
		}
		return record.TextValue(strings.ReplaceAll(s, before, after)), nil
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalDateCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.date.trunc":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: date.trunc expects 2 arguments", ErrInvalidArgument)
		}
		uVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		tVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if uVal.IsToast() || tVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if uVal.IsNull() || tVal.IsNull() {
			return record.NullValue(), nil
		}
		if uVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.trunc unit must be text, got %s",
				record.ErrTypeMismatch,
				uVal.Type(),
			)
		}
		return dateTrunc(uVal.Text(), tVal)
	case "std.date.diff":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: date.diff expects 3 arguments", ErrInvalidArgument)
		}
		uVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		eVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if uVal.IsToast() || sVal.IsToast() || eVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if uVal.IsNull() || sVal.IsNull() || eVal.IsNull() {
			return record.NullValue(), nil
		}
		if uVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.diff unit must be text, got %s",
				record.ErrTypeMismatch,
				uVal.Type(),
			)
		}
		return dateDiff(uVal.Text(), sVal, eVal)
	case "std.date.to_text":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: date.to_text expects 2 arguments", ErrInvalidArgument)
		}
		fVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		tVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if fVal.IsToast() || tVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if fVal.IsNull() || tVal.IsNull() {
			return record.NullValue(), nil
		}
		if fVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.to_text format must be text, got %s",
				record.ErrTypeMismatch,
				fVal.Type(),
			)
		}
		return dateToText(fVal.Text(), tVal)
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalJSONGetCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: json.get expects 2 arguments", ErrInvalidArgument)
	}
	pVal, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if vec, physRow, ok := directJSONChunkCol(node.children[1], ectx); ok {
		if pVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if pVal.IsNull() || vec.IsNull(physRow) {
			return record.NullValue(), nil
		}
		if pVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: json.get path must be text, got %s",
				record.ErrTypeMismatch,
				pVal.Type(),
			)
		}
		if !utf8.ValidString(pVal.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		var rawElem []byte
		var gerr error
		if node.hasJSONPath {
			if node.jsonPathErr != nil {
				return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, node.jsonPathErr)
			}
			rawElem, gerr = jsonb.GetCompiledPath(vec.BytesAt(physRow), node.jsonPath)
		} else {
			rawElem, gerr = jsonb.GetPath(vec.BytesAt(physRow), pVal.Text())
		}
		if gerr != nil {
			return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, gerr)
		}
		if len(rawElem) == 0 {
			return record.NullValue(), nil
		}
		return jsonbElemToValue(rawElem)
	}

	dVal, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if pVal.IsToast() || dVal.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if pVal.IsNull() || dVal.IsNull() {
		return record.NullValue(), nil
	}
	if pVal.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: json.get path must be text, got %s", record.ErrTypeMismatch, pVal.Type())
	}
	if !utf8.ValidString(pVal.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	if node.hasJSONPath {
		return jsonGetCompiled(node.jsonPath, node.jsonPathErr, dVal)
	}
	return jsonGet(pVal.Text(), dVal)
}

func directJSONChunkCol(docNode *evalNode, ectx *EvalContext) (*Vector, int, bool) {
	if ectx == nil {
		return nil, 0, false
	}
	crv, ok := ectx.Row.(chunkRowView)
	if !ok {
		return nil, 0, false
	}
	docCol, ok := docNode.expr.(*ir.ColumnRef)
	if !ok || len(docCol.Path) != 0 || docCol.Index < 0 || docCol.Index >= len(crv.chunk.Cols) {
		return nil, 0, false
	}
	vec := crv.chunk.Cols[docCol.Index]
	if vec.Type() != record.TypeJSON {
		return nil, 0, false
	}
	return vec, crv.physRow, true
}
