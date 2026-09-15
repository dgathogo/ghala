package catalog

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

// JSONBType represents the 1-byte type tag for binary JSONB elements (SPEC.md § 3).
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

// JSONBIsNull reports whether the binary JSONB represents a JSON `null` literal (SPEC.md § 3).
// This is distinct from SQL NULL (which is marked in a row's NullBitmap).
func JSONBIsNull(bin []byte) bool {
	return len(bin) > 0 && bin[0] == byte(JSONBTypeNull)
}

// EncodeJSONB validates raw JSON, deduplicates object keys, sorts keys lexicographically,
// and produces a binary JSONB representation (SPEC.md § 3).
func EncodeJSONB(rawJSON []byte) ([]byte, error) {
	if err := ValidateJSON(rawJSON); err != nil {
		return nil, err
	}

	decoder := json.NewDecoder(bytes.NewReader(rawJSON))
	decoder.UseNumber()

	var val any
	if err := decoder.Decode(&val); err != nil {
		return nil, ErrInvalidJSON
	}

	return encodeValue(val)
}

// encodeValue recursively encodes an unmarshaled JSON value into binary JSONB.
func encodeValue(val any) ([]byte, error) {
	if val == nil {
		return []byte{byte(JSONBTypeNull)}, nil
	}

	switch v := val.(type) {
	case bool:
		if v {
			return []byte{byte(JSONBTypeTrue)}, nil
		}
		return []byte{byte(JSONBTypeFalse)}, nil

	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, ErrInvalidJSON
		}
		buf := make([]byte, 9)
		buf[0] = byte(JSONBTypeNumber)
		binary.LittleEndian.PutUint64(buf[1:9], math.Float64bits(f))
		return buf, nil

	case float64:
		buf := make([]byte, 9)
		buf[0] = byte(JSONBTypeNumber)
		binary.LittleEndian.PutUint64(buf[1:9], math.Float64bits(v))
		return buf, nil

	case string:
		if len(v) > math.MaxUint16 {
			return nil, ErrVarLengthTooLarge
		}
		buf := make([]byte, 3+len(v))
		buf[0] = byte(JSONBTypeString)
		//nolint:gosec // guarded by MaxUint16 check above
		binary.LittleEndian.PutUint16(buf[1:3], uint16(len(v)))
		copy(buf[3:], v)
		return buf, nil

	case []any:
		return encodeArray(v)

	case map[string]any:
		return encodeObject(v)

	default:
		return nil, ErrInvalidJSON
	}
}

// encodeArray serializes a slice of JSON values into JSONBTypeArray format with an element directory.
func encodeArray(arr []any) ([]byte, error) {
	if len(arr) > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	elemCount := len(arr)
	encodedElems := make([][]byte, elemCount)
	for i, elem := range arr {
		encoded, err := encodeValue(elem)
		if err != nil {
			return nil, err
		}
		encodedElems[i] = encoded
	}

	// Layout:
	// 1 byte: JSONBTypeArray (0x05)
	// 2 bytes: total container length
	// 2 bytes: elemCount
	// elemCount * 4 bytes: directory [offset uint16, len uint16]
	// elements payload
	dirSize := elemCount * 4
	payloadStart := 5 + dirSize

	currentOffset := payloadStart
	for _, e := range encodedElems {
		currentOffset += len(e)
	}

	if currentOffset > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	buf := make([]byte, currentOffset)
	buf[0] = byte(JSONBTypeArray)

	binary.LittleEndian.PutUint16(buf[1:3], uint16(currentOffset))
	//nolint:gosec // guarded by MaxUint16 check above
	binary.LittleEndian.PutUint16(buf[3:5], uint16(elemCount))

	offset := payloadStart
	for i, e := range encodedElems {
		dirPos := 5 + i*4
		//nolint:gosec // offsets within uint16
		binary.LittleEndian.PutUint16(buf[dirPos:dirPos+2], uint16(offset))
		//nolint:gosec // lengths within uint16
		binary.LittleEndian.PutUint16(buf[dirPos+2:dirPos+4], uint16(len(e)))
		copy(buf[offset:offset+len(e)], e)
		offset += len(e)
	}

	return buf, nil
}

type objPair struct {
	key string
	val []byte
}

// encodeObject serializes a JSON object into JSONBTypeObject format with sorted keys and a directory.
func encodeObject(obj map[string]any) ([]byte, error) {
	if len(obj) > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	// Extract and sort keys lexicographically (PostgreSQL compatibility)
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]objPair, 0, len(keys))
	for _, k := range keys {
		encVal, err := encodeValue(obj[k])
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, objPair{key: k, val: encVal})
	}

	numPairs := len(pairs)
	// Layout:
	// 1 byte: JSONBTypeObject (0x06)
	// 2 bytes: total container length
	// 2 bytes: numPairs
	// numPairs * 8 bytes: directory [keyOffset uint16, keyLen uint16, valOffset uint16, valLen uint16]
	// keys & values payload
	dirSize := numPairs * 8
	payloadStart := 5 + dirSize

	currentOffset := payloadStart
	for _, p := range pairs {
		if len(p.key) > math.MaxUint16 {
			return nil, ErrVarLengthTooLarge
		}
		currentOffset += len(p.key) + len(p.val)
	}

	if currentOffset > math.MaxUint16 {
		return nil, ErrVarLengthTooLarge
	}

	buf := make([]byte, currentOffset)
	buf[0] = byte(JSONBTypeObject)

	binary.LittleEndian.PutUint16(buf[1:3], uint16(currentOffset))
	//nolint:gosec // guarded by MaxUint16 check above
	binary.LittleEndian.PutUint16(buf[3:5], uint16(numPairs))

	offset := payloadStart
	for i, p := range pairs {
		dirPos := 5 + i*8

		keyOff := offset
		keyLen := len(p.key)
		copy(buf[keyOff:keyOff+keyLen], p.key)
		offset += keyLen

		valOff := offset
		valLen := len(p.val)
		copy(buf[valOff:valOff+valLen], p.val)
		offset += valLen

		//nolint:gosec // bounded by uint16
		binary.LittleEndian.PutUint16(buf[dirPos:dirPos+2], uint16(keyOff))
		//nolint:gosec // bounded by uint16
		binary.LittleEndian.PutUint16(buf[dirPos+2:dirPos+4], uint16(keyLen))
		//nolint:gosec // bounded by uint16
		binary.LittleEndian.PutUint16(buf[dirPos+4:dirPos+6], uint16(valOff))
		//nolint:gosec // bounded by uint16
		binary.LittleEndian.PutUint16(buf[dirPos+6:dirPos+8], uint16(valLen))
	}

	return buf, nil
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
	if 5+numPairs*8 > totalLen {
		return nil, ErrInvalidJSONB
	}

	// Binary search across the sorted key directory
	idx := sort.Search(numPairs, func(i int) bool {
		dirPos := 5 + i*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		if keyOff+keyLen > totalLen {
			return true
		}
		key := string(bin[keyOff : keyOff+keyLen])
		return key >= targetKey
	})

	if idx < numPairs {
		dirPos := 5 + idx*8
		keyOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
		keyLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
		if keyOff+keyLen > totalLen {
			return nil, ErrInvalidJSONB
		}
		if string(bin[keyOff:keyOff+keyLen]) == targetKey {
			valOff := int(binary.LittleEndian.Uint16(bin[dirPos+4 : dirPos+6]))
			valLen := int(binary.LittleEndian.Uint16(bin[dirPos+6 : dirPos+8]))
			if valOff+valLen > totalLen {
				return nil, ErrInvalidJSONB
			}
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
	if index < 0 || index >= elemCount {
		return nil, ErrJSONBIndexOutOfBounds
	}

	dirPos := 5 + index*4
	if dirPos+4 > totalLen {
		return nil, ErrInvalidJSONB
	}

	elemOff := int(binary.LittleEndian.Uint16(bin[dirPos : dirPos+2]))
	elemLen := int(binary.LittleEndian.Uint16(bin[dirPos+2 : dirPos+4]))
	if elemOff+elemLen > totalLen {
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
	if err := renderJSONB(&b, bin); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// renderJSONB recursively writes formatted JSON into builder b.
func renderJSONB(b *strings.Builder, bin []byte) error {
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
		b.WriteString(strconv.Quote(string(strBytes)))
		return nil

	case JSONBTypeArray:
		return renderArray(b, bin)

	case JSONBTypeObject:
		return renderObject(b, bin)

	default:
		return ErrInvalidJSONB
	}
}

func renderArray(b *strings.Builder, bin []byte) error {
	if len(bin) < 5 {
		return ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return ErrBufferTooSmall
	}
	elemCount := int(binary.LittleEndian.Uint16(bin[3:5]))
	if 5+elemCount*4 > totalLen {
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
		if elemOff+elemLen > totalLen {
			return ErrInvalidJSONB
		}
		if err := renderJSONB(b, bin[elemOff:elemOff+elemLen]); err != nil {
			return err
		}
	}
	b.WriteByte(']')
	return nil
}

func renderObject(b *strings.Builder, bin []byte) error {
	if len(bin) < 5 {
		return ErrBufferTooSmall
	}
	totalLen := int(binary.LittleEndian.Uint16(bin[1:3]))
	if len(bin) < totalLen {
		return ErrBufferTooSmall
	}
	numPairs := int(binary.LittleEndian.Uint16(bin[3:5]))
	if 5+numPairs*8 > totalLen {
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

		if keyOff+keyLen > totalLen || valOff+valLen > totalLen {
			return ErrInvalidJSONB
		}

		keyStr := string(bin[keyOff : keyOff+keyLen])
		b.WriteString(strconv.Quote(keyStr))
		b.WriteString(": ")
		if err := renderJSONB(b, bin[valOff:valOff+valLen]); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}

// EncodeJSONBColumn serializes raw JSON into dst in on-disk column format
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload, SPEC.md § 3).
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

	//nolint:gosec // guarded by MaxUint16 check above
	binary.LittleEndian.PutUint16(dst[:2], uint16(len(bin)))
	copy(dst[2:needed], bin)
	return needed, nil
}

// DecodeJSONBColumn extracts the binary JSONB slice from an on-disk column buffer
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload, SPEC.md § 3).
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
