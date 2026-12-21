package valcmp

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/record"
)

func mapJSONBErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, jsonb.ErrVarLengthTooLarge) {
		return fmt.Errorf("%w: %s", record.ErrValueTooLarge, err.Error())
	}
	if errors.Is(err, jsonb.ErrInvalidUTF8) {
		return fmt.Errorf("%w: %w: %s", record.ErrInvalidJSONB, record.ErrInvalidUTF8, err.Error())
	}
	return fmt.Errorf("%w: %s", record.ErrInvalidJSONB, err.Error())
}

func jsonbKindRank(tag jsonb.Type) (int, error) {
	switch tag {
	case jsonb.TypeNull:
		return 0, nil
	case jsonb.TypeFalse:
		return 1, nil
	case jsonb.TypeTrue:
		return 2, nil
	case jsonb.TypeNumber, jsonb.TypeInt64:
		return 3, nil
	case jsonb.TypeString:
		return 4, nil
	case jsonb.TypeArray:
		return 5, nil
	case jsonb.TypeObject:
		return 6, nil
	default:
		return 0, record.ErrInvalidJSONB
	}
}

func compareJSONB(a, b []byte, depth int) (int, error) {
	if depth > jsonb.MaxDepth {
		return 0, fmt.Errorf("%w: container depth exceeds %d", record.ErrInvalidJSONB, jsonb.MaxDepth)
	}
	if len(a) == 0 || len(b) == 0 {
		return 0, record.ErrInvalidJSONB
	}
	ra, err := jsonbKindRank(jsonb.Type(a[0]))
	if err != nil {
		return 0, err
	}
	rb, err := jsonbKindRank(jsonb.Type(b[0]))
	if err != nil {
		return 0, err
	}
	if ra != rb {
		return cmp.Compare(ra, rb), nil
	}

	switch jsonb.Type(a[0]) {
	case jsonb.TypeNull, jsonb.TypeFalse, jsonb.TypeTrue:
		if len(a) != 1 || len(b) != 1 {
			return 0, record.ErrInvalidJSONB
		}
		return 0, nil
	case jsonb.TypeInt64, jsonb.TypeNumber:
		return compareJSONBNumbers(a, b)
	case jsonb.TypeString:
		sa, err := jsonb.StringBytes(a)
		if err != nil {
			return 0, mapJSONBErr(err)
		}
		sb, err := jsonb.StringBytes(b)
		if err != nil {
			return 0, mapJSONBErr(err)
		}
		return bytes.Compare(sa, sb), nil
	case jsonb.TypeArray:
		return compareJSONBArrays(a, b, depth)
	case jsonb.TypeObject:
		return compareJSONBObjects(a, b, depth)
	default:
		return 0, record.ErrInvalidJSONB
	}
}

func compareJSONBNumbers(a, b []byte) (int, error) {
	if len(a) != 9 || len(b) != 9 {
		return 0, record.ErrInvalidJSONB
	}
	ta, tb := jsonb.Type(a[0]), jsonb.Type(b[0])
	if ta == jsonb.TypeInt64 && tb == jsonb.TypeInt64 {
		ia := int64(binary.LittleEndian.Uint64(a[1:9]))
		ib := int64(binary.LittleEndian.Uint64(b[1:9]))
		return cmp.Compare(ia, ib), nil
	}
	if ta == jsonb.TypeNumber && tb == jsonb.TypeNumber {
		fa := math.Float64frombits(binary.LittleEndian.Uint64(a[1:9]))
		fb := math.Float64frombits(binary.LittleEndian.Uint64(b[1:9]))
		if math.IsNaN(fa) || math.IsInf(fa, 0) || math.IsNaN(fb) || math.IsInf(fb, 0) {
			return 0, record.ErrInvalidJSONB
		}
		return CompareFloat64(fa, fb), nil
	}
	if ta == jsonb.TypeInt64 {
		ia := int64(binary.LittleEndian.Uint64(a[1:9]))
		fb := math.Float64frombits(binary.LittleEndian.Uint64(b[1:9]))
		if math.IsNaN(fb) || math.IsInf(fb, 0) {
			return 0, record.ErrInvalidJSONB
		}
		return compareIntFloat(ia, fb), nil
	}
	fa := math.Float64frombits(binary.LittleEndian.Uint64(a[1:9]))
	ib := int64(binary.LittleEndian.Uint64(b[1:9]))
	if math.IsNaN(fa) || math.IsInf(fa, 0) {
		return 0, record.ErrInvalidJSONB
	}
	return -compareIntFloat(ib, fa), nil
}

func compareJSONBArrays(a, b []byte, depth int) (int, error) {
	countA, err := jsonb.ValidateArrayDir(a)
	if err != nil {
		return 0, mapJSONBErr(err)
	}
	countB, err := jsonb.ValidateArrayDir(b)
	if err != nil {
		return 0, mapJSONBErr(err)
	}
	n := min(countA, countB)
	for i := range n {
		c, err := compareJSONB(jsonb.ArrayElem(a, i), jsonb.ArrayElem(b, i), depth+1)
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return cmp.Compare(countA, countB), nil
}

func compareJSONBObjects(a, b []byte, depth int) (int, error) {
	countA, err := jsonb.ValidateObjectDir(a)
	if err != nil {
		return 0, mapJSONBErr(err)
	}
	countB, err := jsonb.ValidateObjectDir(b)
	if err != nil {
		return 0, mapJSONBErr(err)
	}
	n := min(countA, countB)
	for i := range n {
		kA, vA := jsonb.ObjectPair(a, i)
		kB, vB := jsonb.ObjectPair(b, i)
		if c := bytes.Compare(kA, kB); c != 0 {
			return c, nil
		}
		c, err := compareJSONB(vA, vB, depth+1)
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return cmp.Compare(countA, countB), nil
}

func hashJSONB(h uint64, bin []byte, depth int) (uint64, error) {
	if depth > jsonb.MaxDepth {
		return 0, fmt.Errorf("%w: container depth exceeds %d", record.ErrInvalidJSONB, jsonb.MaxDepth)
	}
	if len(bin) == 0 {
		return 0, record.ErrInvalidJSONB
	}
	switch jsonb.Type(bin[0]) {
	case jsonb.TypeNull, jsonb.TypeFalse, jsonb.TypeTrue:
		if len(bin) != 1 {
			return 0, record.ErrInvalidJSONB
		}
		return hashStep(h, uint64(bin[0])+100), nil
	case jsonb.TypeInt64:
		if len(bin) != 9 {
			return 0, record.ErrInvalidJSONB
		}
		iv := int64(binary.LittleEndian.Uint64(bin[1:9]))
		return hashStep(hashStep(h, hashTagNumInt), uint64(iv)), nil
	case jsonb.TypeNumber:
		if len(bin) != 9 {
			return 0, record.ErrInvalidJSONB
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, record.ErrInvalidJSONB
		}
		return hashFloatCanonical(h, f), nil
	case jsonb.TypeString:
		s, err := jsonb.StringBytes(bin)
		if err != nil {
			return 0, mapJSONBErr(err)
		}
		return hashBytes(hashStep(h, 104), s), nil
	case jsonb.TypeArray:
		count, err := jsonb.ValidateArrayDir(bin)
		if err != nil {
			return 0, mapJSONBErr(err)
		}
		h = hashStep(hashStep(h, 105), uint64(count))
		for i := range count {
			h, err = hashJSONB(h, jsonb.ArrayElem(bin, i), depth+1)
			if err != nil {
				return 0, err
			}
		}
		return h, nil
	case jsonb.TypeObject:
		count, err := jsonb.ValidateObjectDir(bin)
		if err != nil {
			return 0, mapJSONBErr(err)
		}
		h = hashStep(hashStep(h, 106), uint64(count))
		for i := range count {
			k, v := jsonb.ObjectPair(bin, i)
			h = hashBytes(h, k)
			h, err = hashJSONB(h, v, depth+1)
			if err != nil {
				return 0, err
			}
		}
		return h, nil
	default:
		return 0, record.ErrInvalidJSONB
	}
}
