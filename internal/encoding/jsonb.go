package encoding

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSONBType represents the 1-byte type tag for binary JSONB elements.
type JSONBType uint8

const (
	// JSONBTypeNull indicates a JSON null value (distinct from SQL NULL).
	JSONBTypeNull JSONBType = 0x00

	// JSONBTypeTrue indicates boolean true.
	JSONBTypeTrue JSONBType = 0x01

	// JSONBTypeFalse indicates boolean false.
	JSONBTypeFalse JSONBType = 0x02

	// JSONBTypeNumber indicates a numeric value stored as IEEE 754 64-bit float.
	JSONBTypeNumber JSONBType = 0x03

	// JSONBTypeString indicates a UTF-8 string (uint16 length + bytes).
	JSONBTypeString JSONBType = 0x04

	// JSONBTypeArray indicates a JSON array with offset directory for O(1) indexed lookup.
	JSONBTypeArray JSONBType = 0x05

	// JSONBTypeObject indicates a JSON object with sorted key directory for O(log K) binary search.
	JSONBTypeObject JSONBType = 0x06
)

var (
	// ErrInvalidJSON indicates input text is not well-formed JSON.
	ErrInvalidJSON = errors.New("invalid JSON input")

	// ErrInvalidJSONB indicates binary JSONB payload is malformed or corrupted.
	ErrInvalidJSONB = errors.New("invalid binary JSONB format")

	// ErrJSONBKeyNotFound indicates the requested key does not exist in the JSONB object.
	ErrJSONBKeyNotFound = errors.New("JSONB object key not found")

	// ErrJSONBIndexOutOfBounds indicates the requested array index is out of bounds.
	ErrJSONBIndexOutOfBounds = errors.New("JSONB array index out of bounds")

	// ErrJSONBNotAnObject indicates a key lookup was performed on a non-object JSONB value.
	ErrJSONBNotAnObject = errors.New("JSONB value is not an object")

	// ErrJSONBNotAnArray indicates an indexed lookup was performed on a non-array JSONB value.
	ErrJSONBNotAnArray = errors.New("JSONB value is not an array")
)

// ValidateJSON checks whether the provided bytes constitute valid JSON.
func ValidateJSON(rawJSON []byte) error {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return ErrInvalidJSON
	}
	if !json.Valid(trimmed) {
		return ErrInvalidJSON
	}
	return nil
}

// JSONBIsNull reports whether the binary JSONB represents a JSON `null` literal.
// This is distinct from SQL NULL (which is marked in a row's null bitmap).
func JSONBIsNull(bin []byte) bool {
	return len(bin) > 0 && bin[0] == byte(JSONBTypeNull)
}

// EncodeJSONB validates raw JSON, deduplicates object keys, sorts keys lexicographically,
// and produces a binary JSONB representation.
//
// Encoding is single-pass: values are read directly from the json.Decoder token
// stream and appended into one output buffer, avoiding the intermediate
// map[string]any / []any unmarshal and a separate json.Valid pre-parse.
func EncodeJSONB(rawJSON []byte) ([]byte, error) {
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		return nil, ErrInvalidJSON
	}

	decoder := json.NewDecoder(bytes.NewReader(rawJSON))
	decoder.UseNumber()

	buf, err := appendStreamValue(make([]byte, 0, 128), decoder)
	if err != nil {
		return nil, err
	}
	// Reject any trailing content after the single top-level JSON value
	// (equivalent to the json.Valid pre-check, without a second full parse).
	if decoder.More() {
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
func appendStreamValue(dst []byte, dec *json.Decoder) ([]byte, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, ErrInvalidJSON
	}
	return appendTokenValue(dst, dec, tok)
}

// appendTokenValue encodes one scalar or container value into dst.
func appendTokenValue(dst []byte, dec *json.Decoder, tok json.Token) ([]byte, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return appendStreamObject(dst, dec)
		case '[':
			return appendStreamArray(dst, dec)
		default:
			return nil, ErrInvalidJSON
		}
	case string:
		if len(t) > math.MaxUint16 {
			return nil, ErrVarLengthTooLarge
		}
		dst = append(dst, byte(JSONBTypeString))
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(t)))
		return append(dst, t...), nil
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return nil, ErrInvalidJSON
		}
		dst = append(dst, byte(JSONBTypeNumber))
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(f)), nil
	case float64:
		dst = append(dst, byte(JSONBTypeNumber))
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(t)), nil
	case bool:
		if t {
			return append(dst, byte(JSONBTypeTrue)), nil
		}
		return append(dst, byte(JSONBTypeFalse)), nil
	case nil:
		return append(dst, byte(JSONBTypeNull)), nil
	default:
		return nil, ErrInvalidJSON
	}
}

// appendStreamObject reads object members from the decoder stream, encoding each
// value into the tail of dst, then assembles the sorted-key JSONB object layout.
func appendStreamObject(dst []byte, dec *json.Decoder) ([]byte, error) {
	base := len(dst)
	var pairs []kvPair
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, ErrInvalidJSON
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, ErrInvalidJSON
		}
		start := len(dst)
		dst, err = appendStreamValue(dst, dec)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, kvPair{key: key, start: start, end: len(dst)})
	}
	if _, err := dec.Token(); err != nil { // consume '}'
		return nil, ErrInvalidJSON
	}

	numPairs := len(pairs)
	if numPairs > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	// Sort member indices by key (stable), keeping the last occurrence of
	// duplicate keys to match map-dedup semantics.
	idx := make([]int, numPairs)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return pairs[idx[a]].key < pairs[idx[b]].key })

	kept := idx[:0:0]
	for r := 0; r < numPairs; {
		e := r
		for e+1 < numPairs && pairs[idx[e+1]].key == pairs[idx[r]].key {
			e++
		}
		kept = append(kept, idx[e])
		r = e + 1
	}

	dirSize := len(kept) * 8
	payloadStart := 5 + dirSize
	total := payloadStart
	for _, pi := range kept {
		p := &pairs[pi]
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
	out = append(out, byte(JSONBTypeObject))
	out = binary.LittleEndian.AppendUint16(out, uint16(total))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(kept)))
	dirStart := len(out)
	for range kept {
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = binary.LittleEndian.AppendUint16(out, 0)
	}

	offset := payloadStart
	for slot, pi := range kept {
		p := &pairs[pi]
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
func appendStreamArray(dst []byte, dec *json.Decoder) ([]byte, error) {
	base := len(dst)
	type elemRef struct{ start, end int }
	var elems []elemRef
	for dec.More() {
		start := len(dst)
		var err error
		dst, err = appendStreamValue(dst, dec)
		if err != nil {
			return nil, err
		}
		elems = append(elems, elemRef{start: start, end: len(dst)})
	}
	if _, err := dec.Token(); err != nil { // consume ']'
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
	out = append(out, byte(JSONBTypeArray))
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

// JSONBGet looks up a key in a JSONB object using O(log K) binary search on the sorted key directory.
// Returns a zero-copy slice of the child JSONB value, or an error.
func JSONBGet(bin []byte, targetKey string) ([]byte, error) {
	if len(bin) < 5 {
		return nil, ErrBufferTooSmall
	}
	if JSONBType(bin[0]) != JSONBTypeObject {
		return nil, ErrJSONBNotAnObject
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

	return nil, ErrJSONBKeyNotFound
}

// JSONBGetIndex retrieves an element by index from a JSONB array in O(1) time.
// Returns a zero-copy slice of the element, or an error.
func JSONBGetIndex(bin []byte, index int) ([]byte, error) {
	if len(bin) < 5 {
		return nil, ErrBufferTooSmall
	}
	if JSONBType(bin[0]) != JSONBTypeArray {
		return nil, ErrJSONBNotAnArray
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
		return nil, ErrJSONBIndexOutOfBounds
	}

	dirPos := 5 + index*4
	elemOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
	elemLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
	if elemOff < payloadStart || elemOff+elemLen > totalLen {
		return nil, ErrInvalidJSONB
	}

	return bin[elemOff : elemOff+elemLen], nil
}

// JSONBToJSON converts a binary JSONB payload back to canonical formatted JSON string/bytes.
func JSONBToJSON(bin []byte) ([]byte, error) {
	if len(bin) == 0 {
		return nil, ErrBufferTooSmall
	}

	var b strings.Builder
	if err := renderJSONB(&b, bin, 0); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// jsonbMaxRenderDepth bounds container recursion in renderJSONB. Legitimate
// payloads cannot exceed this (each nesting level costs >= 5 payload bytes of
// a 65535-byte container), so exceeding it implies a self-referential cycle.
const jsonbMaxRenderDepth = 1024

// renderJSONB recursively writes formatted JSON into builder b.
func renderJSONB(b *strings.Builder, bin []byte, depth int) error {
	if depth > jsonbMaxRenderDepth {
		return ErrInvalidJSONB
	}
	if len(bin) == 0 {
		return ErrBufferTooSmall
	}

	tag := JSONBType(bin[0])
	switch tag {
	case JSONBTypeNull:
		b.WriteString("null")
		return nil

	case JSONBTypeTrue:
		b.WriteString("true")
		return nil

	case JSONBTypeFalse:
		b.WriteString("false")
		return nil

	case JSONBTypeNumber:
		if len(bin) < 9 {
			return ErrBufferTooSmall
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if f == math.Trunc(f) && !math.IsNaN(f) && !math.IsInf(f, 0) {
			b.WriteString(strconv.FormatInt(int64(f), 10))
		} else {
			b.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
		}
		return nil

	case JSONBTypeString:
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

	case JSONBTypeArray:
		return renderArray(b, bin, depth)

	case JSONBTypeObject:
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
	for i := range elemCount {
		if i > 0 {
			b.WriteString(", ")
		}
		dirPos := 5 + i*4
		elemOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		elemLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		// Elements must live entirely within the payload region; an offset into
		// the container's own header would make rendering self-referential.
		if elemOff < payloadStart || elemOff+elemLen > totalLen {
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
	for i := range numPairs {
		if i > 0 {
			b.WriteString(", ")
		}
		dirPos := 5 + i*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		valOff := int(binary.LittleEndian.Uint16(bin[dirPos+4 : dirPos+6]))
		valLen := int(binary.LittleEndian.Uint16(bin[dirPos+6 : dirPos+8]))

		// Keys and values must live entirely within the payload region; offsets
		// into the container's own header would make rendering self-referential.
		if keyOff < payloadStart || keyOff+keyLen > totalLen ||
			valOff < payloadStart || valOff+valLen > totalLen {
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

// EncodeJSONBColumn serializes raw JSON into dst in on-disk column format
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload).
func EncodeJSONBColumn(dst, rawJSON []byte) (int, error) {
	bin, err := EncodeJSONB(rawJSON)
	if err != nil {
		return 0, err
	}
	if len(bin) > math.MaxUint16 {
		return 0, ErrVarLengthTooLarge
	}

	needed := 2 + len(bin)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	binary.LittleEndian.PutUint16(dst[:2], uint16(len(bin)))
	copy(dst[2:needed], bin)
	return needed, nil
}

// DecodeJSONBColumn extracts the binary JSONB slice from an on-disk column buffer
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload).
// Returns the binary JSONB payload, total bytes consumed (2 + len), or an error.
func DecodeJSONBColumn(src []byte) ([]byte, int, error) {
	if len(src) < 2 {
		return nil, 0, ErrBufferTooSmall
	}
	length := int(binary.LittleEndian.Uint16(src[:2]))
	needed := 2 + length
	if len(src) < needed {
		return nil, 0, ErrBufferTooSmall
	}

	return src[2:needed], needed, nil
}
