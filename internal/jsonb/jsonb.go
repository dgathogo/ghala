package jsonb

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Type represents the 1-byte type tag for binary JSONB elements.
type Type uint8

const (
	// TypeNull indicates a JSON null value (distinct from SQL NULL).
	TypeNull Type = 0x00

	// TypeTrue indicates boolean true.
	TypeTrue Type = 0x01

	// TypeFalse indicates boolean false.
	TypeFalse Type = 0x02

	// TypeNumber indicates a numeric value stored as IEEE 754 64-bit float.
	TypeNumber Type = 0x03

	// TypeString indicates a UTF-8 string (uint32 length + bytes).
	TypeString Type = 0x04

	// TypeArray indicates a JSON array with 32-bit offset directory for O(1) indexed lookup.
	TypeArray Type = 0x05

	// TypeObject indicates a JSON object with 32-bit sorted key directory for O(log K) binary search.
	TypeObject Type = 0x06

	// TypeInt64 indicates an exact signed 64-bit integer (little-endian int64),
	// preserving full 64-bit precision beyond IEEE 754 float64's 53-bit significand.
	TypeInt64 Type = 0x07

	// MaxVarLength is the maximum encoded byte size of a single JSONB string or
	// container (16 MiB), lifting the legacy 64 KiB uint16 limit while bounding
	// hostile allocations.
	MaxVarLength = 16 << 20
)

var (
	// ErrInvalidJSON indicates input text is not well-formed JSON.
	ErrInvalidJSON = errors.New("invalid JSON input")

	// ErrInvalidJSONB indicates binary JSONB payload is malformed or corrupted.
	ErrInvalidJSONB = errors.New("invalid binary JSONB format")

	// ErrKeyNotFound indicates the requested key does not exist in the JSONB object.
	ErrKeyNotFound = errors.New("JSONB object key not found")

	// ErrIndexOutOfBounds indicates the requested array index is out of bounds.
	ErrIndexOutOfBounds = errors.New("JSONB array index out of bounds")

	// ErrNotAnObject indicates a key lookup was performed on a non-object JSONB value.
	ErrNotAnObject = errors.New("JSONB value is not an object")

	// ErrJSONBNotAnArray indicates an indexed lookup was performed on a non-array JSONB value.
	ErrNotAnArray = errors.New("JSONB value is not an array")

	// ErrBufferTooSmall indicates the buffer provided is smaller than the required type size.
	ErrBufferTooSmall = errors.New("buffer too small for type encoding")

	// ErrVarLengthTooLarge indicates variable length data exceeds the uint16 maximum (65535 bytes).
	ErrVarLengthTooLarge = errors.New("variable length exceeds 65535 bytes")

	// ErrInvalidUTF8 indicates the bytes for a VARCHAR/TEXT field are not valid UTF-8.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence in varchar")

	// ErrInvalidJSONPath indicates a malformed JSON path expression.
	ErrInvalidJSONPath = errors.New("invalid JSON path")
)

// Validate checks whether the provided bytes constitute valid JSON.
func Validate(rawJSON []byte) error {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return ErrInvalidJSON
	}
	if !jsontext.Value(trimmed).IsValid() {
		return ErrInvalidJSON
	}
	return nil
}

// IsNull reports whether the binary JSONB represents a JSON `null` literal.
// This is distinct from SQL NULL (which is marked in a row's null bitmap).
func IsNull(bin []byte) bool {
	return len(bin) > 0 && bin[0] == byte(TypeNull)
}

// Encode validates raw JSON, sorts object keys lexicographically, and produces
// a binary JSONB representation.
//
// Encoding is single-pass: values are read directly from the jsontext.Decoder
// token stream and appended into one output buffer, avoiding the intermediate
// map[string]any / []any unmarshal and a separate validity pre-parse.
//
// Parsing is strict (RFC 7493): duplicate object keys and invalid UTF-8 within
// strings are rejected as ErrInvalidJSON. Duplicate keys are detected here (by
// scanning the sorted key directory) rather than by the decoder: the decoder's
// own duplicate-name tracking allocates a name set per object, which dominated
// this hot path. Invalid UTF-8 is still rejected by the decoder.
func Encode(rawJSON []byte) ([]byte, error) {
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		return nil, ErrInvalidJSON
	}

	decoder := jsontext.NewDecoder(
		bytes.NewReader(rawJSON),
		jsontext.AllowDuplicateNames(true),
	)

	buf, err := appendStreamValue(make([]byte, 0, 128), decoder)
	if err != nil {
		return nil, err
	}
	// Reject any trailing content after the single top-level JSON value
	// (equivalent to a validity pre-check, without a second full parse).
	if _, err := decoder.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, ErrInvalidJSON
	}
	return buf, nil
}

// kvPair tracks where an object member's encoded value landed in the scratch buffer.
type kvPair struct {
	key        string
	start, end int
}

// appendStreamValue encodes the next value from the decoder stream into dst.
func appendStreamValue(dst []byte, dec *jsontext.Decoder) ([]byte, error) {
	return appendStreamValueDepth(dst, dec, 0)
}

func appendStreamValueDepth(dst []byte, dec *jsontext.Decoder, depth int) ([]byte, error) {
	if depth > maxRenderDepth {
		return nil, ErrInvalidJSON
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, ErrInvalidJSON
	}
	return appendTokenValue(dst, dec, tok, depth)
}

// appendTokenValue encodes one scalar or container value into dst.
func appendTokenValue(dst []byte, dec *jsontext.Decoder, tok jsontext.Token, depth int) ([]byte, error) {
	if depth > maxRenderDepth {
		return nil, ErrInvalidJSON
	}
	switch tok.Kind() {
	case jsontext.KindBeginObject:
		return appendStreamObject(dst, dec, depth+1)
	case jsontext.KindBeginArray:
		return appendStreamArray(dst, dec, depth+1)
	case jsontext.KindString:
		s := tok.String()
		if len(s) > MaxVarLength {
			return nil, ErrVarLengthTooLarge
		}
		dst = append(dst, byte(TypeString))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s)))
		return append(dst, s...), nil
	case jsontext.KindNumber:
		raw := tok.String()
		if raw != "-0" && !strings.ContainsAny(raw, ".eE") {
			if iv, err := strconv.ParseInt(raw, 10, 64); err == nil {
				dst = append(dst, byte(TypeInt64))
				return binary.LittleEndian.AppendUint64(dst, uint64(iv)), nil
			}
		}
		f, err := tok.Float()
		if err != nil {
			return nil, ErrInvalidJSON
		}
		dst = append(dst, byte(TypeNumber))
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(f)), nil
	case jsontext.KindTrue:
		return append(dst, byte(TypeTrue)), nil
	case jsontext.KindFalse:
		return append(dst, byte(TypeFalse)), nil
	case jsontext.KindNull:
		return append(dst, byte(TypeNull)), nil
	default:
		return nil, ErrInvalidJSON
	}
}

// appendStreamObject reads object members from the decoder stream, encoding each
// value into the tail of dst, then assembles the sorted-key JSONB object layout.
func appendStreamObject(dst []byte, dec *jsontext.Decoder, depth int) ([]byte, error) {
	base := len(dst)
	// Most objects are small; back the member list with a stack array so the
	// common case does not grow a heap slice one element at a time.
	var small [8]kvPair
	pairs := small[:0]
	for dec.PeekKind() != jsontext.KindEndObject {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return nil, ErrInvalidJSON
		}
		if keyTok.Kind() != jsontext.KindString {
			return nil, ErrInvalidJSON
		}
		key := keyTok.String()
		start := len(dst)
		dst, err = appendStreamValueDepth(dst, dec, depth)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, kvPair{key: key, start: start, end: len(dst)})
	}
	if _, err := dec.ReadToken(); err != nil { // consume '}'
		return nil, ErrInvalidJSON
	}

	numPairs := len(pairs)
	if numPairs > MaxVarLength/16 {
		return nil, ErrVarLengthTooLarge
	}

	// Sort members by key so the directory is ordered for binary search, then
	// reject duplicates (strict RFC 7493) by scanning the now-adjacent keys.
	slices.SortFunc(pairs, func(a, b kvPair) int { return strings.Compare(a.key, b.key) })
	for i := 1; i < numPairs; i++ {
		if pairs[i].key == pairs[i-1].key {
			return nil, ErrInvalidJSON
		}
	}

	dirSize := numPairs * 16
	payloadStart := 9 + dirSize
	total := payloadStart
	for i := range pairs {
		p := &pairs[i]
		if len(p.key) > MaxVarLength {
			return nil, ErrVarLengthTooLarge
		}
		total += len(p.key) + (p.end - p.start)
	}
	if total > MaxVarLength {
		return nil, ErrVarLengthTooLarge
	}

	out := make([]byte, 0, len(dst[:base])+total)
	out = append(out, dst[:base]...)
	out = append(out, byte(TypeObject))
	out = binary.LittleEndian.AppendUint32(out, uint32(total))
	out = binary.LittleEndian.AppendUint32(out, uint32(numPairs))
	dirStart := len(out)
	for range pairs {
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint32(out, 0)
	}

	offset := payloadStart
	for slot := range pairs {
		p := &pairs[slot]
		keyOff := offset
		keyLen := len(p.key)
		out = append(out, p.key...)
		offset += keyLen

		valOff := offset
		valLen := p.end - p.start
		out = append(out, dst[p.start:p.end]...)
		offset += valLen

		dirPos := dirStart + slot*16
		binary.LittleEndian.PutUint32(out[dirPos:dirPos+4], uint32(keyOff))
		binary.LittleEndian.PutUint32(out[dirPos+4:dirPos+8], uint32(keyLen))
		binary.LittleEndian.PutUint32(out[dirPos+8:dirPos+12], uint32(valOff))
		binary.LittleEndian.PutUint32(out[dirPos+12:dirPos+16], uint32(valLen))
	}
	return out, nil
}

// appendStreamArray reads array elements from the decoder stream, encoding each
// into the tail of dst, then assembles the JSONB array layout.
func appendStreamArray(dst []byte, dec *jsontext.Decoder, depth int) ([]byte, error) {
	base := len(dst)
	type elemRef struct{ start, end int }
	var elems []elemRef
	for dec.PeekKind() != jsontext.KindEndArray {
		start := len(dst)
		var err error
		dst, err = appendStreamValueDepth(dst, dec, depth)
		if err != nil {
			return nil, err
		}
		elems = append(elems, elemRef{start: start, end: len(dst)})
	}
	if _, err := dec.ReadToken(); err != nil { // consume ']'
		return nil, ErrInvalidJSON
	}

	elemCount := len(elems)
	if elemCount > MaxVarLength/8 {
		return nil, ErrVarLengthTooLarge
	}
	dirSize := elemCount * 8
	payloadStart := 9 + dirSize

	total := payloadStart
	for _, e := range elems {
		total += e.end - e.start
	}
	if total > MaxVarLength {
		return nil, ErrVarLengthTooLarge
	}

	out := make([]byte, 0, len(dst[:base])+total)
	out = append(out, dst[:base]...)
	out = append(out, byte(TypeArray))
	out = binary.LittleEndian.AppendUint32(out, uint32(total))
	out = binary.LittleEndian.AppendUint32(out, uint32(elemCount))
	dirStart := len(out)
	for range elems {
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint32(out, 0)
	}

	offset := payloadStart
	for i, e := range elems {
		dirPos := dirStart + i*8
		binary.LittleEndian.PutUint32(out[dirPos:dirPos+4], uint32(offset))
		binary.LittleEndian.PutUint32(out[dirPos+4:dirPos+8], uint32(e.end-e.start))
		out = append(out, dst[e.start:e.end]...)
		offset += e.end - e.start
	}
	return out, nil
}

// Get looks up a key in a JSONB object using O(log K) binary search on the sorted key directory.
// Returns a zero-copy slice of the child JSONB value, or an error.
func Get(bin []byte, targetKey string) ([]byte, error) {
	if len(bin) < 9 {
		return nil, ErrBufferTooSmall
	}
	if Type(bin[0]) != TypeObject {
		return nil, ErrNotAnObject
	}

	totalLen := int(binary.LittleEndian.Uint32(bin[1:5]))
	if totalLen < 9 || len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}

	numPairs := int(binary.LittleEndian.Uint32(bin[5:9]))
	if numPairs < 0 || numPairs > (totalLen-9)/16 {
		return nil, ErrInvalidJSONB
	}
	payloadStart := 9 + numPairs*16

	// Binary search across the sorted key directory
	idx := sort.Search(numPairs, func(i int) bool {
		dirPos := 9 + i*16
		keyOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
		keyLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
		if keyOff < payloadStart || keyLen < 0 || keyOff+keyLen > totalLen {
			return true
		}
		return compareBytesString(bin[keyOff:keyOff+keyLen], targetKey) >= 0
	})

	if idx < numPairs {
		dirPos := 9 + idx*16
		keyOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
		keyLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
		valOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
		valLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))
		if keyOff < payloadStart || keyLen < 0 || keyOff+keyLen > totalLen ||
			valOff < payloadStart || valLen < 0 || valOff+valLen > totalLen {
			return nil, ErrInvalidJSONB
		}
		if compareBytesString(bin[keyOff:keyOff+keyLen], targetKey) == 0 {
			return bin[valOff : valOff+valLen], nil
		}
	}

	return nil, ErrKeyNotFound
}

func compareBytesString(b []byte, s string) int {
	n := min(len(b), len(s))
	for i := range n {
		if b[i] != s[i] {
			if b[i] < s[i] {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(b), len(s))
}

// GetPath traverses a JSONB value using a dot/bracket path such as "$.kind",
// "$.items[1200].val", or "items[0]". Missing keys, out-of-bounds indices, and
// container mismatches return (nil, nil); malformed path syntax or corrupted
// payloads return an error.
func GetPath(bin []byte, path string) ([]byte, error) {
	p, err := normalizeAndValidatePath(path)
	if err != nil {
		return nil, err
	}
	if len(bin) == 0 || p == "" {
		if len(bin) == 0 {
			return nil, nil
		}
		return bin, nil
	}

	cur := bin
	for len(p) > 0 {
		if len(cur) == 0 || Type(cur[0]) == TypeNull {
			return nil, nil
		}
		if p[0] == '[' {
			closeIdx := strings.IndexByte(p[1:], ']')
			arrIdx := 0
			for i := range closeIdx {
				ch := p[1+i]
				if arrIdx > (math.MaxInt-int(ch-'0'))/10 {
					return nil, ErrInvalidJSONPath
				}
				arrIdx = arrIdx*10 + int(ch-'0')
			}
			next, gerr := GetIndex(cur, arrIdx)
			if gerr != nil {
				if errors.Is(gerr, ErrIndexOutOfBounds) || errors.Is(gerr, ErrNotAnArray) {
					return nil, nil
				}
				return nil, gerr
			}
			cur = next
			p = p[2+closeIdx:]
			if len(p) > 0 && p[0] == '.' {
				p = p[1:]
			}
			continue
		}

		sep := len(p)
		for i := range len(p) {
			if p[i] == '.' || p[i] == '[' {
				sep = i
				break
			}
		}
		next, gerr := Get(cur, p[:sep])
		if gerr != nil {
			if errors.Is(gerr, ErrKeyNotFound) || errors.Is(gerr, ErrNotAnObject) {
				return nil, nil
			}
			return nil, gerr
		}
		cur = next
		p = p[sep:]
		if len(p) > 0 && p[0] == '.' {
			p = p[1:]
		}
	}
	return cur, nil
}

func normalizeAndValidatePath(path string) (string, error) {
	if path == "" {
		return "", ErrInvalidJSONPath
	}
	if path == "$" {
		return "", nil
	}
	rest := path
	if strings.HasPrefix(rest, "$") {
		rest = rest[1:]
		switch {
		case strings.HasPrefix(rest, "."):
			rest = rest[1:]
			if rest == "" {
				return "", ErrInvalidJSONPath
			}
		case strings.HasPrefix(rest, "["):
		default:
			return "", ErrInvalidJSONPath
		}
	}
	p := rest
	for len(p) > 0 {
		if p[0] == '.' {
			return "", ErrInvalidJSONPath
		}
		if p[0] == '[' {
			closeIdx := strings.IndexByte(p[1:], ']')
			if closeIdx <= 0 {
				return "", ErrInvalidJSONPath
			}
			for i := range closeIdx {
				if ch := p[1+i]; ch < '0' || ch > '9' {
					return "", ErrInvalidJSONPath
				}
			}
			p = p[2+closeIdx:]
			if len(p) > 0 {
				if p[0] == '.' {
					p = p[1:]
					if p == "" {
						return "", ErrInvalidJSONPath
					}
				} else if p[0] != '[' {
					return "", ErrInvalidJSONPath
				}
			}
			continue
		}
		sep := len(p)
		for i := range len(p) {
			if p[i] == '.' || p[i] == '[' {
				sep = i
				break
			}
		}
		p = p[sep:]
		if len(p) > 0 && p[0] == '.' {
			p = p[1:]
			if p == "" {
				return "", ErrInvalidJSONPath
			}
		}
	}
	return rest, nil
}

// DecodeScalar decodes a JSONB value into a native Go scalar (nil, bool, int64,
// float64, string) or canonical JSON string for nested objects and arrays.
func DecodeScalar(bin []byte) (any, error) {
	if len(bin) == 0 {
		return nil, nil
	}
	switch Type(bin[0]) {
	case TypeNull:
		return nil, nil
	case TypeTrue:
		return true, nil
	case TypeFalse:
		return false, nil
	case TypeInt64:
		if len(bin) < 9 {
			return nil, ErrBufferTooSmall
		}
		return int64(binary.LittleEndian.Uint64(bin[1:9])), nil
	case TypeNumber:
		if len(bin) < 9 {
			return nil, ErrBufferTooSmall
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, ErrInvalidJSONB
		}
		return f, nil
	case TypeString:
		if len(bin) < 5 {
			return nil, ErrBufferTooSmall
		}
		strLen := int(binary.LittleEndian.Uint32(bin[1:5]))
		if strLen < 0 || len(bin) < 5+strLen {
			return nil, ErrBufferTooSmall
		}
		return string(bin[5 : 5+strLen]), nil
	case TypeObject, TypeArray:
		return ToJSONString(bin)
	default:
		return nil, ErrInvalidJSONB
	}
}

// GetIndex retrieves an element by index from a JSONB array in O(1) time.
// Returns a zero-copy slice of the element, or an error.
func GetIndex(bin []byte, index int) ([]byte, error) {
	if len(bin) < 9 {
		return nil, ErrBufferTooSmall
	}
	if Type(bin[0]) != TypeArray {
		return nil, ErrNotAnArray
	}

	totalLen := int(binary.LittleEndian.Uint32(bin[1:5]))
	if totalLen < 9 || len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}

	elemCount := int(binary.LittleEndian.Uint32(bin[5:9]))
	if elemCount < 0 || elemCount > (totalLen-9)/8 {
		return nil, ErrInvalidJSONB
	}
	payloadStart := 9 + elemCount*8
	if index < 0 || index >= elemCount {
		return nil, ErrIndexOutOfBounds
	}

	dirPos := 9 + index*8
	elemOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
	elemLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
	if elemOff < payloadStart || elemLen < 0 || elemOff+elemLen > totalLen {
		return nil, ErrInvalidJSONB
	}

	return bin[elemOff : elemOff+elemLen], nil
}

// AppendJSON appends canonical formatted JSON text for the binary JSONB
// payload bin to dst and returns the extended buffer.
func AppendJSON(dst, bin []byte) ([]byte, error) {
	if len(bin) == 0 {
		return dst, ErrBufferTooSmall
	}
	base := len(dst)
	dst = slices.Grow(dst, estimateJSONSize(bin))
	out, err := appendJSONB(dst, bin, 0)
	if err != nil {
		return dst[:base], err
	}
	return out, nil
}

// ToJSONString converts a binary JSONB payload back to canonical formatted JSON text.
func ToJSONString(bin []byte) (string, error) {
	out, err := AppendJSON(nil, bin)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ToJSON converts a binary JSONB payload back to canonical formatted JSON bytes.
func ToJSON(bin []byte) ([]byte, error) {
	out, err := AppendJSON(nil, bin)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// maxRenderDepth bounds container recursion in appendJSONB. Legitimate
// payloads cannot exceed this (each nesting level costs >= 5 payload bytes of
// a 65535-byte container), so exceeding it implies a self-referential cycle.
const maxRenderDepth = 1024

var jsonSafeByte [256]bool

func init() {
	for c := byte(0x20); c < 0x7f; c++ {
		if c != '"' && c != '\\' {
			jsonSafeByte[c] = true
		}
	}
}

func estimateJSONSize(bin []byte) int {
	if len(bin) == 0 {
		return 0
	}
	tag := Type(bin[0])
	if len(bin) > 256 && (tag == TypeObject || tag == TypeArray) {
		return len(bin)*3/4 + 64
	}
	return len(bin) + 16
}

// appendJSONB recursively appends formatted JSON into dst.
func appendJSONB(dst, bin []byte, depth int) ([]byte, error) {
	if depth > maxRenderDepth {
		return nil, ErrInvalidJSONB
	}
	if len(bin) == 0 {
		return nil, ErrBufferTooSmall
	}

	tag := Type(bin[0])
	switch tag {
	case TypeNull:
		return append(dst, "null"...), nil

	case TypeTrue:
		return append(dst, "true"...), nil

	case TypeFalse:
		return append(dst, "false"...), nil

	case TypeNumber:
		if len(bin) < 9 {
			return nil, ErrBufferTooSmall
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, ErrInvalidJSONB
		}
		const twoTo63 = 9223372036854775808.0
		if f == math.Trunc(f) && f >= -twoTo63 && f < twoTo63 {
			return strconv.AppendInt(dst, int64(f), 10), nil
		}
		return strconv.AppendFloat(dst, f, 'g', -1, 64), nil

	case TypeInt64:
		if len(bin) < 9 {
			return nil, ErrBufferTooSmall
		}
		v := int64(binary.LittleEndian.Uint64(bin[1:9]))
		return strconv.AppendInt(dst, v, 10), nil

	case TypeString:
		if len(bin) < 5 {
			return nil, ErrBufferTooSmall
		}
		strLen := int(binary.LittleEndian.Uint32(bin[1:5]))
		if strLen < 0 || len(bin) < 5+strLen {
			return nil, ErrBufferTooSmall
		}
		return appendJSONBytes(dst, bin[5:5+strLen])

	case TypeArray:
		return appendArray(dst, bin, depth)

	case TypeObject:
		return appendObject(dst, bin, depth)

	default:
		return nil, ErrInvalidJSONB
	}
}

func appendArray(dst, bin []byte, depth int) ([]byte, error) {
	if len(bin) < 9 {
		return nil, ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint32(bin[1:5]))
	if totalLen < 9 || len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}
	elemCount := int(binary.LittleEndian.Uint32(bin[5:9]))
	if elemCount < 0 || elemCount > (totalLen-9)/8 {
		return nil, ErrInvalidJSONB
	}
	payloadStart := 9 + elemCount*8

	dst = append(dst, '[')
	usedBytes := 0
	payloadBudget := totalLen - payloadStart
	for i := range elemCount {
		if i > 0 {
			dst = append(dst, ", "...)
		}
		dirPos := 9 + i*8
		elemOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
		elemLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
		// Elements must live entirely within the payload region and must not
		// overlap (preventing DAG amplification / "billion laughs" DoS).
		if elemLen < 0 || elemOff < payloadStart || elemOff+elemLen > totalLen {
			return nil, ErrInvalidJSONB
		}
		usedBytes += elemLen
		if usedBytes > payloadBudget {
			return nil, ErrInvalidJSONB
		}
		var err error
		dst, err = appendJSONB(dst, bin[elemOff:elemOff+elemLen], depth+1)
		if err != nil {
			return nil, err
		}
	}
	dst = append(dst, ']')
	return dst, nil
}

// appendJSONBytes validates UTF-8 and appends s into dst as a JSON string
// literal with JSON-compliant escaping. Unlike strconv.Quote (which emits Go
// escapes such as \x7f that are INVALID in JSON), control characters are
// escaped as \u00XX and only standard JSON short escapes are used.
func appendJSONBytes(dst, s []byte) ([]byte, error) {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if jsonSafeByte[c] {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(s[i:])
			if r == utf8.RuneError && size == 1 {
				return nil, ErrInvalidUTF8
			}
			i += size
			continue
		}
		if i > start {
			dst = append(dst, s[start:i]...)
		}
		i++
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			const hex = "0123456789abcdef"
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
		start = i
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	dst = append(dst, '"')
	return dst, nil
}

func appendObject(dst, bin []byte, depth int) ([]byte, error) {
	if len(bin) < 9 {
		return nil, ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint32(bin[1:5]))
	if totalLen < 9 || len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}
	numPairs := int(binary.LittleEndian.Uint32(bin[5:9]))
	if numPairs < 0 || numPairs > (totalLen-9)/16 {
		return nil, ErrInvalidJSONB
	}
	payloadStart := 9 + numPairs*16

	dst = append(dst, '{')
	usedBytes := 0
	payloadBudget := totalLen - payloadStart
	for i := range numPairs {
		if i > 0 {
			dst = append(dst, ", "...)
		}
		dirPos := 9 + i*16
		keyOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
		keyLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
		valOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
		valLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))

		// Keys and values must live entirely within the payload region and
		// stay within the payload byte budget to prevent DAG amplification.
		if keyLen < 0 || valLen < 0 ||
			keyOff < payloadStart || keyOff+keyLen > totalLen ||
			valOff < payloadStart || valOff+valLen > totalLen {
			return nil, ErrInvalidJSONB
		}
		usedBytes += keyLen + valLen
		if usedBytes > payloadBudget {
			return nil, ErrInvalidJSONB
		}

		var err error
		dst, err = appendJSONBytes(dst, bin[keyOff:keyOff+keyLen])
		if err != nil {
			return nil, err
		}
		dst = append(dst, ": "...)
		dst, err = appendJSONB(dst, bin[valOff:valOff+valLen], depth+1)
		if err != nil {
			return nil, err
		}
	}
	dst = append(dst, '}')
	return dst, nil
}
