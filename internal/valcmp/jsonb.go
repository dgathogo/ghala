package valcmp

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"ghala.dev/internal/record"
)

const (
	jsonbTagNull   byte = 0x00
	jsonbTagTrue   byte = 0x01
	jsonbTagFalse  byte = 0x02
	jsonbTagNumber byte = 0x03
	jsonbTagString byte = 0x04
	jsonbTagArray  byte = 0x05
	jsonbTagObject byte = 0x06
	jsonbTagInt64  byte = 0x07
)

type jsonbSpan struct {
	start int
	end   int
}

func checkJSONBDisjointSpans(spans []jsonbSpan) bool {
	if len(spans) <= 1 {
		return true
	}
	slices.SortFunc(spans, func(a, b jsonbSpan) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return false
		}
	}
	return true
}

func jsonbKindRank(tag byte) (int, error) {
	switch tag {
	case jsonbTagNull:
		return 0, nil
	case jsonbTagFalse:
		return 1, nil
	case jsonbTagTrue:
		return 2, nil
	case jsonbTagNumber, jsonbTagInt64:
		return 3, nil
	case jsonbTagString:
		return 4, nil
	case jsonbTagArray:
		return 5, nil
	case jsonbTagObject:
		return 6, nil
	default:
		return 0, record.ErrInvalidJSONB
	}
}

func compareJSONB(a, b []byte, depth int) (int, error) {
	if depth > record.MaxJSONBDepth {
		return 0, fmt.Errorf("%w: container depth exceeds %d", record.ErrInvalidJSONB, record.MaxJSONBDepth)
	}
	if len(a) == 0 || len(b) == 0 {
		return 0, record.ErrInvalidJSONB
	}
	ra, err := jsonbKindRank(a[0])
	if err != nil {
		return 0, err
	}
	rb, err := jsonbKindRank(b[0])
	if err != nil {
		return 0, err
	}
	if ra != rb {
		return cmp.Compare(ra, rb), nil
	}

	switch a[0] {
	case jsonbTagNull, jsonbTagFalse, jsonbTagTrue:
		if len(a) != 1 || len(b) != 1 {
			return 0, record.ErrInvalidJSONB
		}
		return 0, nil
	case jsonbTagInt64, jsonbTagNumber:
		return compareJSONBNumbers(a, b)
	case jsonbTagString:
		sa, err := jsonbStringBytes(a)
		if err != nil {
			return 0, err
		}
		sb, err := jsonbStringBytes(b)
		if err != nil {
			return 0, err
		}
		return bytes.Compare(sa, sb), nil
	case jsonbTagArray:
		return compareJSONBArrays(a, b, depth)
	case jsonbTagObject:
		return compareJSONBObjects(a, b, depth)
	default:
		return 0, record.ErrInvalidJSONB
	}
}

func compareJSONBNumbers(a, b []byte) (int, error) {
	if len(a) != 9 || len(b) != 9 {
		return 0, record.ErrInvalidJSONB
	}
	if a[0] == jsonbTagInt64 && b[0] == jsonbTagInt64 {
		ia := int64(binary.LittleEndian.Uint64(a[1:9]))
		ib := int64(binary.LittleEndian.Uint64(b[1:9]))
		return cmp.Compare(ia, ib), nil
	}
	if a[0] == jsonbTagNumber && b[0] == jsonbTagNumber {
		fa := math.Float64frombits(binary.LittleEndian.Uint64(a[1:9]))
		fb := math.Float64frombits(binary.LittleEndian.Uint64(b[1:9]))
		if math.IsNaN(fa) || math.IsInf(fa, 0) || math.IsNaN(fb) || math.IsInf(fb, 0) {
			return 0, record.ErrInvalidJSONB
		}
		return compareFloat64(fa, fb), nil
	}
	if a[0] == jsonbTagInt64 {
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

func jsonbStringBytes(bin []byte) ([]byte, error) {
	if len(bin) < 5 {
		return nil, record.ErrInvalidJSONB
	}
	strLen := binary.LittleEndian.Uint32(bin[1:5])
	if uint64(5)+uint64(strLen) != uint64(len(bin)) {
		return nil, record.ErrInvalidJSONB
	}
	return bin[5:], nil
}

func jsonbContainerHeader(bin []byte, entryBytes int) (elemCount, payloadStart int, err error) {
	if len(bin) < 9 {
		return 0, 0, record.ErrInvalidJSONB
	}
	totalLen := binary.LittleEndian.Uint32(bin[1:5])
	if totalLen < 9 || uint64(totalLen) != uint64(len(bin)) {
		return 0, 0, record.ErrInvalidJSONB
	}
	count := binary.LittleEndian.Uint32(bin[5:9])
	if uint64(count)*uint64(entryBytes) > uint64(totalLen-9) {
		return 0, 0, record.ErrInvalidJSONB
	}
	return int(count), 9 + int(count)*entryBytes, nil
}

// validateJSONBArrayDir verifies array directory spans are in-bounds, disjoint,
// and fit within the container payload budget to prevent DAG amplification.
func validateJSONBArrayDir(bin []byte) (int, error) {
	count, payloadStart, err := jsonbContainerHeader(bin, 8)
	if err != nil {
		return 0, err
	}
	payloadBudget := uint64(len(bin) - payloadStart)
	var usedBytes uint64
	prevEnd := payloadStart
	ordered := true
	for i := range count {
		pos := 9 + i*8
		off := binary.LittleEndian.Uint32(bin[pos : pos+4])
		length := binary.LittleEndian.Uint32(bin[pos+4 : pos+8])
		if length == 0 || uint64(off) < uint64(payloadStart) || uint64(off)+uint64(length) > uint64(len(bin)) {
			return 0, record.ErrInvalidJSONB
		}
		usedBytes += uint64(length)
		if usedBytes > payloadBudget {
			return 0, record.ErrInvalidJSONB
		}
		start := int(off)
		end := start + int(length)
		if start < prevEnd {
			ordered = false
		} else {
			prevEnd = end
		}
	}
	if !ordered {
		spans := make([]jsonbSpan, count)
		for i := range count {
			pos := 9 + i*8
			off := int(binary.LittleEndian.Uint32(bin[pos : pos+4]))
			l := int(binary.LittleEndian.Uint32(bin[pos+4 : pos+8]))
			spans[i] = jsonbSpan{start: off, end: off + l}
		}
		if !checkJSONBDisjointSpans(spans) {
			return 0, record.ErrInvalidJSONB
		}
	}
	return count, nil
}

// validateJSONBObjectDir verifies object key ordering, disjoint key/value spans,
// and cumulative payload budget to prevent DAG amplification.
func validateJSONBObjectDir(bin []byte) (int, error) {
	count, payloadStart, err := jsonbContainerHeader(bin, 16)
	if err != nil {
		return 0, err
	}
	payloadBudget := uint64(len(bin) - payloadStart)
	var usedBytes uint64
	prevEnd := payloadStart
	ordered := true
	var prevKey []byte
	for i := range count {
		dirPos := 9 + i*16
		kOff := binary.LittleEndian.Uint32(bin[dirPos : dirPos+4])
		kLen := binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8])
		vOff := binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12])
		vLen := binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16])
		if uint64(kOff) < uint64(payloadStart) || uint64(kOff)+uint64(kLen) > uint64(len(bin)) ||
			vLen == 0 || uint64(vOff) < uint64(payloadStart) || uint64(vOff)+uint64(vLen) > uint64(len(bin)) {
			return 0, record.ErrInvalidJSONB
		}
		usedBytes += uint64(kLen) + uint64(vLen)
		if usedBytes > payloadBudget {
			return 0, record.ErrInvalidJSONB
		}
		kStart := int(kOff)
		kEnd := kStart + int(kLen)
		vStart := int(vOff)
		vEnd := vStart + int(vLen)
		key := bin[kStart:kEnd]
		if i > 0 && bytes.Compare(prevKey, key) >= 0 {
			return 0, record.ErrInvalidJSONB
		}
		prevKey = key
		if kStart < prevEnd || vStart < kEnd {
			ordered = false
		} else {
			prevEnd = vEnd
		}
	}
	if !ordered {
		spans := make([]jsonbSpan, 0, count*2)
		for i := range count {
			dirPos := 9 + i*16
			kOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
			kLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
			vOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
			vLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))
			if kLen > 0 {
				spans = append(spans, jsonbSpan{start: kOff, end: kOff + kLen})
			}
			spans = append(spans, jsonbSpan{start: vOff, end: vOff + vLen})
		}
		if !checkJSONBDisjointSpans(spans) {
			return 0, record.ErrInvalidJSONB
		}
	}
	return count, nil
}

func jsonbArrayElem(bin []byte, idx int) []byte {
	pos := 9 + idx*8
	off := int(binary.LittleEndian.Uint32(bin[pos : pos+4]))
	length := int(binary.LittleEndian.Uint32(bin[pos+4 : pos+8]))
	return bin[off : off+length]
}

func jsonbObjectPair(bin []byte, idx int) (key, val []byte) {
	dirPos := 9 + idx*16
	kOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
	kLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
	vOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
	vLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))
	return bin[kOff : kOff+kLen], bin[vOff : vOff+vLen]
}

func compareJSONBArrays(a, b []byte, depth int) (int, error) {
	countA, err := validateJSONBArrayDir(a)
	if err != nil {
		return 0, err
	}
	countB, err := validateJSONBArrayDir(b)
	if err != nil {
		return 0, err
	}
	n := min(countA, countB)
	for i := range n {
		c, err := compareJSONB(jsonbArrayElem(a, i), jsonbArrayElem(b, i), depth+1)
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
	countA, err := validateJSONBObjectDir(a)
	if err != nil {
		return 0, err
	}
	countB, err := validateJSONBObjectDir(b)
	if err != nil {
		return 0, err
	}
	n := min(countA, countB)
	for i := range n {
		kA, vA := jsonbObjectPair(a, i)
		kB, vB := jsonbObjectPair(b, i)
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
	if depth > record.MaxJSONBDepth {
		return 0, fmt.Errorf("%w: container depth exceeds %d", record.ErrInvalidJSONB, record.MaxJSONBDepth)
	}
	if len(bin) == 0 {
		return 0, record.ErrInvalidJSONB
	}
	switch bin[0] {
	case jsonbTagNull, jsonbTagFalse, jsonbTagTrue:
		if len(bin) != 1 {
			return 0, record.ErrInvalidJSONB
		}
		return hashStep(h, uint64(bin[0])+100), nil
	case jsonbTagInt64:
		if len(bin) != 9 {
			return 0, record.ErrInvalidJSONB
		}
		iv := int64(binary.LittleEndian.Uint64(bin[1:9]))
		return hashStep(hashStep(h, hashTagNumInt), uint64(iv)), nil
	case jsonbTagNumber:
		if len(bin) != 9 {
			return 0, record.ErrInvalidJSONB
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, record.ErrInvalidJSONB
		}
		return hashFloatCanonical(h, f), nil
	case jsonbTagString:
		s, err := jsonbStringBytes(bin)
		if err != nil {
			return 0, err
		}
		return hashBytes(hashStep(h, 104), s), nil
	case jsonbTagArray:
		count, err := validateJSONBArrayDir(bin)
		if err != nil {
			return 0, err
		}
		h = hashStep(hashStep(h, 105), uint64(count))
		for i := range count {
			h, err = hashJSONB(h, jsonbArrayElem(bin, i), depth+1)
			if err != nil {
				return 0, err
			}
		}
		return h, nil
	case jsonbTagObject:
		count, err := validateJSONBObjectDir(bin)
		if err != nil {
			return 0, err
		}
		h = hashStep(hashStep(h, 106), uint64(count))
		for i := range count {
			k, v := jsonbObjectPair(bin, i)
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
