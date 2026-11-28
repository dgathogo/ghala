package jsonb

import (
	"bytes"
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

	// TypeString indicates a UTF-8 string (uint16 length + bytes).
	TypeString Type = 0x04

	// TypeArray indicates a JSON array with offset directory for O(1) indexed lookup.
	TypeArray Type = 0x05

	// TypeObject indicates a JSON object with sorted key directory for O(log K) binary search.
	TypeObject Type = 0x06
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
		if len(s) > math.MaxUint16 {
			return nil, ErrVarLengthTooLarge
		}
		dst = append(dst, byte(TypeString))
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(s)))
		return append(dst, s...), nil
	case jsontext.KindNumber:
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
	if numPairs > math.MaxUint16 {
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

	dirSize := numPairs * 8
	payloadStart := 5 + dirSize
	total := payloadStart
	for i := range pairs {
		p := &pairs[i]
		if len(p.key) > math.MaxUint16 {
			return nil, ErrVarLengthTooLarge
		}
		total += len(p.key) + (p.end - p.start)
	}
	if total > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	out := make([]byte, 0, len(dst[:base])+total)
	out = append(out, dst[:base]...)
	out = append(out, byte(TypeObject))
	out = binary.LittleEndian.AppendUint16(out, uint16(total))
	out = binary.LittleEndian.AppendUint16(out, uint16(numPairs))
	dirStart := len(out)
	for range pairs {
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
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

		dirPos := dirStart + slot*8
		binary.LittleEndian.PutUint16(out[dirPos:dirPos+2], uint16(keyOff))
		binary.LittleEndian.PutUint16(out[dirPos+2:dirPos+4], uint16(keyLen))
		binary.LittleEndian.PutUint16(out[dirPos+4:dirPos+6], uint16(valOff))
		binary.LittleEndian.PutUint16(out[dirPos+6:dirPos+8], uint16(valLen))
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
	if elemCount > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}
	dirSize := elemCount * 4
	payloadStart := 5 + dirSize

	total := payloadStart
	for _, e := range elems {
		total += e.end - e.start
	}
	if total > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	out := make([]byte, 0, len(dst[:base])+total)
	out = append(out, dst[:base]...)
	out = append(out, byte(TypeArray))
	out = binary.LittleEndian.AppendUint16(out, uint16(total))
	out = binary.LittleEndian.AppendUint16(out, uint16(elemCount))
	dirStart := len(out)
	for range elems {
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
	}

	offset := payloadStart
	for i, e := range elems {
		dirPos := dirStart + i*4
		binary.LittleEndian.PutUint16(out[dirPos:dirPos+2], uint16(offset))
		binary.LittleEndian.PutUint16(out[dirPos+2:dirPos+4], uint16(e.end-e.start))
		out = append(out, dst[e.start:e.end]...)
		offset += e.end - e.start
	}
	return out, nil
}

// Get looks up a key in a JSONB object using O(log K) binary search on the sorted key directory.
// Returns a zero-copy slice of the child JSONB value, or an error.
func Get(bin []byte, targetKey string) ([]byte, error) {
	if len(bin) < 5 {
		return nil, ErrBufferTooSmall
	}
	if Type(bin[0]) != TypeObject {
		return nil, ErrNotAnObject
	}

	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}

	numPairs := int(binary.LittleEndian.Uint16(bin[3:5]))
	payloadStart := 5 + numPairs*8
	if payloadStart > totalLen {
		return nil, ErrInvalidJSONB
	}

	// Binary search across the sorted key directory
	idx := sort.Search(numPairs, func(i int) bool {
		dirPos := 5 + i*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		if keyOff < payloadStart || keyOff+keyLen > totalLen {
			return true
		}
		key := string(bin[keyOff : keyOff+keyLen])
		return key >= targetKey
	})

	if idx < numPairs {
		dirPos := 5 + idx*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		valOff := int(binary.LittleEndian.Uint16(bin[dirPos+4 : dirPos+6]))
		valLen := int(binary.LittleEndian.Uint16(bin[dirPos+6 : dirPos+8]))
		if keyOff < payloadStart || keyOff+keyLen > totalLen ||
			valOff < payloadStart || valOff+valLen > totalLen {
			return nil, ErrInvalidJSONB
		}
		if string(bin[keyOff:keyOff+keyLen]) == targetKey {
			return bin[valOff : valOff+valLen], nil
		}
	}

	return nil, ErrKeyNotFound
}

// GetIndex retrieves an element by index from a JSONB array in O(1) time.
// Returns a zero-copy slice of the element, or an error.
func GetIndex(bin []byte, index int) ([]byte, error) {
	if len(bin) < 5 {
		return nil, ErrBufferTooSmall
	}
	if Type(bin[0]) != TypeArray {
		return nil, ErrNotAnArray
	}

	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return nil, ErrBufferTooSmall
	}

	elemCount := int(binary.LittleEndian.Uint16(bin[3:5]))
	payloadStart := 5 + elemCount*4
	if payloadStart > totalLen {
		return nil, ErrInvalidJSONB
	}
	if index < 0 || index >= elemCount {
		return nil, ErrIndexOutOfBounds
	}

	dirPos := 5 + index*4
	elemOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
	elemLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
	if elemOff < payloadStart || elemOff+elemLen > totalLen {
		return nil, ErrInvalidJSONB
	}

	return bin[elemOff : elemOff+elemLen], nil
}

// ToJSON converts a binary JSONB payload back to canonical formatted JSON string/bytes.
func ToJSON(bin []byte) ([]byte, error) {
	if len(bin) == 0 {
		return nil, ErrBufferTooSmall
	}

	var b strings.Builder
	if err := renderJSONB(&b, bin, 0); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// maxRenderDepth bounds container recursion in renderJSONB. Legitimate
// payloads cannot exceed this (each nesting level costs >= 5 payload bytes of
// a 65535-byte container), so exceeding it implies a self-referential cycle.
const maxRenderDepth = 1024

// renderJSONB recursively writes formatted JSON into builder b.
func renderJSONB(b *strings.Builder, bin []byte, depth int) error {
	if depth > maxRenderDepth {
		return ErrInvalidJSONB
	}
	if len(bin) == 0 {
		return ErrBufferTooSmall
	}

	tag := Type(bin[0])
	switch tag {
	case TypeNull:
		b.WriteString("null")
		return nil

	case TypeTrue:
		b.WriteString("true")
		return nil

	case TypeFalse:
		b.WriteString("false")
		return nil

	case TypeNumber:
		if len(bin) < 9 {
			return ErrBufferTooSmall
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return ErrInvalidJSONB
		}
		const twoTo63 = 9223372036854775808.0
		if f == math.Trunc(f) && f >= -twoTo63 && f < twoTo63 {
			b.WriteString(strconv.FormatInt(int64(f), 10))
		} else {
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		}
		return nil

	case TypeString:
		if len(bin) < 3 {
			return ErrBufferTooSmall
		}
		strLen := int(binary.LittleEndian.Uint16(bin[1:3]))
		if len(bin) < 3+strLen {
			return ErrBufferTooSmall
		}
		strBytes := bin[3 : 3+strLen]
		if !utf8.Valid(strBytes) {
			return ErrInvalidUTF8
		}
		writeJSONString(b, string(strBytes))
		return nil

	case TypeArray:
		return renderArray(b, bin, depth)

	case TypeObject:
		return renderObject(b, bin, depth)

	default:
		return ErrInvalidJSONB
	}
}

func renderArray(b *strings.Builder, bin []byte, depth int) error {
	if len(bin) < 5 {
		return ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return ErrBufferTooSmall
	}
	elemCount := int(binary.LittleEndian.Uint16(bin[3:5]))
	payloadStart := 5 + elemCount*4
	if payloadStart > totalLen {
		return ErrInvalidJSONB
	}

	b.WriteByte('[')
	usedBytes := 0
	payloadBudget := totalLen - payloadStart
	for i := range elemCount {
		if i > 0 {
			b.WriteString(", ")
		}
		dirPos := 5 + i*4
		elemOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		elemLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		// Elements must live entirely within the payload region and must not
		// overlap (preventing DAG amplification / "billion laughs" DoS).
		usedBytes += elemLen
		if elemOff < payloadStart || elemOff+elemLen > totalLen || usedBytes > payloadBudget {
			return ErrInvalidJSONB
		}
		if err := renderJSONB(b, bin[elemOff:elemOff+elemLen], depth+1); err != nil {
			return err
		}
	}
	b.WriteByte(']')
	return nil
}

// writeJSONString writes s into b as a JSON string literal with JSON-compliant
// escaping. Unlike strconv.Quote (which emits Go escapes such as \x7f that are
// INVALID in JSON), control characters are escaped as \u00XX and only the
// standard JSON short escapes (\" \\ \b \f \n \r \t) are used. s must be
// valid UTF-8 (callers validate).
func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				if c < 0x20 || c == 0x7f {
					b.WriteString(`\u00`)
					const hex = "0123456789abcdef"
					b.WriteByte(hex[c>>4])
					b.WriteByte(hex[c&0xf])
				} else {
					b.WriteByte(c)
				}
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	b.WriteByte('"')
}

func renderObject(b *strings.Builder, bin []byte, depth int) error {
	if len(bin) < 5 {
		return ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return ErrBufferTooSmall
	}
	numPairs := int(binary.LittleEndian.Uint16(bin[3:5]))
	payloadStart := 5 + numPairs*8
	if payloadStart > totalLen {
		return ErrInvalidJSONB
	}

	b.WriteByte('{')
	usedBytes := 0
	payloadBudget := totalLen - payloadStart
	for i := range numPairs {
		if i > 0 {
			b.WriteString(", ")
		}
		dirPos := 5 + i*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		valOff := int(binary.LittleEndian.Uint16(bin[dirPos+4 : dirPos+6]))
		valLen := int(binary.LittleEndian.Uint16(bin[dirPos+6 : dirPos+8]))

		// Keys and values must live entirely within the payload region and
		// stay within the payload byte budget to prevent DAG amplification.
		usedBytes += keyLen + valLen
		if keyOff < payloadStart || keyOff+keyLen > totalLen ||
			valOff < payloadStart || valOff+valLen > totalLen ||
			usedBytes > payloadBudget {
			return ErrInvalidJSONB
		}

		keyBytes := bin[keyOff : keyOff+keyLen]
		if !utf8.Valid(keyBytes) {
			return ErrInvalidUTF8
		}
		writeJSONString(b, string(keyBytes))
		b.WriteString(": ")
		if err := renderJSONB(b, bin[valOff:valOff+valLen], depth+1); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}
