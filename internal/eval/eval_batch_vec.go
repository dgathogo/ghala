package eval

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func evalArithBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	mem *MemoryAccount,
) (*Vector, error) {
	if lv.Type() == record.TypeInt && rv.Type() == record.TypeInt &&
		op != token.TokenSlash && op != token.TokenPow {
		out, err := NewVector(ColumnType{Type: record.TypeInt, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		li, ri := lv.Ints(), rv.Ints()
		for i := range n {
			if lv.IsNull(i) || rv.IsNull(i) {
				err = out.AppendNull()
			} else {
				var res int64
				switch op {
				case token.TokenPlus:
					res, err = AddInt64(li[i], ri[i])
				case token.TokenMinus:
					res, err = subInt64(li[i], ri[i])
				case token.TokenStar:
					res, err = mulInt64(li[i], ri[i])
				case token.TokenIntDiv:
					res, err = divInt64(li[i], ri[i])
				case token.TokenPercent:
					res, err = modInt64(li[i], ri[i])
				}
				if err != nil {
					out.Close()
					return nil, err
				}
				err = out.AppendValue(record.IntValue(res))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if lv.Type() == record.TypeFloat && rv.Type() == record.TypeFloat && op != token.TokenIntDiv {
		out, err := NewVector(ColumnType{Type: record.TypeFloat, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		lf, rf := lv.Floats(), rv.Floats()
		for i := range n {
			if lv.IsNull(i) || rv.IsNull(i) {
				err = out.AppendNull()
			} else {
				var res float64
				switch op {
				case token.TokenPlus:
					res = lf[i] + rf[i]
				case token.TokenMinus:
					res = lf[i] - rf[i]
				case token.TokenStar:
					res = lf[i] * rf[i]
				case token.TokenSlash:
					if rf[i] == 0 {
						out.Close()
						return nil, ErrDivisionByZero
					}
					res = lf[i] / rf[i]
				case token.TokenPercent:
					if rf[i] == 0 {
						out.Close()
						return nil, ErrDivisionByZero
					}
					res = math.Mod(lf[i], rf[i])
				case token.TokenPow:
					res = math.Pow(lf[i], rf[i])
				default:
					out.Close()
					return nil, fmt.Errorf("%w: unsupported arithmetic operator %s", ErrUnimplemented, op)
				}
				err = out.AppendValue(record.FloatValue(res))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	outType := combineColumnTypes(lv.ColumnType(), rv.ColumnType())
	switch op {
	case token.TokenSlash, token.TokenPow:
		outType = ColumnType{Type: record.TypeFloat, Nullable: true}
	case token.TokenIntDiv:
		outType = ColumnType{Type: record.TypeInt, Nullable: true}
	}
	out, err := newSafeVector(outType, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		val, aerr := evalArithBinary(op, lv.GetValue(i), rv.GetValue(i))
		if aerr != nil {
			out.Close()
			return nil, aerr
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCompareBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	opts valcmp.CompareOptions,
	dynamicCompare bool,
	mem *MemoryAccount,
) (*Vector, error) {
	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	lt, rt := lv.Type(), rv.Type()
	enumMatch := lt == record.TypeEnum && rt == record.TypeEnum &&
		(opts.LeftEnumID == 0 || opts.RightEnumID == 0 || opts.LeftEnumID == opts.RightEnumID)
	if lt == rt && (lt != record.TypeEnum || enumMatch) {
		switch lt {
		case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
			li, ri := lv.Ints(), rv.Ints()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpOrdered(op, li[i], ri[i])))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeFloat:
			lf, rf := lv.Floats(), rv.Floats()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					c := valcmp.CompareFloat64(lf[i], rf[i])
					err = out.AppendValue(record.BoolValue(cmpResultToBool(op, c)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeBool:
			lb, rb := lv.Bools(), rv.Bools()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpBool(op, lb[i], rb[i])))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeTimestamp:
			ls, ln := lv.Ints(), lv.Nanos()
			rs, rn := rv.Ints(), rv.Nanos()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					c := cmp.Or(cmp.Compare(ls[i], rs[i]), cmp.Compare(ln[i], rn[i]))
					err = out.AppendValue(record.BoolValue(cmpResultToBool(op, c)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeText, record.TypeBlob:
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpBytes(op, lv.BytesAt(i), rv.BytesAt(i))))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
	}
	for i := range n {
		val, cerr := evalCompareBinary(op, lv.GetValue(i), rv.GetValue(i), opts, dynamicCompare)
		if cerr != nil {
			out.Close()
			return nil, cerr
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func cmpBool(op token.Type, a, b bool) bool {
	var c int
	if a != b {
		if a {
			c = 1
		} else {
			c = -1
		}
	}
	return cmpResultToBool(op, c)
}

func cmpBytes(op token.Type, a, b []byte) bool {
	switch op {
	case token.TokenEq:
		return bytes.Equal(a, b)
	case token.TokenNeq:
		return !bytes.Equal(a, b)
	default:
		return cmpResultToBool(op, bytes.Compare(a, b))
	}
}

func cmpResultToBool(op token.Type, c int) bool {
	switch op {
	case token.TokenEq:
		return c == 0
	case token.TokenNeq:
		return c != 0
	case token.TokenLt:
		return c < 0
	case token.TokenLte:
		return c <= 0
	case token.TokenGt:
		return c > 0
	case token.TokenGte:
		return c >= 0
	default:
		return false
	}
}

func cmpOrdered[T ~int64](op token.Type, a, b T) bool {
	switch op {
	case token.TokenEq:
		return a == b
	case token.TokenNeq:
		return a != b
	case token.TokenLt:
		return a < b
	case token.TokenLte:
		return a <= b
	case token.TokenGt:
		return a > b
	case token.TokenGte:
		return a >= b
	default:
		return false
	}
}

func evalMatchBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	hasPattern bool,
	re *regexp.Regexp,
	reErr error,
	mem *MemoryAccount,
	rc *regexCache,
) (*Vector, error) {
	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	if lv.Type() == record.TypeText && rv.Type() == record.TypeText {
		if op == token.TokenTilde {
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					lb, rb := lv.BytesAt(i), rv.BytesAt(i)
					if !utf8.Valid(lb) || !utf8.Valid(rb) {
						out.Close()
						return nil, record.ErrInvalidUTF8
					}
					err = out.AppendValue(record.BoolValue(bytes.Contains(lb, rb)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
		if op == token.TokenRegex && hasPattern && reErr == nil {
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					lb := lv.BytesAt(i)
					if !utf8.Valid(lb) {
						out.Close()
						return nil, record.ErrInvalidUTF8
					}
					err = out.AppendValue(record.BoolValue(re.Match(lb)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
	}
	for i := range n {
		var val record.Value
		if op == token.TokenRegex && hasPattern {
			val, err = evalCompiledRegex(lv.GetValue(i), rv.GetValue(i), re, reErr)
		} else {
			val, err = evalMatchBinary(op, lv.GetValue(i), rv.GetValue(i), rc)
		}
		if err != nil {
			out.Close()
			return nil, err
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCaseBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	results := make([]record.Value, n)
	remSel := make([]uint32, n)
	remIdx := make([]int, n)
	for i := range n {
		remSel[i] = uint32(physAt(sel, i))
		remIdx[i] = i
	}
	var matchSel, nextSel []uint32
	var matchIdx, nextIdx []int

	for _, br := range node.branches {
		if len(remSel) == 0 {
			break
		}
		if br.cond.hasConst && !br.cond.constVal.IsToast() {
			if !br.cond.constVal.IsNull() && br.cond.constVal.Type() != record.TypeBool {
				return nil, fmt.Errorf(
					"%w: case condition must be bool, got %s",
					record.ErrTypeMismatch,
					br.cond.constVal.Type(),
				)
			}
			if br.cond.constVal.IsNull() || !br.cond.constVal.Bool() {
				continue
			}
			if br.val.hasConst && !br.val.constVal.IsToast() {
				cvVal := br.val.constVal
				for _, outPos := range remIdx {
					results[outPos] = cvVal.Clone()
				}
			} else {
				vv, err := evalBatchNode(ctx, br.val, chunk, remSel, mem, ectx, rc)
				if err != nil {
					return nil, err
				}
				for j, outPos := range remIdx {
					results[outPos] = vv.GetValue(j)
				}
				vv.Close()
			}
			remIdx = remIdx[:0]
			break
		}

		cv, err := evalBatchNode(ctx, br.cond, chunk, remSel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		if cv.Type() != record.TypeBool && !allNullVector(cv) {
			cv.Close()
			return nil, fmt.Errorf("%w: case condition must be bool, got %s", record.ErrTypeMismatch, cv.Type())
		}
		cBools := cv.Bools()
		if cap(nextSel) < len(remSel) {
			nextSel = make([]uint32, 0, len(remSel))
			nextIdx = make([]int, 0, len(remSel))
		} else {
			nextSel = nextSel[:0]
			nextIdx = nextIdx[:0]
		}
		constValBranch := br.val.hasConst && !br.val.constVal.IsToast()
		var cvVal record.Value
		if constValBranch {
			cvVal = br.val.constVal
			for i := range remSel {
				if !cv.IsNull(i) && cBools[i] {
					results[remIdx[i]] = cvVal.Clone()
				} else {
					nextSel = append(nextSel, remSel[i])
					nextIdx = append(nextIdx, remIdx[i])
				}
			}
			cv.Close()
		} else {
			if cap(matchSel) < len(remSel) {
				matchSel = make([]uint32, 0, len(remSel))
				matchIdx = make([]int, 0, len(remSel))
			} else {
				matchSel = matchSel[:0]
				matchIdx = matchIdx[:0]
			}
			for i := range remSel {
				if !cv.IsNull(i) && cBools[i] {
					matchSel = append(matchSel, remSel[i])
					matchIdx = append(matchIdx, remIdx[i])
				} else {
					nextSel = append(nextSel, remSel[i])
					nextIdx = append(nextIdx, remIdx[i])
				}
			}
			cv.Close()
			if len(matchSel) > 0 {
				vv, err := evalBatchNode(ctx, br.val, chunk, matchSel, mem, ectx, rc)
				if err != nil {
					return nil, err
				}
				for j, outPos := range matchIdx {
					results[outPos] = vv.GetValue(j)
				}
				vv.Close()
			}
		}
		remSel, nextSel = nextSel, remSel
		remIdx, nextIdx = nextIdx, remIdx
	}

	for _, outPos := range remIdx {
		results[outPos] = record.NullValue()
	}
	return buildVectorFromValues(results, node.outType, mem)
}

func evalFStringBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.FString,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	partVecs := make([]*Vector, len(ex.Parts))
	partPos := make([][]int, len(ex.Parts))
	defer func() {
		for _, pv := range partVecs {
			pv.Close()
		}
	}()
	var (
		isNull   []bool
		remSel   []uint32
		remIdx   []int
		nextSel  []uint32
		nextIdx  []int
		narrowed bool
	)
	for i, part := range ex.Parts {
		if part.Expr == nil {
			continue
		}
		if narrowed && len(remIdx) == 0 {
			break
		}
		evalSel := sel
		if narrowed {
			evalSel = remSel
		}
		pv, err := evalBatchNode(ctx, node.children[i], chunk, evalSel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		partVecs[i] = pv
		if !narrowed {
			hasNull := false
			for j := range n {
				if pv.IsNull(j) {
					hasNull = true
					break
				}
			}
			if !hasNull {
				continue
			}
			narrowed = true
			isNull = make([]bool, n)
			remSel = make([]uint32, 0, n)
			remIdx = make([]int, 0, n)
			for j := range n {
				if pv.IsNull(j) {
					isNull[j] = true
				} else {
					remSel = append(remSel, uint32(physAt(sel, j)))
					remIdx = append(remIdx, j)
				}
			}
			continue
		}
		posMap := make([]int, n)
		for k := range posMap {
			posMap[k] = -1
		}
		nextSel = nextSel[:0]
		nextIdx = nextIdx[:0]
		for j, outPos := range remIdx {
			posMap[outPos] = j
			if pv.IsNull(j) {
				isNull[outPos] = true
			} else {
				nextSel = append(nextSel, remSel[j])
				nextIdx = append(nextIdx, outPos)
			}
		}
		partPos[i] = posMap
		remSel, nextSel = nextSel, remSel
		remIdx, nextIdx = nextIdx, remIdx
	}

	out, err := NewVector(ColumnType{Type: record.TypeText, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for rowIdx := range n {
		if ctx != nil && rowIdx&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		if isNull != nil && isNull[rowIdx] {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		b.Reset()
		for i, part := range ex.Parts {
			if part.Expr == nil {
				b.WriteString(part.Text)
				continue
			}
			vIdx := rowIdx
			if partPos[i] != nil {
				vIdx = partPos[i][rowIdx]
			}
			s, err := formatValueText(partVecs[i].GetValue(vIdx))
			if err != nil {
				out.Close()
				return nil, err
			}
			b.WriteString(s)
		}
		str := b.String()
		if !utf8.ValidString(str) {
			out.Close()
			return nil, record.ErrInvalidUTF8
		}
		if err := out.AppendValue(record.TextValue(str)); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCallBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.Call,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if op, ok := ir.StdBinaryOp(ex.Func); ok {
		if len(node.children) != 2 {
			return nil, fmt.Errorf(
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
			outType:    node.outType,
			children:   node.children,
			hasPattern: node.hasPattern,
			re:         node.re,
			reErr:      node.reErr,
		}
		return evalBinaryBatch(ctx, synthNode, synth, chunk, sel, mem, ectx, rc)
	}
	if ex.Func == "std.neg" || ex.Func == "std.not" {
		if len(node.children) != 1 {
			return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, ex.Func)
		}
		op := token.TokenMinus
		if ex.Func == "std.not" {
			op = token.TokenNot
		}
		synth := &ir.Unary{Op: op, Expr: ex.Args[0].Value, Type: ex.Type}
		return evalUnaryBatch(
			ctx,
			&evalNode{expr: synth, outType: node.outType, children: node.children},
			synth,
			chunk,
			sel,
			mem,
			ectx,
			rc,
		)
	}
	if ex.Func == "std.coalesce" {
		return evalCoalesceCallBatch(ctx, node, chunk, sel, mem, ectx, rc)
	}
	if ex.Func == "std.date.now" {
		val, err := evalCallScalar(node, ex, ectx, rc)
		if err != nil {
			return nil, err
		}
		return fillConstantVector(val, ColumnType{Type: record.TypeTimestamp}, logicalCount(chunk, sel), mem)
	}
	if ex.Func == "std.math.pi" {
		if len(node.children) != 0 {
			return nil, fmt.Errorf("%w: math.pi takes 0 arguments", ErrInvalidArgument)
		}
		return fillConstantVector(
			record.FloatValue(math.Pi),
			ColumnType{Type: record.TypeFloat},
			logicalCount(chunk, sel),
			mem,
		)
	}
	if ex.Func == "std.prql.version" {
		if len(node.children) != 0 {
			return nil, fmt.Errorf("%w: prql.version takes 0 arguments", ErrInvalidArgument)
		}
		return fillConstantVector(
			record.TextValue(PRQLVersion),
			ColumnType{Type: record.TypeText},
			logicalCount(chunk, sel),
			mem,
		)
	}
	if fn, ok := mathUnaryFuncs[ex.Func]; ok {
		return evalMathUnaryBatch(ctx, node, ex.Func, fn, chunk, sel, mem, ectx, rc)
	}
	if fn, ok := textUnaryFuncs[ex.Func]; ok {
		return evalTextUnaryBatch(ctx, node, ex.Func, fn, chunk, sel, mem, ectx, rc)
	}
	if _, ok := textPredFuncs[ex.Func]; ok && len(node.children) == 2 {
		if vec, handled, err := evalTextPredBatch(ctx, node, ex.Func, chunk, sel, mem, ectx, rc); handled {
			return vec, err
		}
	}
	if ex.Func == "std.in" && node.inSet != nil && len(node.children) == 2 {
		return evalInCallBatch(ctx, node, chunk, sel, mem, ectx, rc)
	}
	if docVec, cp, ok := compiledJSONGetCol(node, chunk); ok {
		return evalJSONGetBatch(ctx, node, docVec, cp, chunk, sel, mem, ectx, rc)
	}
	return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
}
