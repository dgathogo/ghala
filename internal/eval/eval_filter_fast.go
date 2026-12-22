package eval

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func directColVector(n *evalNode, chunk *Chunk) (*Vector, int, bool) {
	ref, ok := n.expr.(*ir.ColumnRef)
	if !ok || len(ref.Path) != 0 || ref.Index < 0 || ref.Index >= len(chunk.Cols) {
		return nil, 0, false
	}
	col := chunk.Cols[ref.Index]
	enumID := nodeEnumID(n)
	if enumID == 0 {
		enumID = col.ColumnType().EnumID
	}
	return col, enumID, true
}

func resolveConstOrParam(n *evalNode, ectx *EvalContext) (record.Value, int, bool) {
	if n.hasConst {
		return n.constVal, nodeEnumID(n), true
	}
	if p, ok := n.expr.(*ir.Param); ok && ectx != nil {
		v, err := coerceParamValue(p, ectx.Params)
		if err != nil {
			return record.Value{}, 0, false
		}
		return v, nodeEnumID(n), true
	}
	return record.Value{}, 0, false
}

func textPredMatchBytes(fnName string, hay, needle []byte) bool {
	switch fnName {
	case "std.text.contains":
		return bytes.Contains(hay, needle)
	case "std.text.starts_with":
		return bytes.HasPrefix(hay, needle)
	case "std.text.ends_with":
		return bytes.HasSuffix(hay, needle)
	default:
		return false
	}
}

func matchColVecScalarRow(
	colVec *Vector,
	phys int,
	op token.Type,
	rhs record.Value,
) (bool, bool) {
	if colVec.IsNull(phys) || rhs.IsNull() {
		return false, false
	}
	switch colVec.Type() {
	case record.TypeInt, record.TypeDate, record.TypeTime:
		var rv int64
		switch colVec.Type() {
		case record.TypeInt:
			rv = rhs.Int64()
		case record.TypeDate:
			rv = int64(rhs.DateDays())
		case record.TypeTime:
			rv = rhs.TimeNanos()
		}
		return cmpOrdered(op, colVec.Ints()[phys], rv), true
	case record.TypeEnum:
		return cmpOrdered(op, colVec.Ints()[phys], int64(rhs.Enum())), true
	case record.TypeFloat:
		c := valcmp.CompareFloat64(colVec.Floats()[phys], rhs.Float64())
		return cmpResultToBool(op, c), true
	case record.TypeBool:
		return cmpBool(op, colVec.Bools()[phys], rhs.Bool()), true
	case record.TypeTimestamp:
		rs, rn := rhs.Timestamp()
		c := cmp.Or(cmp.Compare(colVec.Ints()[phys], rs), cmp.Compare(colVec.Nanos()[phys], rn))
		return cmpResultToBool(op, c), true
	case record.TypeText:
		b := colVec.BytesAt(phys)
		s := rhs.Text()
		switch op {
		case token.TokenEq:
			return string(b) == s, true
		case token.TokenNeq:
			return string(b) != s, true
		default:
			return cmpResultToBool(op, compareBytesString(b, s)), true
		}
	case record.TypeBlob:
		return cmpBytes(op, colVec.BytesAt(phys), rhs.Bytes()), true
	default:
		return false, false
	}
}

func isScalarComparableForFastPath(colVec *Vector, colEnumID int, rhs record.Value, rhsEnumID int) bool {
	ct := colVec.Type()
	switch ct {
	case record.TypeInt, record.TypeFloat, record.TypeText, record.TypeBlob,
		record.TypeDate, record.TypeTime, record.TypeTimestamp, record.TypeBool:
		return rhs.IsNull() || (!rhs.IsToast() && rhs.Type() == ct)
	case record.TypeEnum:
		if rhs.IsNull() {
			return true
		}
		if rhs.IsToast() || rhs.Type() != record.TypeEnum {
			return false
		}
		return colEnumID == 0 || rhsEnumID == 0 || colEnumID == rhsEnumID
	default:
		return false
	}
}

func extractDirectColScalarCompare(
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	ectx *EvalContext,
) (*Vector, token.Type, record.Value, bool) {
	if len(node.children) != 2 {
		return nil, 0, record.Value{}, false
	}
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		if colVec, colEnumID, ok := directColVector(node.children[0], chunk); ok {
			if rhs, rhsEnumID, rok := resolveConstOrParam(node.children[1], ectx); rok {
				if isScalarComparableForFastPath(colVec, colEnumID, rhs, rhsEnumID) {
					return colVec, op, rhs, true
				}
			}
		}
		if colVec, colEnumID, ok := directColVector(node.children[1], chunk); ok {
			if rhs, rhsEnumID, rok := resolveConstOrParam(node.children[0], ectx); rok {
				if isScalarComparableForFastPath(colVec, colEnumID, rhs, rhsEnumID) {
					return colVec, token.FlipCompare(op), rhs, true
				}
			}
		}
	}
	return nil, 0, record.Value{}, false
}

func tryEvalColScalarBinaryBatch(
	ctx context.Context,
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
) (*Vector, bool, error) {
	colVec, normOp, rhs, ok := extractDirectColScalarCompare(node, op, chunk, ectx)
	if !ok {
		return nil, false, nil
	}
	n := logicalCount(chunk, sel)
	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, true, err
	}
	if rhs.IsNull() {
		for i := range n {
			if ctx != nil && i&63 == 0 {
				if err := ctx.Err(); err != nil {
					out.Close()
					return nil, true, err
				}
			}
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		return out, true, nil
	}
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		matched, valid := matchColVecScalarRow(colVec, phys, normOp, rhs)
		var aerr error
		if !valid {
			aerr = out.AppendNull()
		} else {
			aerr = out.AppendValue(record.BoolValue(matched))
		}
		if aerr != nil {
			out.Close()
			return nil, true, aerr
		}
	}
	return out, true, nil
}

func evalTextPredBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, bool, error) {
	n := logicalCount(chunk, sel)
	if colVec, _, ok := directColVector(node.children[1], chunk); ok && colVec.Type() == record.TypeText {
		if subVal, _, rok := resolveConstOrParam(node.children[0], ectx); rok &&
			!subVal.IsToast() && !subVal.IsNull() &&
			subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text()) {
			out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
			if err != nil {
				return nil, true, err
			}
			needleStr := subVal.Text()
			var stackBuf [64]byte
			var needleBytes []byte
			if len(needleStr) <= len(stackBuf) {
				needleBytes = stackBuf[:copy(stackBuf[:], needleStr)]
			} else {
				needleBytes = []byte(needleStr)
			}
			for i := range n {
				if ctx != nil && i&63 == 0 {
					if err := ctx.Err(); err != nil {
						out.Close()
						return nil, true, err
					}
				}
				phys := physAt(sel, i)
				if colVec.IsNull(phys) {
					if err := out.AppendNull(); err != nil {
						out.Close()
						return nil, true, err
					}
					continue
				}
				hb := colVec.BytesAt(phys)
				if !utf8.Valid(hb) {
					out.Close()
					return nil, true, record.ErrInvalidUTF8
				}
				if err := out.AppendValue(record.BoolValue(textPredMatchBytes(fnName, hb, needleBytes))); err != nil {
					out.Close()
					return nil, true, err
				}
			}
			return out, true, nil
		}
	}

	lv, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, true, err
	}
	defer lv.Close()
	rv, err := evalBatchNode(ctx, node.children[1], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, true, err
	}
	defer rv.Close()

	if lv.Type() != record.TypeText || rv.Type() != record.TypeText {
		return nil, false, nil
	}
	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, true, err
	}
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		if lv.IsNull(i) || rv.IsNull(i) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
			continue
		}
		lb, rb := lv.BytesAt(i), rv.BytesAt(i)
		if !utf8.Valid(lb) || !utf8.Valid(rb) {
			out.Close()
			return nil, true, record.ErrInvalidUTF8
		}
		if err := out.AppendValue(record.BoolValue(textPredMatchBytes(fnName, rb, lb))); err != nil {
			out.Close()
			return nil, true, err
		}
	}
	return out, true, nil
}

func isFusibleFilterNode(node *evalNode, chunk *Chunk, ectx *EvalContext) bool {
	if node == nil {
		return false
	}
	if node.hasConst {
		return !node.constVal.IsToast() && (node.constVal.IsNull() || node.constVal.Type() == record.TypeBool)
	}
	switch ex := node.expr.(type) {
	case *ir.IsNull:
		_, _, ok := directColVector(node.children[0], chunk)
		return ok
	case *ir.Binary:
		if ex.Op == token.TokenAnd {
			return len(node.children) == 2 &&
				isFusibleFilterNode(node.children[0], chunk, ectx) &&
				isFusibleFilterNode(node.children[1], chunk, ectx) &&
				(!fusibleFilterCanError(node.children[1]) || isNonNullFilterNode(node.children[0]))
		}
		if ex.Op == token.TokenTilde && len(node.children) == 2 {
			colVec, _, ok := directColVector(node.children[0], chunk)
			if !ok || colVec.Type() != record.TypeText {
				return false
			}
			subVal, _, rok := resolveConstOrParam(node.children[1], ectx)
			return rok && !subVal.IsToast() && !subVal.IsNull() &&
				subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text())
		}
		_, _, _, ok := extractDirectColScalarCompare(node, ex.Op, chunk, ectx)
		return ok
	case *ir.Call:
		if ex.Func == "std.and" && len(node.children) == 2 {
			return isFusibleFilterNode(node.children[0], chunk, ectx) &&
				isFusibleFilterNode(node.children[1], chunk, ectx) &&
				(!fusibleFilterCanError(node.children[1]) || isNonNullFilterNode(node.children[0]))
		}
		if op, ok := ir.StdBinaryOp(ex.Func); ok && len(node.children) == 2 {
			_, _, _, cmpOK := extractDirectColScalarCompare(node, op, chunk, ectx)
			return cmpOK
		}
		if _, ok := textPredFuncs[ex.Func]; ok && len(node.children) == 2 {
			colVec, _, cok := directColVector(node.children[1], chunk)
			if !cok || colVec.Type() != record.TypeText {
				return false
			}
			subVal, _, rok := resolveConstOrParam(node.children[0], ectx)
			return rok && !subVal.IsToast() && !subVal.IsNull() &&
				subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text())
		}
		if ex.Func == "std.in" && node.inSet != nil && len(node.children) == 2 {
			colVec, enumID, ok := directColVector(node.children[1], chunk)
			if !ok {
				return false
			}
			set := node.inSet
			if set.kind == inSetEmpty || set.kind == inSetAllNull {
				return true
			}
			return set.checkCompatibleType(colVec.Type(), enumID) == nil
		}
	}
	return false
}

func fusibleFilterCanError(node *evalNode) bool {
	if node == nil || node.hasConst {
		return false
	}
	switch ex := node.expr.(type) {
	case *ir.Binary:
		if ex.Op == token.TokenAnd && len(node.children) == 2 {
			return fusibleFilterCanError(node.children[0]) || fusibleFilterCanError(node.children[1])
		}
		return ex.Op == token.TokenTilde
	case *ir.Call:
		if ex.Func == "std.and" && len(node.children) == 2 {
			return fusibleFilterCanError(node.children[0]) || fusibleFilterCanError(node.children[1])
		}
		_, ok := textPredFuncs[ex.Func]
		return ok
	}
	return false
}

func isNonNullFilterNode(node *evalNode) bool {
	if node == nil {
		return false
	}
	if node.hasConst {
		return !node.constVal.IsToast() && !node.constVal.IsNull() && node.constVal.Type() == record.TypeBool
	}
	switch ex := node.expr.(type) {
	case *ir.IsNull:
		return true
	case *ir.Binary:
		return ex.Op == token.TokenAnd && len(node.children) == 2 &&
			isNonNullFilterNode(node.children[0]) && isNonNullFilterNode(node.children[1])
	case *ir.Call:
		return ex.Func == "std.and" && len(node.children) == 2 &&
			isNonNullFilterNode(node.children[0]) && isNonNullFilterNode(node.children[1])
	}
	return false
}

func tryEvalFilterNode(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, bool, error) {
	if !isFusibleFilterNode(node, chunk, ectx) {
		return nil, false, nil
	}
	return evalFusibleFilterNode(ctx, node, chunk, sel, dstSel, ectx)
}

func evalFusibleFilterNode(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, bool, error) {
	n := logicalCount(chunk, sel)
	out := dstSel[:0]

	if node.hasConst {
		if node.constVal.IsNull() || !node.constVal.Bool() {
			return out, true, nil
		}
		for i := range n {
			out = append(out, uint32(physAt(sel, i)))
		}
		return out, true, nil
	}

	switch ex := node.expr.(type) {
	case *ir.IsNull:
		colVec, _, _ := directColVector(node.children[0], chunk)
		for i := range n {
			if ctx != nil && i&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
			}
			phys := physAt(sel, i)
			v := colVec.IsNull(phys)
			if ex.Not {
				v = !v
			}
			if v {
				out = append(out, uint32(phys))
			}
		}
		return out, true, nil
	case *ir.Binary:
		if ex.Op == token.TokenAnd {
			leftOut, _, err := evalFusibleFilterNode(ctx, node.children[0], chunk, sel, out, ectx)
			if err != nil {
				return nil, true, err
			}
			if len(leftOut) == 0 {
				return leftOut, true, nil
			}
			return evalFusibleFilterNode(ctx, node.children[1], chunk, leftOut, leftOut[:0], ectx)
		}
		if ex.Op == token.TokenTilde {
			colVec, _, _ := directColVector(node.children[0], chunk)
			subVal, _, _ := resolveConstOrParam(node.children[1], ectx)
			return filterTextBytesPred(ctx, colVec, chunk, sel, out, "std.text.contains", subVal.Text())
		}
		return filterColScalarCompare(ctx, node, ex.Op, chunk, sel, out, ectx)
	case *ir.Call:
		if ex.Func == "std.and" {
			leftOut, _, err := evalFusibleFilterNode(ctx, node.children[0], chunk, sel, out, ectx)
			if err != nil {
				return nil, true, err
			}
			if len(leftOut) == 0 {
				return leftOut, true, nil
			}
			return evalFusibleFilterNode(ctx, node.children[1], chunk, leftOut, leftOut[:0], ectx)
		}
		if op, ok := ir.StdBinaryOp(ex.Func); ok {
			return filterColScalarCompare(ctx, node, op, chunk, sel, out, ectx)
		}
		if _, ok := textPredFuncs[ex.Func]; ok {
			colVec, _, _ := directColVector(node.children[1], chunk)
			subVal, _, _ := resolveConstOrParam(node.children[0], ectx)
			return filterTextBytesPred(ctx, colVec, chunk, sel, out, ex.Func, subVal.Text())
		}
		if ex.Func == "std.in" {
			return filterCompiledInSet(ctx, node.inSet, node.children[1], chunk, sel, out)
		}
	}
	return nil, false, nil
}

func filterColScalarCompare(
	ctx context.Context,
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, bool, error) {
	colVec, normOp, rhs, ok := extractDirectColScalarCompare(node, op, chunk, ectx)
	if !ok {
		return nil, false, nil
	}
	out := dstSel[:0]
	if rhs.IsNull() {
		return out, true, nil
	}
	n := logicalCount(chunk, sel)
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if matched, valid := matchColVecScalarRow(colVec, phys, normOp, rhs); valid && matched {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func filterTextBytesPred(
	ctx context.Context,
	colVec *Vector,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	fnName string,
	needleStr string,
) ([]uint32, bool, error) {
	var stackBuf [64]byte
	var needleBytes []byte
	if len(needleStr) <= len(stackBuf) {
		needleBytes = stackBuf[:copy(stackBuf[:], needleStr)]
	} else {
		needleBytes = []byte(needleStr)
	}
	out := dstSel[:0]
	n := logicalCount(chunk, sel)
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if colVec.IsNull(phys) {
			continue
		}
		hb := colVec.BytesAt(phys)
		if !utf8.Valid(hb) {
			return nil, true, record.ErrInvalidUTF8
		}
		if textPredMatchBytes(fnName, hb, needleBytes) {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func filterCompiledInSet(
	ctx context.Context,
	set *compiledInSet,
	needleNode *evalNode,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
) ([]uint32, bool, error) {
	colVec, _, _ := directColVector(needleNode, chunk)
	out := dstSel[:0]
	if set.kind == inSetEmpty || set.kind == inSetAllNull {
		return out, true, nil
	}
	n := logicalCount(chunk, sel)
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if colVec.IsNull(phys) {
			continue
		}
		if set.containsVectorRow(colVec, phys) {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func compileInSet(collNode *evalNode) *compiledInSet {
	if _, ok := collNode.expr.(*ir.Array); !ok {
		return nil
	}
	if len(collNode.children) == 0 {
		return &compiledInSet{kind: inSetEmpty}
	}

	var kind inSetKind
	hasNull := false
	enumID := 0
	hasNonNull := false
	set := &compiledInSet{}

	for _, itemNode := range collNode.children {
		if !itemNode.hasConst || itemNode.constVal.IsToast() {
			return nil
		}
		v := itemNode.constVal
		if v.IsNull() {
			hasNull = true
			continue
		}

		var itemKind inSetKind
		switch v.Type() {
		case record.TypeBool:
			itemKind = inSetBool
		case record.TypeInt, record.TypeFloat:
			itemKind = inSetNumeric
		case record.TypeText:
			itemKind = inSetText
		case record.TypeBlob:
			itemKind = inSetBlob
		case record.TypeDate:
			itemKind = inSetDate
		case record.TypeTime:
			itemKind = inSetTime
		case record.TypeTimestamp:
			itemKind = inSetTimestamp
		case record.TypeUUID:
			itemKind = inSetUUID
		case record.TypeEnum:
			itemKind = inSetEnum
		default:
			return nil
		}

		if !hasNonNull {
			kind = itemKind
			enumID = nodeEnumID(itemNode)
			hasNonNull = true
			set.kind = kind
			set.enumID = enumID
		} else {
			if itemKind != kind {
				return nil
			}
			if kind == inSetEnum && nodeEnumID(itemNode) != enumID {
				return nil
			}
		}

		switch v.Type() {
		case record.TypeBool:
			if v.Bool() {
				set.hasTrue = true
			} else {
				set.hasFalse = true
			}
		case record.TypeInt:
			if set.intSet == nil {
				set.intSet = make(map[int64]struct{}, len(collNode.children))
			}
			set.intSet[v.Int64()] = struct{}{}
		case record.TypeFloat:
			f := v.Float64()
			if exact, ok := valcmp.FloatAsExactInt64(f); ok {
				if set.intSet == nil {
					set.intSet = make(map[int64]struct{}, len(collNode.children))
				}
				set.intSet[exact] = struct{}{}
			} else {
				if set.floatSet == nil {
					set.floatSet = make(map[uint64]struct{}, len(collNode.children))
				}
				var bits uint64
				if math.IsNaN(f) {
					bits = record.CanonicalNaNBits
				} else {
					bits = math.Float64bits(f)
				}
				set.floatSet[bits] = struct{}{}
			}
		case record.TypeText:
			if set.textSet == nil {
				set.textSet = make(map[string]struct{}, len(collNode.children))
			}
			set.textSet[v.Text()] = struct{}{}
		case record.TypeBlob:
			if set.textSet == nil {
				set.textSet = make(map[string]struct{}, len(collNode.children))
			}
			set.textSet[string(v.Bytes())] = struct{}{}
		case record.TypeDate:
			if set.dateSet == nil {
				set.dateSet = make(map[int32]struct{}, len(collNode.children))
			}
			set.dateSet[v.DateDays()] = struct{}{}
		case record.TypeTime:
			if set.intSet == nil {
				set.intSet = make(map[int64]struct{}, len(collNode.children))
			}
			set.intSet[v.TimeNanos()] = struct{}{}
		case record.TypeTimestamp:
			if set.tsSet == nil {
				set.tsSet = make(map[tsKey]struct{}, len(collNode.children))
			}
			sec, nsec := v.Timestamp()
			set.tsSet[tsKey{sec: sec, nsec: nsec}] = struct{}{}
		case record.TypeUUID:
			if set.uuidSet == nil {
				set.uuidSet = make(map[[16]byte]struct{}, len(collNode.children))
			}
			set.uuidSet[v.UUID()] = struct{}{}
		case record.TypeEnum:
			if set.enumSet == nil {
				set.enumSet = make(map[int16]struct{}, len(collNode.children))
			}
			set.enumSet[v.Enum()] = struct{}{}
		}
	}

	if !hasNonNull {
		return &compiledInSet{kind: inSetAllNull, hasNull: true}
	}
	set.hasNull = hasNull
	return set
}

func (s *compiledInSet) result(hit bool) record.Value {
	if hit {
		return record.BoolValue(true)
	}
	if s.hasNull {
		return record.NullValue()
	}
	return record.BoolValue(false)
}

func (s *compiledInSet) containsFloat(f float64) bool {
	if exact, ok := valcmp.FloatAsExactInt64(f); ok {
		_, hit := s.intSet[exact]
		return hit
	}
	var bits uint64
	if math.IsNaN(f) {
		bits = record.CanonicalNaNBits
	} else {
		bits = math.Float64bits(f)
	}
	_, hit := s.floatSet[bits]
	return hit
}

func (s *compiledInSet) containsVectorRow(vec *Vector, rowIdx int) bool {
	switch s.kind {
	case inSetBool:
		if vec.bools[rowIdx] {
			return s.hasTrue
		}
		return s.hasFalse
	case inSetNumeric:
		if vec.Type() == record.TypeInt {
			_, hit := s.intSet[vec.ints[rowIdx]]
			return hit
		}
		return s.containsFloat(vec.floats[rowIdx])
	case inSetText, inSetBlob:
		_, hit := s.textSet[string(vec.BytesAt(rowIdx))]
		return hit
	case inSetDate:
		_, hit := s.dateSet[int32(vec.ints[rowIdx])]
		return hit
	case inSetTime:
		_, hit := s.intSet[vec.ints[rowIdx]]
		return hit
	case inSetTimestamp:
		_, hit := s.tsSet[tsKey{sec: vec.ints[rowIdx], nsec: vec.nanos[rowIdx]}]
		return hit
	case inSetUUID:
		var u [16]byte
		start := rowIdx * 16
		copy(u[:], vec.data[start:start+16])
		_, hit := s.uuidSet[u]
		return hit
	case inSetEnum:
		_, hit := s.enumSet[int16(vec.ints[rowIdx])]
		return hit
	default:
		return false
	}
}

func (s *compiledInSet) checkCompatibleType(nt record.Type, needleEnumID int) error {
	switch s.kind {
	case inSetEmpty, inSetAllNull:
		return nil
	case inSetBool:
		if nt == record.TypeBool {
			return nil
		}
	case inSetNumeric:
		if nt == record.TypeInt || nt == record.TypeFloat {
			return nil
		}
	case inSetText:
		if nt == record.TypeText {
			return nil
		}
	case inSetBlob:
		if nt == record.TypeBlob {
			return nil
		}
	case inSetDate:
		if nt == record.TypeDate {
			return nil
		}
	case inSetTime:
		if nt == record.TypeTime {
			return nil
		}
	case inSetTimestamp:
		if nt == record.TypeTimestamp {
			return nil
		}
	case inSetUUID:
		if nt == record.TypeUUID {
			return nil
		}
	case inSetEnum:
		if nt == record.TypeEnum {
			if needleEnumID != 0 && s.enumID != 0 && needleEnumID != s.enumID {
				return fmt.Errorf("%w: enum ID %d != %d", record.ErrTypeMismatch, needleEnumID, s.enumID)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: cannot compare %s in std.in", record.ErrTypeMismatch, nt)
}

func (s *compiledInSet) evalScalar(needleEnumID int, needle record.Value) (record.Value, error) {
	if s.kind == inSetEmpty {
		return record.BoolValue(false), nil
	}
	if s.kind == inSetAllNull || needle.IsNull() {
		return record.NullValue(), nil
	}
	if err := s.checkCompatibleType(needle.Type(), needleEnumID); err != nil {
		return record.Value{}, err
	}
	var hit bool
	switch s.kind {
	case inSetBool:
		if needle.Bool() {
			hit = s.hasTrue
		} else {
			hit = s.hasFalse
		}
	case inSetNumeric:
		if needle.Type() == record.TypeInt {
			_, hit = s.intSet[needle.Int64()]
		} else {
			hit = s.containsFloat(needle.Float64())
		}
	case inSetText:
		_, hit = s.textSet[needle.Text()]
	case inSetBlob:
		_, hit = s.textSet[string(needle.Bytes())]
	case inSetDate:
		_, hit = s.dateSet[needle.DateDays()]
	case inSetTime:
		_, hit = s.intSet[needle.TimeNanos()]
	case inSetTimestamp:
		sec, nsec := needle.Timestamp()
		_, hit = s.tsSet[tsKey{sec: sec, nsec: nsec}]
	case inSetUUID:
		_, hit = s.uuidSet[needle.UUID()]
	case inSetEnum:
		_, hit = s.enumSet[needle.Enum()]
	}
	return s.result(hit), nil
}

func evalInCallBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	set := node.inSet
	needleNode := node.children[1]
	n := logicalCount(chunk, sel)
	if n == 0 {
		return NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, 0, mem)
	}

	var nv *Vector
	directCol := false
	if ref, ok := needleNode.expr.(*ir.ColumnRef); ok && len(ref.Path) == 0 {
		if ref.Index < 0 || ref.Index >= len(chunk.Cols) {
			return nil, ErrRowOutOfBounds
		}
		nv = chunk.Cols[ref.Index]
		directCol = true
	} else if needleNode.outType.Type == record.TypeNull {
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	} else {
		var err error
		nv, err = evalBatchNode(ctx, needleNode, chunk, sel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		defer nv.Close()
	}

	out, err := NewVector(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}

	if set.kind == inSetEmpty {
		for range n {
			if err := out.AppendValue(record.BoolValue(false)); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	if set.kind == inSetAllNull {
		for range n {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	nt := nv.Type()
	needleEnumID := nodeEnumID(needleNode)
	if needleEnumID == 0 {
		needleEnumID = nv.ColumnType().EnumID
	}
	if typeErr := set.checkCompatibleType(nt, needleEnumID); typeErr != nil {
		for i := range n {
			rowIdx := i
			if directCol {
				rowIdx = physAt(sel, i)
			}
			if !nv.IsNull(rowIdx) {
				out.Close()
				return nil, typeErr
			}
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		rowIdx := i
		if directCol {
			rowIdx = physAt(sel, i)
		}
		if nv.IsNull(rowIdx) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		if set.containsVectorRow(nv, rowIdx) {
			err = out.AppendValue(record.BoolValue(true))
		} else if set.hasNull {
			err = out.AppendNull()
		} else {
			err = out.AppendValue(record.BoolValue(false))
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}
