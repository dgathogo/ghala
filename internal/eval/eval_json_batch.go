package eval

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func compiledJSONGetCol(node *evalNode, chunk *Chunk) (*Vector, jsonb.CompiledPath, bool) {
	ex, ok := node.expr.(*ir.Call)
	if !ok || ex.Func != "std.json.get" || len(node.children) != 2 || !node.hasJSONPath || node.jsonPathErr != nil {
		return nil, jsonb.CompiledPath{}, false
	}
	docCol, ok := node.children[1].expr.(*ir.ColumnRef)
	if !ok || len(docCol.Path) != 0 || docCol.Index < 0 || docCol.Index >= len(chunk.Cols) {
		return nil, jsonb.CompiledPath{}, false
	}
	docVec := chunk.Cols[docCol.Index]
	if docVec.Type() != record.TypeJSON {
		return nil, jsonb.CompiledPath{}, false
	}
	return docVec, node.jsonPath, true
}

func allocTypedNullableVector(typ record.Type, capRows, nullPrefix int, mem *MemoryAccount) (*Vector, error) {
	out, err := NewVector(ColumnType{Type: typ, Nullable: true}, capRows, mem)
	if err != nil {
		return nil, err
	}
	for range nullPrefix {
		if err := out.AppendNull(); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func widenIntVectorToFloat(src *Vector, capRows int, mem *MemoryAccount) (*Vector, error) {
	dst, err := NewVector(ColumnType{Type: record.TypeFloat, Nullable: true}, capRows, mem)
	if err != nil {
		return nil, err
	}
	n := src.Len()
	ints := src.Ints()
	for i := range n {
		var aerr error
		if src.IsNull(i) {
			aerr = dst.AppendNull()
		} else {
			aerr = dst.AppendValue(record.FloatValue(float64(ints[i])))
		}
		if aerr != nil {
			dst.Close()
			return nil, aerr
		}
	}
	return dst, nil
}

func evalJSONGetBatch(
	ctx context.Context,
	node *evalNode,
	docVec *Vector,
	cp jsonb.CompiledPath,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	var out *Vector
	outKind := record.TypeNull
	nullPrefix := 0

	appendNull := func() error {
		if out == nil {
			nullPrefix++
			return nil
		}
		return out.AppendNull()
	}

	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		phys := physAt(sel, i)
		if docVec.IsNull(phys) {
			if err := appendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		rawElem, err := jsonb.GetCompiledPath(docVec.BytesAt(phys), cp)
		if err != nil {
			out.Close()
			return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		if len(rawElem) == 0 || jsonb.Type(rawElem[0]) == jsonb.TypeNull {
			if len(rawElem) > 1 {
				out.Close()
				return nil, record.ErrInvalidJSONB
			}
			if err := appendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}

		switch jsonb.Type(rawElem[0]) {
		case jsonb.TypeTrue, jsonb.TypeFalse:
			if len(rawElem) != 1 {
				out.Close()
				return nil, record.ErrInvalidJSONB
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeBool, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeBool
			} else if outKind != record.TypeBool {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(record.BoolValue(jsonb.Type(rawElem[0]) == jsonb.TypeTrue)); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeInt64:
			iv, err := decodeJSONBInt64(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeInt, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeInt
			}
			switch outKind {
			case record.TypeInt:
				err = out.AppendValue(record.IntValue(iv))
			case record.TypeFloat:
				err = out.AppendValue(record.FloatValue(float64(iv)))
			default:
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeNumber:
			f, err := decodeJSONBFloat64(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeFloat, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeFloat
			} else if outKind == record.TypeInt {
				widened, werr := widenIntVectorToFloat(out, n, mem)
				out.Close()
				if werr != nil {
					return nil, werr
				}
				out = widened
				outKind = record.TypeFloat
			} else if outKind != record.TypeFloat {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(record.FloatValue(f)); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeString:
			sBytes, err := decodeJSONBStringBytes(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeText, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeText
			} else if outKind != record.TypeText {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.appendRawVarBytes(sBytes); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeArray, jsonb.TypeObject:
			jv, err := record.JSONBValue(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeJSON, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeJSON
			} else if outKind != record.TypeJSON {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(jv); err != nil {
				out.Close()
				return nil, err
			}
		default:
			out.Close()
			return nil, record.ErrInvalidJSONB
		}
	}

	if out == nil {
		return allocTypedNullableVector(record.TypeBool, n, n, mem)
	}
	return out, nil
}

func tryEvalJSONGetCompareBatch(
	ctx context.Context,
	node *evalNode,
	ex *ir.Binary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
) (*Vector, bool, error) {
	switch ex.Op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return nil, false, nil
	}

	op := ex.Op
	var docVec *Vector
	var cp jsonb.CompiledPath
	var other *evalNode
	if v, c, ok := compiledJSONGetCol(node.children[0], chunk); ok {
		docVec, cp, other = v, c, node.children[1]
	} else if v, c, ok := compiledJSONGetCol(node.children[1], chunk); ok {
		docVec, cp, other = v, c, node.children[0]
		op = token.FlipCompare(op)
	} else {
		return nil, false, nil
	}

	rhsVal, _, ok := resolveConstOrParam(other, ectx)
	if !ok {
		return nil, false, nil
	}

	if rhsVal.IsToast() {
		return nil, false, nil
	}
	if !rhsVal.IsNull() {
		switch rhsVal.Type() {
		case record.TypeText, record.TypeInt, record.TypeFloat, record.TypeBool:
		default:
			return nil, false, nil
		}
	}

	n := logicalCount(chunk, sel)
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
		phys := physAt(sel, i)
		if docVec.IsNull(phys) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
			continue
		}
		rawElem, err := jsonb.GetCompiledPath(docVec.BytesAt(phys), cp)
		if err != nil {
			out.Close()
			return nil, true, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		tri, err := compareJSONBElemToScalar(op, rawElem, rhsVal)
		if err != nil {
			out.Close()
			return nil, true, err
		}
		var aerr error
		if tri == valcmp.TriUnknown {
			aerr = out.AppendNull()
		} else {
			aerr = out.AppendValue(record.BoolValue(tri == valcmp.TriTrue))
		}
		if aerr != nil {
			out.Close()
			return nil, true, aerr
		}
	}
	return out, true, nil
}

func boolToTriBool(b bool) valcmp.TriBool {
	if b {
		return valcmp.TriTrue
	}
	return valcmp.TriFalse
}

func cmpResultToTriBool(op token.Type, c int) valcmp.TriBool {
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return boolToTriBool(cmpResultToBool(op, c))
	default:
		return valcmp.TriUnknown
	}
}

func dynamicCrossTypeTri(op token.Type) valcmp.TriBool {
	switch op {
	case token.TokenEq:
		return valcmp.TriFalse
	case token.TokenNeq:
		return valcmp.TriTrue
	default:
		return valcmp.TriUnknown
	}
}

func compareJSONBElemToScalar(op token.Type, rawElem []byte, rhs record.Value) (valcmp.TriBool, error) {
	if len(rawElem) == 0 || jsonb.Type(rawElem[0]) == jsonb.TypeNull {
		if len(rawElem) > 1 {
			return valcmp.TriUnknown, record.ErrInvalidJSONB
		}
		return valcmp.TriUnknown, nil
	}
	switch jsonb.Type(rawElem[0]) {
	case jsonb.TypeTrue, jsonb.TypeFalse:
		if len(rawElem) != 1 {
			return valcmp.TriUnknown, record.ErrInvalidJSONB
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		if rhs.Type() != record.TypeBool {
			return dynamicCrossTypeTri(op), nil
		}
		b := jsonb.Type(rawElem[0]) == jsonb.TypeTrue
		rb := rhs.Bool()
		var c int
		if b != rb {
			if b {
				c = 1
			} else {
				c = -1
			}
		}
		return cmpResultToTriBool(op, c), nil
	case jsonb.TypeInt64:
		iv, err := decodeJSONBInt64(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		switch rhs.Type() {
		case record.TypeInt:
			return cmpResultToTriBool(op, cmp.Compare(iv, rhs.Int64())), nil
		case record.TypeFloat:
			return compareScalarTriViaValcmp(op, record.IntValue(iv), rhs)
		default:
			return dynamicCrossTypeTri(op), nil
		}
	case jsonb.TypeNumber:
		f, err := decodeJSONBFloat64(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		switch rhs.Type() {
		case record.TypeInt, record.TypeFloat:
			return compareScalarTriViaValcmp(op, record.FloatValue(f), rhs)
		default:
			return dynamicCrossTypeTri(op), nil
		}
	case jsonb.TypeString:
		sBytes, err := decodeJSONBStringBytes(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		if rhs.Type() != record.TypeText {
			return dynamicCrossTypeTri(op), nil
		}
		rhsText := rhs.Text()
		switch op {
		case token.TokenEq:
			return boolToTriBool(string(sBytes) == rhsText), nil
		case token.TokenNeq:
			return boolToTriBool(string(sBytes) != rhsText), nil
		default:
			return cmpResultToTriBool(op, strings.Compare(string(sBytes), rhsText)), nil
		}
	case jsonb.TypeArray, jsonb.TypeObject:
		if _, err := record.JSONBValue(rawElem); err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		return dynamicCrossTypeTri(op), nil
	default:
		return valcmp.TriUnknown, record.ErrInvalidJSONB
	}
}

func compareScalarTriViaValcmp(op token.Type, lhs, rhs record.Value) (valcmp.TriBool, error) {
	res, err := evalCompareBinary(op, lhs, rhs, valcmp.CompareOptions{}, true)
	if err != nil {
		return valcmp.TriUnknown, err
	}
	if res.IsNull() {
		return valcmp.TriUnknown, nil
	}
	return boolToTriBool(res.Bool()), nil
}
