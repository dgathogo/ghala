package encoding

import (
	"bytes"
	"encoding/binary"
	"slices"
	"unicode/utf8"
)

// RawFilterOp identifies a raw-byte predicate that can be evaluated directly on
// an encoded V3 row payload without materializing decoded column values.
type RawFilterOp uint8

const (
	RawOpNone RawFilterOp = iota
	RawOpContainsFold
	RawOpContainsExact
	RawOpEqString
	RawOpStartsWith
	RawOpEndsWith
	RawOpEqInt64
	RawOpGtInt64
	RawOpGteInt64
	RawOpLtInt64
	RawOpLteInt64
	RawOpInStrings
	RawOpInInt64s
)

// RawFilterSpec describes a single-column predicate evaluated on raw V3 row
// bytes prior to full column decoding.
type RawFilterSpec struct {
	ColIdx    int
	Op        RawFilterOp
	StrVal    string // Pre-lowercased for RawOpContainsFold.
	BytesVal  []byte // Exact UTF-8 bytes for contains/prefix/suffix.
	IntVal    int64
	ASCIIOnly bool
	BytesList [][]byte
	StrSet    map[string]struct{}
	IntList   []int64
	IntSet    map[int64]struct{}
}

// EvalRawFilter evaluates f against raw V3 row bytes src using schema.
// When decided is true, match gives the exact boolean result of the predicate;
// when decided is false, the caller must fall back to full decoding and regular
// expression evaluation (for example on non-ASCII case folding or composite
// schemas).
func EvalRawFilter(src []byte, schema RowSchema, f *RawFilterSpec) (match, decided bool, err error) {
	if f == nil || f.Op == RawOpNone {
		return false, false, nil
	}
	if len(src) < 4 || src[0] != RowFormatV3Tag || schema.ParentCount != 0 {
		return false, false, nil
	}

	colCount := int(binary.LittleEndian.Uint16(src[1:3]))
	if colCount > len(schema.Columns) {
		return false, false, ErrSchemaMismatch
	}
	parentCount := int(src[3])
	if parentCount != schema.ParentCount {
		return false, false, ErrSchemaMismatch
	}

	leafBytes := (colCount + 7) / 8
	offTableStart := 4 + leafBytes
	headerSize := offTableStart + colCount*4
	if len(src) < headerSize {
		return false, false, ErrCorruptedRow
	}

	if f.ColIdx < 0 || f.ColIdx >= colCount {
		// Trailing missing columns (added by schema evolution) read as NULL,
		// and comparisons against NULL never satisfy filter predicates.
		if f.ColIdx >= colCount && f.ColIdx < len(schema.Columns) {
			return false, true, nil
		}
		return false, false, nil
	}

	if (src[4+f.ColIdx/8] & (1 << uint(f.ColIdx%8))) != 0 {
		return false, true, nil
	}

	colOff := int(binary.LittleEndian.Uint32(src[offTableStart+f.ColIdx*4 : offTableStart+f.ColIdx*4+4]))
	if colOff < headerSize || colOff >= len(src) {
		return false, false, ErrCorruptedRow
	}

	colType := schema.Columns[f.ColIdx]
	switch f.Op {
	case RawOpContainsFold, RawOpContainsExact, RawOpEqString, RawOpStartsWith, RawOpEndsWith, RawOpInStrings:
		if colType != TypeVarchar {
			return false, false, nil
		}
		if len(src)-colOff < 4 {
			return false, false, ErrCorruptedRow
		}
		rawLen := binary.LittleEndian.Uint32(src[colOff : colOff+4])
		if rawLen > MaxVarLength || len(src)-colOff < 4+int(rawLen) {
			return false, false, ErrCorruptedRow
		}
		payload := src[colOff+4 : colOff+4+int(rawLen)]
		switch f.Op {
		case RawOpContainsFold:
			if !f.ASCIIOnly || !isASCIIBytes(payload) {
				return false, false, nil
			}
			return containsFoldASCIIBytes(payload, f.StrVal), true, nil
		case RawOpContainsExact:
			return bytes.Contains(payload, f.BytesVal), true, nil
		case RawOpEqString:
			return string(payload) == f.StrVal, true, nil
		case RawOpStartsWith:
			return bytes.HasPrefix(payload, f.BytesVal), true, nil
		case RawOpEndsWith:
			return bytes.HasSuffix(payload, f.BytesVal), true, nil
		case RawOpInStrings:
			if len(f.BytesList) > 0 {
				for _, b := range f.BytesList {
					if bytes.Equal(payload, b) {
						return true, true, nil
					}
				}
				return false, true, nil
			}
			if len(f.StrSet) > 0 {
				_, ok := f.StrSet[string(payload)]
				return ok, true, nil
			}
			return false, true, nil
		}

	case RawOpEqInt64, RawOpGtInt64, RawOpGteInt64, RawOpLtInt64, RawOpLteInt64, RawOpInInt64s:
		if colType != TypeInt {
			return false, false, nil
		}
		if len(src)-colOff < IntSize {
			return false, false, ErrCorruptedRow
		}
		v := int64(binary.LittleEndian.Uint64(src[colOff : colOff+IntSize]))
		switch f.Op {
		case RawOpEqInt64:
			return v == f.IntVal, true, nil
		case RawOpGtInt64:
			return v > f.IntVal, true, nil
		case RawOpGteInt64:
			return v >= f.IntVal, true, nil
		case RawOpLtInt64:
			return v < f.IntVal, true, nil
		case RawOpLteInt64:
			return v <= f.IntVal, true, nil
		case RawOpInInt64s:
			if len(f.IntList) > 0 {
				return slices.Contains(f.IntList, v), true, nil
			}
			if len(f.IntSet) > 0 {
				_, ok := f.IntSet[v]
				return ok, true, nil
			}
			return false, true, nil
		}
	}

	return false, false, nil
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func toLowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func containsFoldASCIIBytes(haystack []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(haystack) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		if toLowerASCIIByte(haystack[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			if toLowerASCIIByte(haystack[i+j]) != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
