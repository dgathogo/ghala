package exec

import (
	"bytes"
	"cmp"
	"context"
	"fmt"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func directColIndex(eval *ExprEvaluator) int {
	if eval == nil || eval.root == nil {
		return -1
	}
	ref, ok := eval.root.expr.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 || ref.Index < 0 {
		return -1
	}
	return ref.Index
}

func evalOrBorrowVector(
	ctx context.Context,
	eval *ExprEvaluator,
	chunk *Chunk,
	mem *MemoryAccount,
	evalCtx *EvalContext,
) (*Vector, bool, int64, error) {
	if eval != nil && eval.root != nil {
		if colVec, _, ok := directColVector(eval.root, chunk); ok {
			return colVec, true, 0, nil
		}
	}
	vec, err := eval.EvalBatchWithContext(ctx, chunk, mem, evalCtx)
	if err != nil {
		return nil, false, 0, err
	}
	return vec, false, vec.EstimatedBytes(), nil
}

func compareBytesString(a []byte, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(a), len(b))
}

func compareVectorNulls(aNull, bNull, nullsFirst bool) (c int, resolved bool) {
	if aNull && bNull {
		return 0, true
	}
	if aNull {
		if nullsFirst {
			return -1, true
		}
		return 1, true
	}
	if bNull {
		if nullsFirst {
			return 1, true
		}
		return -1, true
	}
	return 0, false
}

func compareVectorRows(a *Vector, rowA int, b *Vector, rowB int, opts valcmp.OrderOptions) (int, error) {
	if c, resolved := compareVectorNulls(a.IsNull(rowA), b.IsNull(rowB), opts.NullsFirst); resolved {
		return c, nil
	}
	at, bt := a.Type(), b.Type()
	if (at == record.TypeInt || at == record.TypeFloat) && (bt == record.TypeInt || bt == record.TypeFloat) {
		var c int
		switch {
		case at == record.TypeInt && bt == record.TypeInt:
			c = cmp.Compare(a.Ints()[rowA], b.Ints()[rowB])
		case at == record.TypeFloat && bt == record.TypeFloat:
			c = valcmp.CompareFloat64(a.Floats()[rowA], b.Floats()[rowB])
		case at == record.TypeInt && bt == record.TypeFloat:
			c = valcmp.CompareIntFloat(a.Ints()[rowA], b.Floats()[rowB])
		default:
			c = -valcmp.CompareIntFloat(b.Ints()[rowB], a.Floats()[rowA])
		}
		if opts.Desc {
			c = -c
		}
		return c, nil
	}
	if at != bt {
		return valcmp.CompareOrder(a.GetValue(rowA), b.GetValue(rowB), opts)
	}

	var c int
	switch at {
	case record.TypeBool:
		av, bv := a.Bools()[rowA], b.Bools()[rowB]
		if av != bv {
			if !av {
				c = -1
			} else {
				c = 1
			}
		}
	case record.TypeText, record.TypeBlob, record.TypeUUID:
		c = bytes.Compare(a.BytesAt(rowA), b.BytesAt(rowB))
	case record.TypeDate, record.TypeTime:
		c = cmp.Compare(a.Ints()[rowA], b.Ints()[rowB])
	case record.TypeTimestamp:
		c = cmp.Or(cmp.Compare(a.Ints()[rowA], b.Ints()[rowB]), cmp.Compare(a.Nanos()[rowA], b.Nanos()[rowB]))
	case record.TypeEnum:
		if opts.LeftEnumID != 0 && opts.RightEnumID != 0 && opts.LeftEnumID != opts.RightEnumID {
			return 0, fmt.Errorf("%w: enum ID %d != %d", record.ErrTypeMismatch, opts.LeftEnumID, opts.RightEnumID)
		}
		c = cmp.Compare(int16(a.Ints()[rowA]), int16(b.Ints()[rowB]))
	case record.TypeStruct:
		na, nb := a.NumChildren(), b.NumChildren()
		if na != nb {
			return 0, fmt.Errorf("%w: struct field count %d != %d", record.ErrTypeMismatch, na, nb)
		}
		fieldOpts := valcmp.OrderOptions{Desc: opts.Desc, NullsFirst: opts.NullsFirst}
		for i := range na {
			fc, err := compareVectorRows(a.Child(i), rowA, b.Child(i), rowB, fieldOpts)
			if err != nil {
				return 0, err
			}
			if fc != 0 {
				return fc, nil
			}
		}
		return 0, nil
	default:
		return valcmp.CompareOrder(a.GetValue(rowA), b.GetValue(rowB), opts)
	}
	if opts.Desc {
		c = -c
	}
	return c, nil
}

func compareVectorRowToValue(a *Vector, rowA int, b record.Value, opts valcmp.OrderOptions) (int, error) {
	if c, resolved := compareVectorNulls(a.IsNull(rowA), b.IsNull(), opts.NullsFirst); resolved {
		return c, nil
	}
	at, bt := a.Type(), b.Type()
	if (at == record.TypeInt || at == record.TypeFloat) && (bt == record.TypeInt || bt == record.TypeFloat) {
		var c int
		switch {
		case at == record.TypeInt && bt == record.TypeInt:
			c = cmp.Compare(a.Ints()[rowA], b.Int64())
		case at == record.TypeFloat && bt == record.TypeFloat:
			c = valcmp.CompareFloat64(a.Floats()[rowA], b.Float64())
		case at == record.TypeInt && bt == record.TypeFloat:
			c = valcmp.CompareIntFloat(a.Ints()[rowA], b.Float64())
		default:
			c = -valcmp.CompareIntFloat(b.Int64(), a.Floats()[rowA])
		}
		if opts.Desc {
			c = -c
		}
		return c, nil
	}
	if at != bt {
		return valcmp.CompareOrder(a.GetValue(rowA), b, opts)
	}

	var c int
	switch at {
	case record.TypeBool:
		av, bv := a.Bools()[rowA], b.Bool()
		if av != bv {
			if !av {
				c = -1
			} else {
				c = 1
			}
		}
	case record.TypeText:
		c = compareBytesString(a.BytesAt(rowA), b.Text())
	case record.TypeBlob:
		c = bytes.Compare(a.BytesAt(rowA), b.Bytes())
	case record.TypeDate:
		c = cmp.Compare(int32(a.Ints()[rowA]), b.DateDays())
	case record.TypeTime:
		c = cmp.Compare(a.Ints()[rowA], b.TimeNanos())
	case record.TypeTimestamp:
		bs, bn := b.Timestamp()
		c = cmp.Or(cmp.Compare(a.Ints()[rowA], bs), cmp.Compare(a.Nanos()[rowA], bn))
	case record.TypeUUID:
		bu := b.UUID()
		c = bytes.Compare(a.BytesAt(rowA), bu[:])
	case record.TypeEnum:
		if opts.LeftEnumID != 0 && opts.RightEnumID != 0 && opts.LeftEnumID != opts.RightEnumID {
			return 0, fmt.Errorf("%w: enum ID %d != %d", record.ErrTypeMismatch, opts.LeftEnumID, opts.RightEnumID)
		}
		c = cmp.Compare(int16(a.Ints()[rowA]), b.Enum())
	case record.TypeStruct:
		fb := b.StructFields()
		na := a.NumChildren()
		if na != len(fb) {
			return 0, fmt.Errorf("%w: struct field count %d != %d", record.ErrTypeMismatch, na, len(fb))
		}
		fieldOpts := valcmp.OrderOptions{Desc: opts.Desc, NullsFirst: opts.NullsFirst}
		for i := range na {
			fc, err := compareVectorRowToValue(a.Child(i), rowA, fb[i], fieldOpts)
			if err != nil {
				return 0, err
			}
			if fc != 0 {
				return fc, nil
			}
		}
		return 0, nil
	default:
		return valcmp.CompareOrder(a.GetValue(rowA), b, opts)
	}
	if opts.Desc {
		c = -c
	}
	return c, nil
}

func equal3VLVectorRows(a *Vector, rowA int, b *Vector, rowB int, opts valcmp.CompareOptions) (bool, error) {
	if a.IsNull(rowA) || b.IsNull(rowB) {
		return false, nil
	}
	at, bt := a.Type(), b.Type()
	if at == record.TypeJSON || bt == record.TypeJSON || at == record.TypeStruct || bt == record.TypeStruct {
		eq, err := valcmp.Equal3VLWithOptions(a.GetValue(rowA), b.GetValue(rowB), opts)
		return eq == valcmp.TriTrue, err
	}
	c, err := compareVectorRows(a, rowA, b, rowB, valcmp.OrderOptions{
		LeftEnumID:  opts.LeftEnumID,
		RightEnumID: opts.RightEnumID,
	})
	if err != nil {
		return false, err
	}
	return c == 0, nil
}

func hashVectorRow(seed uint64, vec *Vector, row int) (uint64, error) {
	if vec.IsNull(row) {
		return valcmp.HashNull(valcmp.HashInit(seed)), nil
	}
	h := valcmp.HashInit(seed)
	switch vec.Type() {
	case record.TypeBool:
		return valcmp.HashBool(h, vec.Bools()[row]), nil
	case record.TypeInt:
		return valcmp.HashInt(h, vec.Ints()[row]), nil
	case record.TypeFloat:
		return valcmp.HashFloat(h, vec.Floats()[row]), nil
	case record.TypeText:
		return valcmp.HashTextBytes(h, vec.BytesAt(row)), nil
	case record.TypeBlob:
		return valcmp.HashBlobBytes(h, vec.BytesAt(row)), nil
	case record.TypeDate:
		return valcmp.HashDate(h, int32(vec.Ints()[row])), nil
	case record.TypeTime:
		return valcmp.HashTime(h, vec.Ints()[row]), nil
	case record.TypeTimestamp:
		return valcmp.HashTimestamp(h, vec.Ints()[row], vec.Nanos()[row]), nil
	case record.TypeUUID:
		return valcmp.HashUUIDBytes(h, vec.BytesAt(row)), nil
	case record.TypeEnum:
		return valcmp.HashEnum(h, int16(vec.Ints()[row])), nil
	default:
		return valcmp.HashValue(seed, vec.GetValue(row))
	}
}
