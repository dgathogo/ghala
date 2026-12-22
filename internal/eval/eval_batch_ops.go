package eval

import (
	"context"
	"fmt"
	"slices"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

// ---------------------------------------------------------------------------
// Vectorized batch evaluation
// ---------------------------------------------------------------------------

type chunkRowView struct {
	chunk   *Chunk
	physRow int
}

func (r chunkRowView) NumCols() int { return len(r.chunk.Cols) }

func (r chunkRowView) Col(idx int) (record.Value, error) {
	if idx < 0 || idx >= len(r.chunk.Cols) {
		return record.Value{}, ErrRowOutOfBounds
	}
	return r.chunk.Cols[idx].GetValue(r.physRow), nil
}

func logicalCount(chunk *Chunk, sel []uint32) int {
	if sel != nil {
		return len(sel)
	}
	return chunk.Len
}

func physAt(sel []uint32, i int) int {
	if sel != nil {
		return int(sel[i])
	}
	return i
}

func newSafeVector(colType ColumnType, capRows int, mem *MemoryAccount) (*Vector, error) {
	ct := colType
	if !IsStorableColumnType(ct) {
		ct = ColumnType{Type: record.TypeBool, Nullable: true}
	}
	return NewVector(ct, capRows, mem)
}

func evalBatchNode(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	n := logicalCount(chunk, sel)
	if n == 0 {
		return newSafeVector(node.outType, 0, mem)
	}
	if node.hasConst {
		return fillConstantVector(node.constVal, node.outType, n, mem)
	}

	switch ex := node.expr.(type) {
	case *ir.ColumnRef:
		return evalColumnRefBatch(ex.Index, ex.Path, chunk, sel, mem, ectx.Schema)
	case *ir.ExcludedRef:
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	case *ir.Param:
		val, err := coerceParamValue(ex, ectx.Params)
		if err != nil {
			return nil, err
		}
		return fillConstantVector(val, node.outType, n, mem)
	case *ir.RowRef:
		return evalRowRefBatch(ex, chunk, sel, mem)
	case *ir.Tuple:
		return evalTupleBatch(ctx, node, chunk, sel, mem, ectx, rc)
	case *ir.Unary:
		return evalUnaryBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *ir.IsNull:
		return evalIsNullBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *ir.Binary:
		return evalBinaryBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *ir.Case:
		return evalCaseBatch(ctx, node, chunk, sel, mem, ectx, rc)
	case *ir.FString:
		return evalFStringBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *ir.Call:
		return evalCallBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	default:
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	}
}

func fillConstantVector(val record.Value, hint ColumnType, n int, mem *MemoryAccount) (*Vector, error) {
	ct := hint
	if !val.IsNull() {
		ct = columnTypeFromValueWithHint(val, hint)
	}
	vec, err := newSafeVector(ct, n, mem)
	if err != nil {
		return nil, err
	}
	for range n {
		if err := vec.AppendValue(val); err != nil {
			vec.Close()
			return nil, err
		}
	}
	return vec, nil
}

func columnTypeFromValueWithHint(v record.Value, hint ColumnType) ColumnType {
	if v.IsNull() {
		return ColumnType{Type: record.TypeBool, Nullable: true}
	}
	if v.Type() == record.TypeStruct {
		fields := v.StructFields()
		sf := make([]ColumnType, len(fields))
		for i, f := range fields {
			var fHint ColumnType
			if hint.Type == record.TypeStruct && i < len(hint.StructFields) {
				fHint = hint.StructFields[i]
			}
			sf[i] = columnTypeFromValueWithHint(f, fHint)
		}
		return ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}
	}
	enumID := 0
	if v.Type() == record.TypeEnum && hint.Type == record.TypeEnum {
		enumID = hint.EnumID
	}
	return ColumnType{Type: v.Type(), Nullable: true, EnumID: enumID}
}

func ColumnTypeFromValue(v record.Value) ColumnType {
	if v.IsNull() {
		return ColumnType{Type: record.TypeBool, Nullable: true}
	}
	if v.Type() == record.TypeStruct {
		fields := v.StructFields()
		sf := make([]ColumnType, len(fields))
		for i, f := range fields {
			sf[i] = ColumnTypeFromValue(f)
		}
		return ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}
	}
	return ColumnType{Type: v.Type(), Nullable: true}
}

func evalColumnRefBatch(
	colIdx int,
	path []int,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	schema []ir.Column,
) (*Vector, error) {
	if colIdx < 0 || colIdx >= len(chunk.Cols) {
		return nil, ErrRowOutOfBounds
	}
	src := chunk.Cols[colIdx]
	var colMeta *ir.Column
	if colIdx < len(schema) {
		colMeta = &schema[colIdx]
	}

	var parents []*Vector
	for _, fid := range path {
		if src.Type() != record.TypeStruct {
			return nil, fmt.Errorf("%w: field access requires struct, got %s", record.ErrTypeMismatch, src.Type())
		}
		parents = append(parents, src)
		childIdx := resolveStructFieldIdx(fid, len(src.children), colMeta)
		if childIdx < 0 || childIdx >= len(src.children) {
			return nil, fmt.Errorf("%w: struct field ID %d out of bounds", ErrInvalidArgument, fid)
		}
		src = src.Child(childIdx)
		if colMeta != nil && childIdx < len(colMeta.Fields) {
			colMeta = &colMeta.Fields[childIdx]
		} else {
			colMeta = nil
		}
	}

	n := logicalCount(chunk, sel)
	out, err := NewVector(src.ColumnType(), n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		phys := physAt(sel, i)
		parentNull := false
		for _, p := range parents {
			if p.IsNull(phys) {
				parentNull = true
				break
			}
		}
		if parentNull {
			err = out.AppendNull()
		} else {
			err = src.CopyRowTo(phys, out)
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalRowRefBatch(ex *ir.RowRef, chunk *Chunk, sel []uint32, mem *MemoryAccount) (*Vector, error) {
	nCols := len(ex.Names)
	if ex.Offset < 0 || ex.Offset+nCols > len(chunk.Cols) || nCols == 0 {
		return nil, ErrRowOutOfBounds
	}
	fields := make([]ColumnType, nCols)
	for i := range nCols {
		fields[i] = chunk.Cols[ex.Offset+i].ColumnType()
	}
	n := logicalCount(chunk, sel)
	out, err := NewVector(ColumnType{Type: record.TypeStruct, StructFields: fields}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		phys := physAt(sel, i)
		if err := out.ensureRowCapacity(i+1, 0); err != nil {
			out.Close()
			return nil, err
		}
		for j := range nCols {
			if err := chunk.Cols[ex.Offset+j].CopyRowTo(phys, out.children[j]); err != nil {
				out.truncate(i)
				out.Close()
				return nil, err
			}
		}
		if err := out.setValidityBit(i, true); err != nil {
			out.truncate(i)
			out.Close()
			return nil, err
		}
		out.length++
	}
	return out, nil
}

func evalTupleBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) == 0 {
		return nil, fmt.Errorf("%w: empty tuple has no struct fields", ErrInvalidArgument)
	}
	n := logicalCount(chunk, sel)
	childVecs := make([]*Vector, len(node.children))
	fieldTypes := make([]ColumnType, len(node.children))
	defer func() {
		for _, cv := range childVecs {
			cv.Close()
		}
	}()
	for i, ch := range node.children {
		cv, err := evalBatchNode(ctx, ch, chunk, sel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		childVecs[i] = cv
		fieldTypes[i] = cv.ColumnType()
	}
	out, err := NewVector(ColumnType{Type: record.TypeStruct, StructFields: fieldTypes}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		if err := out.ensureRowCapacity(i+1, 0); err != nil {
			out.Close()
			return nil, err
		}
		for j, cv := range childVecs {
			if err := cv.CopyRowTo(i, out.children[j]); err != nil {
				out.truncate(i)
				out.Close()
				return nil, err
			}
		}
		if err := out.setValidityBit(i, true); err != nil {
			out.truncate(i)
			out.Close()
			return nil, err
		}
		out.length++
	}
	return out, nil
}

func evalUnaryBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.Unary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	sub, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	n := sub.Len()
	if ex.Op == token.TokenPlus {
		if sub.Type() != record.TypeInt && sub.Type() != record.TypeFloat && !allNullVector(sub) {
			return nil, fmt.Errorf("%w: unary '+' requires numeric operand, got %s", record.ErrTypeMismatch, sub.Type())
		}
		out, err := NewVector(sub.ColumnType(), n, mem)
		if err != nil {
			return nil, err
		}
		for i := range n {
			if err := sub.CopyRowTo(i, out); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if ex.Op == token.TokenNot && sub.Type() == record.TypeBool {
		out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		bools := sub.Bools()
		for i := range n {
			if sub.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.BoolValue(!bools[i]))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if ex.Op == token.TokenMinus && sub.Type() == record.TypeInt {
		out, err := NewVector(ColumnType{Type: record.TypeInt, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		ints := sub.Ints()
		for i := range n {
			if sub.IsNull(i) {
				err = out.AppendNull()
			} else {
				neg, nerr := negInt64(ints[i])
				if nerr != nil {
					out.Close()
					return nil, nerr
				}
				err = out.AppendValue(record.IntValue(neg))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	outType := sub.ColumnType()
	if ex.Op == token.TokenNot {
		outType = ColumnType{Type: record.TypeBool, Nullable: true}
	}
	out, err := newSafeVector(outType, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		val, err := evalUnaryScalar(ex.Op, sub.GetValue(i))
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

func evalIsNullBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.IsNull,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	sub, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	n := sub.Len()
	out, err := NewVector(ColumnType{Type: record.TypeBool}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		v := sub.IsNull(i)
		if ex.Not {
			v = !v
		}
		if err := out.AppendValue(record.BoolValue(v)); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalBinaryBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.Binary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	switch ex.Op {
	case token.TokenAnd:
		return evalLogicalBinaryBatch(ctx, true, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	case token.TokenOr:
		return evalLogicalBinaryBatch(ctx, false, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	case token.TokenCoalesce:
		return evalCoalesceBatch(ctx, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	}

	// Dynamic JSON/TypeUnknown children may produce heterogeneous types per row.
	if node.children[0].outType.Type == record.TypeNull || node.children[1].outType.Type == record.TypeNull {
		if vec, handled, err := tryEvalJSONGetCompareBatch(ctx, node, ex, chunk, sel, mem, ectx); handled {
			return vec, err
		}
		if vec, handled, err := tryEvalColScalarBinaryBatch(ctx, node, ex.Op, chunk, sel, mem, ectx); handled {
			return vec, err
		}
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	}

	if vec, handled, err := tryEvalColScalarBinaryBatch(ctx, node, ex.Op, chunk, sel, mem, ectx); handled {
		return vec, err
	}

	lv, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer lv.Close()
	rv, err := evalBatchNode(ctx, node.children[1], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer rv.Close()

	n := lv.Len()
	switch ex.Op {
	case token.TokenPlus, token.TokenMinus, token.TokenStar,
		token.TokenSlash, token.TokenIntDiv, token.TokenPercent, token.TokenPow:
		return evalArithBatchVectors(ex.Op, lv, rv, n, mem)
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		opts := compareOptionsForNodes(node.children[0], node.children[1])
		if opts.LeftEnumID == 0 {
			opts.LeftEnumID = lv.ColumnType().EnumID
		}
		if opts.RightEnumID == 0 {
			opts.RightEnumID = rv.ColumnType().EnumID
		}
		return evalCompareBatchVectors(ex.Op, lv, rv, n, opts, isDynamicComparePair(ex.Left, ex.Right), mem)
	case token.TokenTilde, token.TokenRegex:
		return evalMatchBatchVectors(ex.Op, lv, rv, n, node.hasPattern, node.re, node.reErr, mem, rc)
	default:
		return nil, fmt.Errorf("%w: unsupported binary operator %s", ErrUnimplemented, ex.Op)
	}
}

func evalLogicalBinaryBatch(
	ctx context.Context,
	isAnd bool,
	left, right *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	shortVal := !isAnd
	opName := "&&"
	if !isAnd {
		opName = "||"
	}
	lv, err := evalBatchNode(ctx, left, chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer lv.Close()
	n := lv.Len()
	if lv.Type() != record.TypeBool && !allNullVector(lv) {
		return nil, fmt.Errorf("%w: '%s' requires bool, got %s", record.ErrTypeMismatch, opName, lv.Type())
	}
	lBools := lv.Bools()

	needRightSel := make([]uint32, 0, n)
	needRightIdx := make([]int, 0, n)
	for i := range n {
		if lv.IsNull(i) || lBools[i] != shortVal {
			needRightSel = append(needRightSel, uint32(physAt(sel, i)))
			needRightIdx = append(needRightIdx, i)
		}
	}

	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	if len(needRightSel) == 0 {
		for range n {
			if err := out.AppendValue(record.BoolValue(shortVal)); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	rv, err := evalBatchNode(ctx, right, chunk, needRightSel, mem, ectx, rc)
	if err != nil {
		out.Close()
		return nil, err
	}
	defer rv.Close()
	if rv.Type() != record.TypeBool && !allNullVector(rv) {
		out.Close()
		return nil, fmt.Errorf("%w: '%s' requires bool, got %s", record.ErrTypeMismatch, opName, rv.Type())
	}
	rBools := rv.Bools()

	rCursor := 0
	for i := range n {
		var res record.Value
		if rCursor < len(needRightIdx) && needRightIdx[rCursor] == i {
			rNull := rv.IsNull(rCursor)
			lNull := lv.IsNull(i)
			if !rNull && rBools[rCursor] == shortVal {
				res = record.BoolValue(shortVal)
			} else if lNull || rNull {
				res = record.NullValue()
			} else {
				res = record.BoolValue(!shortVal)
			}
			rCursor++
		} else {
			res = record.BoolValue(shortVal)
		}
		if err := out.AppendValue(res); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCoalesceBatch(
	ctx context.Context,
	left, right *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	nodes := [2]*evalNode{left, right}
	return evalCoalesceNodesBatch(ctx, nodes[:], ColumnType{}, false, chunk, sel, mem, ectx, rc)
}

func evalCoalesceNodesBatch(
	ctx context.Context,
	nodes []*evalNode,
	outHint ColumnType,
	hasOutHint bool,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if !hasOutHint && len(nodes) == 2 && nodes[0].hasConst && nodes[0].constVal.IsNull() {
		return evalBatchNode(ctx, nodes[1], chunk, sel, mem, ectx, rc)
	}
	n := logicalCount(chunk, sel)
	var (
		results []record.Value
		remSel  []uint32
		remIdx  []int
		nextSel []uint32
		nextIdx []int
		init    bool
		firstLV *Vector
	)
	for nodeIdx, ch := range nodes {
		if init && len(remSel) == 0 {
			break
		}
		if ch.hasConst && ch.constVal.IsNull() {
			continue
		}
		evalSel := remSel
		if !init {
			evalSel = sel
		}
		cv, err := evalBatchNode(ctx, ch, chunk, evalSel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		if !init {
			if !hasOutHint && nodeIdx == 0 {
				hasNull := false
				for i := range cv.Len() {
					if cv.IsNull(i) {
						hasNull = true
						break
					}
				}
				if !hasNull {
					return cv, nil
				}
				firstLV = cv
				outHint = ch.outType
			}
			cn := cv.Len()
			results = make([]record.Value, cn)
			remSel = make([]uint32, 0, cn)
			remIdx = make([]int, 0, cn)
			for i := range cn {
				if cv.IsNull(i) {
					remSel = append(remSel, uint32(physAt(sel, i)))
					remIdx = append(remIdx, i)
				} else {
					results[i] = cv.GetValue(i)
				}
			}
			if hasOutHint && ch.outType.Type != record.TypeNull {
				outHint = combineColumnTypes(outHint, cv.ColumnType())
			} else if firstLV != nil && outHint.Type == record.TypeNull {
				outHint = firstLV.ColumnType()
			}
			cv.Close()
			init = true
			continue
		}
		if !hasOutHint && firstLV != nil {
			if nodes[0].outType.Type == record.TypeNull {
				outHint = cv.ColumnType()
			} else {
				outHint = combineColumnTypes(firstLV.ColumnType(), cv.ColumnType())
			}
			firstLV = nil
		} else if ch.outType.Type != record.TypeNull {
			outHint = combineColumnTypes(outHint, cv.ColumnType())
		}
		if cap(nextSel) < len(remSel) {
			nextSel = make([]uint32, 0, len(remSel))
			nextIdx = make([]int, 0, len(remSel))
		} else {
			nextSel = nextSel[:0]
			nextIdx = nextIdx[:0]
		}
		for i := range remSel {
			if cv.IsNull(i) {
				nextSel = append(nextSel, remSel[i])
				nextIdx = append(nextIdx, remIdx[i])
			} else {
				results[remIdx[i]] = cv.GetValue(i)
			}
		}
		cv.Close()
		remSel, nextSel = nextSel, remSel
		remIdx, nextIdx = nextIdx, remIdx
	}
	if !init {
		results = make([]record.Value, n)
		for i := range results {
			results[i] = record.NullValue()
		}
		if !hasOutHint && len(nodes) > 0 {
			outHint = nodes[len(nodes)-1].outType
		}
		return buildVectorFromValues(results, outHint, mem)
	}
	for _, pos := range remIdx {
		results[pos] = record.NullValue()
	}
	return buildVectorFromValues(results, outHint, mem)
}

func evalCoalesceCallBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) < 2 {
		return nil, fmt.Errorf("%w: coalesce requires at least 2 arguments", ErrInvalidArgument)
	}
	return evalCoalesceNodesBatch(ctx, node.children, node.outType, true, chunk, sel, mem, ectx, rc)
}

func evalMathUnaryBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	fn func(float64) float64,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) != 1 {
		return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	arg, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer arg.Close()
	n := arg.Len()
	out, err := NewVector(ColumnType{Type: record.TypeFloat, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	switch arg.Type() {
	case record.TypeFloat:
		flts := arg.Floats()
		for i := range n {
			if arg.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.FloatValue(fn(flts[i])))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
	case record.TypeInt:
		ints := arg.Ints()
		for i := range n {
			if arg.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.FloatValue(fn(float64(ints[i]))))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
	default:
		if allNullVector(arg) {
			for range n {
				if err := out.AppendNull(); err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
		out.Close()
		return nil, fmt.Errorf("%w: %s requires numeric operand, got %s", record.ErrTypeMismatch, fnName, arg.Type())
	}
	return out, nil
}

func evalTextUnaryBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	fn func(string) string,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) != 1 {
		return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	arg, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer arg.Close()
	n := arg.Len()
	if arg.Type() != record.TypeText && !allNullVector(arg) {
		return nil, fmt.Errorf("%w: %s requires text, got %s", record.ErrTypeMismatch, fnName, arg.Type())
	}
	out, err := NewVector(ColumnType{Type: record.TypeText, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		if arg.IsNull(i) {
			err = out.AppendNull()
		} else {
			s := string(arg.BytesAt(i))
			if !utf8.ValidString(s) {
				out.Close()
				return nil, record.ErrInvalidUTF8
			}
			err = out.AppendValue(record.TextValue(fn(s)))
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalBatchRowwise(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	vals := make([]record.Value, n)
	rowCtx := *ectx
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rowCtx.Row = chunkRowView{chunk: chunk, physRow: physAt(sel, i)}
		v, err := evalScalarCompiled(node, &rowCtx, rc)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	return buildVectorFromValues(vals, node.outType, mem)
}

type unifiedTypeNode struct {
	known  bool
	typ    record.Type
	enumID int
	fields []unifiedTypeNode
}

func (u *unifiedTypeNode) mergeValue(v record.Value) (hetero bool) {
	if v.IsNull() {
		return false
	}
	vt := v.Type()
	if vt == record.TypeStruct {
		vFields := v.StructFields()
		if len(vFields) == 0 {
			return true
		}
		if !u.known {
			u.known = true
			u.typ = record.TypeStruct
			u.fields = make([]unifiedTypeNode, len(vFields))
			for i, fv := range vFields {
				if u.fields[i].mergeValue(fv) {
					return true
				}
			}
			return false
		}
		if u.typ != record.TypeStruct || len(u.fields) != len(vFields) {
			return true
		}
		for i, fv := range vFields {
			if u.fields[i].mergeValue(fv) {
				return true
			}
		}
		return false
	}
	if !u.known {
		u.known = true
		u.typ = vt
		return false
	}
	if u.typ == vt {
		return false
	}
	if (u.typ == record.TypeInt && vt == record.TypeFloat) ||
		(u.typ == record.TypeFloat && vt == record.TypeInt) {
		u.typ = record.TypeFloat
		return false
	}
	return true
}

func (u *unifiedTypeNode) toColumnType(hint ColumnType) (ColumnType, bool) {
	if !u.known {
		if IsStorableColumnType(hint) {
			hint.Nullable = true
			return hint, true
		}
		return ColumnType{Type: record.TypeBool, Nullable: true}, true
	}
	if u.typ == record.TypeStruct {
		if len(u.fields) == 0 {
			return ColumnType{}, false
		}
		sf := make([]ColumnType, len(u.fields))
		for i := range u.fields {
			var fHint ColumnType
			if i < len(hint.StructFields) {
				fHint = hint.StructFields[i]
			}
			ct, ok := u.fields[i].toColumnType(fHint)
			if !ok {
				return ColumnType{}, false
			}
			sf[i] = ct
		}
		return ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}, true
	}
	enumID := u.enumID
	if enumID == 0 && hint.Type == u.typ {
		enumID = hint.EnumID
	}
	return ColumnType{Type: u.typ, Nullable: true, EnumID: enumID}, true
}

func widenValueToColumnType(v record.Value, target ColumnType) (record.Value, bool) {
	if v.IsNull() {
		return v, false
	}
	if target.Type == record.TypeFloat && v.Type() == record.TypeInt {
		return record.FloatValue(float64(v.Int64())), true
	}
	if target.Type == record.TypeStruct && v.Type() == record.TypeStruct {
		fields := v.StructFields()
		var out []record.Value
		for i := range fields {
			if i >= len(target.StructFields) {
				break
			}
			w, changed := widenValueToColumnType(fields[i], target.StructFields[i])
			if changed {
				if out == nil {
					out = slices.Clone(fields)
				}
				out[i] = w
			}
		}
		if out != nil {
			return record.StructValue(out), true
		}
	}
	return v, false
}

func buildVectorFromValues(vals []record.Value, hint ColumnType, mem *MemoryAccount) (*Vector, error) {
	var root unifiedTypeNode
	hetero := slices.ContainsFunc(vals, root.mergeValue)
	var target ColumnType
	if !hetero {
		var ok bool
		target, ok = root.toColumnType(hint)
		if !ok {
			hetero = true
		}
	}
	if hetero {
		out, err := NewVector(ColumnType{Type: record.TypeJSON, Nullable: true}, len(vals), mem)
		if err != nil {
			return nil, err
		}
		for _, v := range vals {
			if v.IsNull() {
				if err := out.AppendNull(); err != nil {
					out.Close()
					return nil, err
				}
				continue
			}
			raw, err := ValueToJSONBBytes(v)
			if err != nil {
				out.Close()
				return nil, err
			}
			if err := validateJSONB(raw); err != nil {
				out.Close()
				return nil, err
			}
			if err := out.appendRawVarBytes(raw); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	target.Nullable = true
	out, err := NewVector(target, len(vals), mem)
	if err != nil {
		return nil, err
	}
	for _, v := range vals {
		if v.IsNull() {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		w, _ := widenValueToColumnType(v, target)
		if err := out.AppendValue(w); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func allNullVector(v *Vector) bool {
	if v == nil || v.Len() == 0 {
		return true
	}
	if v.allValid {
		return false
	}
	for i := range v.Len() {
		if !v.IsNull(i) {
			return false
		}
	}
	return true
}
