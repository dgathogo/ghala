package jsonb

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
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

	// MaxDepth bounds JSONB container nesting across validators, renderers,
	// comparators, and hashers.
	MaxDepth = 1024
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

	// ErrNotAnArray indicates an indexed lookup was performed on a non-array JSONB value.
	ErrNotAnArray = errors.New("JSONB value is not an array")

	// ErrBufferTooSmall indicates the buffer provided is smaller than the required type size.
	ErrBufferTooSmall = errors.New("buffer too small for type encoding")

	// ErrVarLengthTooLarge indicates a JSONB string or container exceeds MaxVarLength (16 MiB).
	ErrVarLengthTooLarge = errors.New("JSONB value length exceeds MaxVarLength")

	// ErrInvalidUTF8 indicates a JSONB string contains invalid UTF-8 bytes.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence in JSONB string")

	// ErrInvalidJSONPath indicates a malformed JSON path expression.
	ErrInvalidJSONPath = errors.New("invalid JSON path")
)

var errTruncatedJSONB = fmt.Errorf("%w: %w", ErrInvalidJSONB, ErrBufferTooSmall)

// Encode validates raw JSON, sorts object keys lexicographically, and produces
// a binary JSONB representation.
//
// Encoding is single-pass: values are read directly from the jsontext.Decoder
// token stream into pooled staging buffers, avoiding the intermediate
// map[string]any / []any unmarshal and quadratic prefix recopying.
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
	enc := acquireEncoder(rawJSON)
	defer releaseEncoder(enc, len(rawJSON))
	if err := enc.encodeTopLevel(); err != nil {
		return nil, err
	}
	out := make([]byte, len(enc.buf))
	copy(out, enc.buf)
	return out, nil
}

const (
	maxPooledBufBytes   = 256 << 10
	maxPooledStackElems = 4096
)

// kvPair tracks where an object member's key and encoded value landed relative to container base.
type kvPair struct {
	keyStart, keyEnd int
	valStart, valEnd int
}

type elemRef struct {
	start, end int
}

type streamEncoder struct {
	reader  bytes.Reader
	dec     *jsontext.Decoder
	buf     []byte
	scratch []byte
	pairs   []kvPair
	elems   []elemRef
}

var encoderPool = sync.Pool{
	New: func() any {
		return &streamEncoder{
			buf:     make([]byte, 0, 256),
			scratch: make([]byte, 0, 256),
		}
	},
}

func acquireEncoder(rawJSON []byte) *streamEncoder {
	enc := encoderPool.Get().(*streamEncoder)
	enc.reader.Reset(rawJSON)
	if enc.dec == nil {
		enc.dec = jsontext.NewDecoder(&enc.reader, jsontext.AllowDuplicateNames(true))
	} else {
		enc.dec.Reset(&enc.reader, jsontext.AllowDuplicateNames(true))
	}
	enc.buf = enc.buf[:0]
	enc.scratch = enc.scratch[:0]
	enc.pairs = enc.pairs[:0]
	enc.elems = enc.elems[:0]
	return enc
}

func releaseEncoder(enc *streamEncoder, inputLen int) {
	enc.pairs = enc.pairs[:0]
	enc.elems = enc.elems[:0]
	enc.buf = enc.buf[:0]
	enc.scratch = enc.scratch[:0]
	enc.reader.Reset(nil)
	if inputLen <= maxPooledBufBytes &&
		cap(enc.buf) <= maxPooledBufBytes &&
		cap(enc.scratch) <= maxPooledBufBytes &&
		cap(enc.pairs) <= maxPooledStackElems &&
		cap(enc.elems) <= maxPooledStackElems {
		encoderPool.Put(enc)
	}
}

func (e *streamEncoder) encodeTopLevel() error {
	if err := e.encodeValue(0); err != nil {
		return err
	}
	// Reject any trailing content after the single top-level JSON value
	// (equivalent to a validity pre-check, without a second full parse).
	if _, err := e.dec.ReadToken(); !errors.Is(err, io.EOF) {
		return ErrInvalidJSON
	}
	return nil
}

func (e *streamEncoder) encodeValue(depth int) error {
	if depth > MaxDepth {
		return ErrInvalidJSON
	}
	tok, err := e.dec.ReadToken()
	if err != nil {
		return ErrInvalidJSON
	}
	return e.encodeTokenValue(tok, depth)
}

func (e *streamEncoder) encodeTokenValue(tok jsontext.Token, depth int) error {
	if depth > MaxDepth {
		return ErrInvalidJSON
	}
	switch tok.Kind() {
	case jsontext.KindBeginObject:
		return e.encodeObject(depth + 1)
	case jsontext.KindBeginArray:
		return e.encodeArray(depth + 1)
	case jsontext.KindString:
		s := tok.String()
		if len(s) > MaxVarLength {
			return ErrVarLengthTooLarge
		}
		e.buf = append(e.buf, byte(TypeString))
		e.buf = binary.LittleEndian.AppendUint32(e.buf, uint32(len(s)))
		e.buf = append(e.buf, s...)
		return nil
	case jsontext.KindNumber:
		raw := tok.String()
		if raw != "-0" && !strings.ContainsAny(raw, ".eE") {
			if iv, err := strconv.ParseInt(raw, 10, 64); err == nil {
				e.buf = append(e.buf, byte(TypeInt64))
				e.buf = binary.LittleEndian.AppendUint64(e.buf, uint64(iv))
				return nil
			}
		}
		f, err := tok.Float()
		if err != nil {
			return ErrInvalidJSON
		}
		e.buf = append(e.buf, byte(TypeNumber))
		e.buf = binary.LittleEndian.AppendUint64(e.buf, math.Float64bits(f))
		return nil
	case jsontext.KindTrue:
		e.buf = append(e.buf, byte(TypeTrue))
		return nil
	case jsontext.KindFalse:
		e.buf = append(e.buf, byte(TypeFalse))
		return nil
	case jsontext.KindNull:
		e.buf = append(e.buf, byte(TypeNull))
		return nil
	default:
		return ErrInvalidJSON
	}
}

func (e *streamEncoder) encodeObject(depth int) error {
	base := len(e.buf)
	pairBase := len(e.pairs)
	for e.dec.PeekKind() != jsontext.KindEndObject {
		keyTok, err := e.dec.ReadToken()
		if err != nil {
			return ErrInvalidJSON
		}
		if keyTok.Kind() != jsontext.KindString {
			return ErrInvalidJSON
		}
		keyStart := len(e.buf) - base
		e.buf = append(e.buf, keyTok.String()...)
		keyEnd := len(e.buf) - base
		if keyEnd-keyStart > MaxVarLength {
			return ErrVarLengthTooLarge
		}
		valStart := len(e.buf) - base
		if err := e.encodeValue(depth); err != nil {
			return err
		}
		e.pairs = append(e.pairs, kvPair{
			keyStart: keyStart,
			keyEnd:   keyEnd,
			valStart: valStart,
			valEnd:   len(e.buf) - base,
		})
		numPairs := len(e.pairs) - pairBase
		if numPairs > MaxVarLength/16 || 9+numPairs*16+(len(e.buf)-base) > MaxVarLength {
			return ErrVarLengthTooLarge
		}
	}
	if _, err := e.dec.ReadToken(); err != nil { // consume '}'
		return ErrInvalidJSON
	}

	pairs := e.pairs[pairBase:]
	numPairs := len(pairs)
	if numPairs > MaxVarLength/16 {
		return ErrVarLengthTooLarge
	}

	payloadBytes := len(e.buf) - base
	dirSize := numPairs * 16
	payloadStart := 9 + dirSize
	total := payloadStart + payloadBytes
	if total > MaxVarLength {
		return ErrVarLengthTooLarge
	}

	// Stage only this object's child keys & values into scratch, sort by key,
	// reject duplicates (strict RFC 7493), then assemble into e.buf[base:] in place.
	e.scratch = append(e.scratch[:0], e.buf[base:]...)
	slices.SortFunc(pairs, func(a, b kvPair) int {
		return bytes.Compare(e.scratch[a.keyStart:a.keyEnd], e.scratch[b.keyStart:b.keyEnd])
	})
	for i := 1; i < numPairs; i++ {
		pa := pairs[i-1]
		pb := pairs[i]
		if bytes.Equal(e.scratch[pa.keyStart:pa.keyEnd], e.scratch[pb.keyStart:pb.keyEnd]) {
			return ErrInvalidJSON
		}
	}

	e.buf = slices.Grow(e.buf[:base], total)
	e.buf = e.buf[:base+payloadStart]
	e.buf[base] = byte(TypeObject)
	binary.LittleEndian.PutUint32(e.buf[base+1:base+5], uint32(total))
	binary.LittleEndian.PutUint32(e.buf[base+5:base+9], uint32(numPairs))
	dirStart := base + 9

	offset := payloadStart
	for slot := range pairs {
		p := &pairs[slot]
		keyOff := offset
		keyLen := p.keyEnd - p.keyStart
		e.buf = append(e.buf, e.scratch[p.keyStart:p.keyEnd]...)
		offset += keyLen

		valOff := offset
		valLen := p.valEnd - p.valStart
		e.buf = append(e.buf, e.scratch[p.valStart:p.valEnd]...)
		offset += valLen

		dirPos := dirStart + slot*16
		binary.LittleEndian.PutUint32(e.buf[dirPos:dirPos+4], uint32(keyOff))
		binary.LittleEndian.PutUint32(e.buf[dirPos+4:dirPos+8], uint32(keyLen))
		binary.LittleEndian.PutUint32(e.buf[dirPos+8:dirPos+12], uint32(valOff))
		binary.LittleEndian.PutUint32(e.buf[dirPos+12:dirPos+16], uint32(valLen))
	}
	e.pairs = e.pairs[:pairBase]
	return nil
}

func (e *streamEncoder) encodeArray(depth int) error {
	base := len(e.buf)
	elemBase := len(e.elems)
	for e.dec.PeekKind() != jsontext.KindEndArray {
		start := len(e.buf)
		if err := e.encodeValue(depth); err != nil {
			return err
		}
		e.elems = append(e.elems, elemRef{start: start - base, end: len(e.buf) - base})
		elemCount := len(e.elems) - elemBase
		if elemCount > MaxVarLength/8 || 9+elemCount*8+(len(e.buf)-base) > MaxVarLength {
			return ErrVarLengthTooLarge
		}
	}
	if _, err := e.dec.ReadToken(); err != nil { // consume ']'
		return ErrInvalidJSON
	}

	elems := e.elems[elemBase:]
	elemCount := len(elems)
	if elemCount > MaxVarLength/8 {
		return ErrVarLengthTooLarge
	}
	headerLen := 9 + elemCount*8
	payloadBytes := len(e.buf) - base
	total := headerLen + payloadBytes
	if total > MaxVarLength {
		return ErrVarLengthTooLarge
	}

	e.buf = slices.Grow(e.buf, headerLen)
	e.buf = e.buf[:base+total]
	copy(e.buf[base+headerLen:base+total], e.buf[base:base+payloadBytes])
	e.buf[base] = byte(TypeArray)
	binary.LittleEndian.PutUint32(e.buf[base+1:base+5], uint32(total))
	binary.LittleEndian.PutUint32(e.buf[base+5:base+9], uint32(elemCount))
	dirStart := base + 9

	for i, el := range elems {
		dirPos := dirStart + i*8
		binary.LittleEndian.PutUint32(e.buf[dirPos:dirPos+4], uint32(headerLen+el.start))
		binary.LittleEndian.PutUint32(e.buf[dirPos+4:dirPos+8], uint32(el.end-el.start))
	}
	e.elems = e.elems[:elemBase]
	return nil
}

// Get looks up a key in a JSONB object using O(log K) binary search on the sorted key directory.
// Returns a zero-copy slice of the child JSONB value, or an error.
func Get(bin []byte, targetKey string) ([]byte, error) {
	if len(bin) == 0 {
		return nil, errTruncatedJSONB
	}
	if Type(bin[0]) != TypeObject {
		return nil, ErrNotAnObject
	}

	numPairs, payloadStart, err := containerHeader(bin, 16)
	if err != nil {
		return nil, err
	}

	// Binary search across the sorted key directory.
	lo, hi := 0, numPairs
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		dirPos := 9 + mid*16
		keyOff := binary.LittleEndian.Uint32(bin[dirPos : dirPos+4])
		keyLen := binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8])
		if uint64(keyOff) < uint64(payloadStart) || uint64(keyOff)+uint64(keyLen) > uint64(len(bin)) {
			return nil, ErrInvalidJSONB
		}
		kStart := int(keyOff)
		kEnd := kStart + int(keyLen)
		c := compareBytesString(bin[kStart:kEnd], targetKey)
		if c < 0 {
			lo = mid + 1
		} else if c > 0 {
			hi = mid
		} else {
			valOff := binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12])
			valLen := binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16])
			if valLen == 0 || uint64(valOff) < uint64(payloadStart) ||
				uint64(valOff)+uint64(valLen) > uint64(len(bin)) {
				return nil, ErrInvalidJSONB
			}
			vStart := int(valOff)
			return bin[vStart : vStart+int(valLen)], nil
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

func trimPathRoot(path string) (string, error) {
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
	return rest, nil
}

func nextPathStep(p string) (step pathStep, rest string, err error) {
	if p[0] == '.' {
		return pathStep{}, "", ErrInvalidJSONPath
	}
	if p[0] == '[' {
		closeIdx := strings.IndexByte(p[1:], ']')
		if closeIdx <= 0 {
			return pathStep{}, "", ErrInvalidJSONPath
		}
		arrIdx := 0
		for i := range closeIdx {
			ch := p[1+i]
			if ch < '0' || ch > '9' {
				return pathStep{}, "", ErrInvalidJSONPath
			}
			if arrIdx > (math.MaxInt-int(ch-'0'))/10 {
				return pathStep{}, "", ErrInvalidJSONPath
			}
			arrIdx = arrIdx*10 + int(ch-'0')
		}
		rest = p[2+closeIdx:]
		if len(rest) > 0 {
			if rest[0] == '.' {
				rest = rest[1:]
				if rest == "" {
					return pathStep{}, "", ErrInvalidJSONPath
				}
			} else if rest[0] != '[' {
				return pathStep{}, "", ErrInvalidJSONPath
			}
		}
		return pathStep{isIndex: true, index: arrIdx}, rest, nil
	}

	sep := len(p)
	for i := range len(p) {
		if p[i] == '.' || p[i] == '[' {
			sep = i
			break
		}
	}
	key := p[:sep]
	rest = p[sep:]
	if len(rest) > 0 && rest[0] == '.' {
		rest = rest[1:]
		if rest == "" {
			return pathStep{}, "", ErrInvalidJSONPath
		}
	}
	return pathStep{key: key}, rest, nil
}

func validatePath(path string) (string, error) {
	rest, err := trimPathRoot(path)
	if err != nil {
		return "", err
	}
	for p := rest; len(p) > 0; {
		if _, p, err = nextPathStep(p); err != nil {
			return "", err
		}
	}
	return rest, nil
}

func evalPathStep(cur []byte, step pathStep) ([]byte, error) {
	if step.isIndex {
		next, err := GetIndex(cur, step.index)
		if err != nil {
			if errors.Is(err, ErrIndexOutOfBounds) || errors.Is(err, ErrNotAnArray) {
				return nil, nil
			}
			return nil, err
		}
		return next, nil
	}
	next, err := Get(cur, step.key)
	if err != nil {
		if errors.Is(err, ErrKeyNotFound) || errors.Is(err, ErrNotAnObject) {
			return nil, nil
		}
		return nil, err
	}
	return next, nil
}

type pathStep struct {
	isIndex bool
	key     string
	index   int
}

// CompiledPath holds a pre-parsed and validated JSON path for zero-alloc traversal.
type CompiledPath struct {
	steps []pathStep
	valid bool
}

// CompilePath parses and validates path into a reusable CompiledPath.
func CompilePath(path string) (CompiledPath, error) {
	rest, err := trimPathRoot(path)
	if err != nil {
		return CompiledPath{}, err
	}
	if rest == "" {
		return CompiledPath{valid: true}, nil
	}
	var steps []pathStep
	for len(rest) > 0 {
		var step pathStep
		step, rest, err = nextPathStep(rest)
		if err != nil {
			return CompiledPath{}, err
		}
		steps = append(steps, step)
	}
	return CompiledPath{steps: steps, valid: true}, nil
}

// GetCompiledPath traverses a JSONB value using a precompiled path with zero allocations.
func GetCompiledPath(bin []byte, cp CompiledPath) ([]byte, error) {
	if !cp.valid {
		return nil, ErrInvalidJSONPath
	}
	if len(bin) == 0 || len(cp.steps) == 0 {
		if len(bin) == 0 {
			return nil, nil
		}
		return bin, nil
	}
	cur := bin
	for i := range cp.steps {
		if len(cur) == 0 || Type(cur[0]) == TypeNull {
			return nil, nil
		}
		next, err := evalPathStep(cur, cp.steps[i])
		if err != nil || next == nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// GetPath traverses a JSONB value using a dot/bracket path such as "$.kind",
// "$.items[1200].val", or "items[0]". Missing keys, out-of-bounds indices, and
// container mismatches return (nil, nil); malformed path syntax or corrupted
// payloads return an error.
func GetPath(bin []byte, path string) ([]byte, error) {
	p, err := validatePath(path)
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
		var step pathStep
		step, p, err = nextPathStep(p)
		if err != nil {
			return nil, err
		}
		cur, err = evalPathStep(cur, step)
		if err != nil || cur == nil {
			return nil, err
		}
	}
	return cur, nil
}

// DecodeScalar decodes a JSONB value into a native Go scalar (nil, bool, int64,
// float64, string) or canonical JSON string for nested objects and arrays.
func DecodeScalar(bin []byte) (any, error) {
	if len(bin) == 0 {
		return nil, nil
	}
	switch Type(bin[0]) {
	case TypeNull:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return nil, nil
	case TypeTrue:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return true, nil
	case TypeFalse:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return false, nil
	case TypeInt64:
		if len(bin) < 9 {
			return nil, errTruncatedJSONB
		}
		if len(bin) != 9 {
			return nil, ErrInvalidJSONB
		}
		return int64(binary.LittleEndian.Uint64(bin[1:9])), nil
	case TypeNumber:
		if len(bin) < 9 {
			return nil, errTruncatedJSONB
		}
		if len(bin) != 9 {
			return nil, ErrInvalidJSONB
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, ErrInvalidJSONB
		}
		return f, nil
	case TypeString:
		raw, err := StringBytes(bin)
		if err != nil {
			return nil, err
		}
		return string(raw), nil
	case TypeObject, TypeArray:
		return ToJSONString(bin)
	default:
		return nil, ErrInvalidJSONB
	}
}

// GetIndex retrieves an element by index from a JSONB array in O(1) time.
// Returns a zero-copy slice of the element, or an error.
func GetIndex(bin []byte, index int) ([]byte, error) {
	if len(bin) == 0 {
		return nil, errTruncatedJSONB
	}
	if Type(bin[0]) != TypeArray {
		return nil, ErrNotAnArray
	}

	elemCount, payloadStart, err := containerHeader(bin, 8)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= elemCount {
		return nil, ErrIndexOutOfBounds
	}

	dirPos := 9 + index*8
	elemOff := binary.LittleEndian.Uint32(bin[dirPos : dirPos+4])
	elemLen := binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8])
	if elemLen == 0 || uint64(elemOff) < uint64(payloadStart) ||
		uint64(elemOff)+uint64(elemLen) > uint64(len(bin)) {
		return nil, ErrInvalidJSONB
	}

	eStart := int(elemOff)
	return bin[eStart : eStart+int(elemLen)], nil
}

// AppendJSON appends canonical formatted JSON text for the binary JSONB
// payload bin to dst and returns the extended buffer.
func AppendJSON(dst, bin []byte) ([]byte, error) {
	if err := ValidateRootO1(bin); err != nil {
		return dst, err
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
		return len(bin) - len(bin)/4 + 64
	}
	return len(bin) + 16
}

// appendJSONB recursively appends formatted JSON into dst.
func appendJSONB(dst, bin []byte, depth int) ([]byte, error) {
	if depth > MaxDepth {
		return nil, ErrInvalidJSONB
	}
	if len(bin) == 0 {
		return nil, errTruncatedJSONB
	}

	tag := Type(bin[0])
	switch tag {
	case TypeNull:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return append(dst, "null"...), nil

	case TypeTrue:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return append(dst, "true"...), nil

	case TypeFalse:
		if len(bin) != 1 {
			return nil, ErrInvalidJSONB
		}
		return append(dst, "false"...), nil

	case TypeNumber:
		if len(bin) < 9 {
			return nil, errTruncatedJSONB
		}
		if len(bin) != 9 {
			return nil, ErrInvalidJSONB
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
			return nil, errTruncatedJSONB
		}
		if len(bin) != 9 {
			return nil, ErrInvalidJSONB
		}
		v := int64(binary.LittleEndian.Uint64(bin[1:9]))
		return strconv.AppendInt(dst, v, 10), nil

	case TypeString:
		s, err := StringBytes(bin)
		if err != nil {
			return nil, err
		}
		return appendJSONBytes(dst, s)

	case TypeArray:
		return appendArray(dst, bin, depth)

	case TypeObject:
		return appendObject(dst, bin, depth)

	default:
		return nil, ErrInvalidJSONB
	}
}

func appendArray(dst, bin []byte, depth int) ([]byte, error) {
	elemCount, err := ValidateArrayDir(bin)
	if err != nil {
		return nil, err
	}
	dst = append(dst, '[')
	for i := range elemCount {
		if i > 0 {
			dst = append(dst, ", "...)
		}
		dst, err = appendJSONB(dst, ArrayElem(bin, i), depth+1)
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
	numPairs, err := ValidateObjectDir(bin)
	if err != nil {
		return nil, err
	}
	dst = append(dst, '{')
	for i := range numPairs {
		if i > 0 {
			dst = append(dst, ", "...)
		}
		k, v := ObjectPair(bin, i)
		dst, err = appendJSONBytes(dst, k)
		if err != nil {
			return nil, err
		}
		dst = append(dst, ": "...)
		dst, err = appendJSONB(dst, v, depth+1)
		if err != nil {
			return nil, err
		}
	}
	dst = append(dst, '}')
	return dst, nil
}

// StringBytes validates and returns the UTF-8 payload slice of a TypeString JSONB value.
func StringBytes(bin []byte) ([]byte, error) {
	if len(bin) < 5 {
		return nil, errTruncatedJSONB
	}
	if Type(bin[0]) != TypeString {
		return nil, ErrInvalidJSONB
	}
	strLen := binary.LittleEndian.Uint32(bin[1:5])
	if strLen > MaxVarLength {
		return nil, ErrVarLengthTooLarge
	}
	need := 5 + int(strLen)
	if len(bin) < need {
		return nil, errTruncatedJSONB
	}
	if len(bin) != need {
		return nil, ErrInvalidJSONB
	}
	raw := bin[5:need]
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: %w", ErrInvalidJSONB, ErrInvalidUTF8)
	}
	return raw, nil
}

type byteSpan struct {
	start int
	end   int
}

func checkDisjointSpans(spans []byteSpan) bool {
	if len(spans) <= 1 {
		return true
	}
	slices.SortFunc(spans, func(a, b byteSpan) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return false
		}
	}
	return true
}

func containerHeader(bin []byte, entryBytes int) (count, payloadStart int, err error) {
	if len(bin) < 9 {
		return 0, 0, errTruncatedJSONB
	}
	totalLen := binary.LittleEndian.Uint32(bin[1:5])
	if totalLen > MaxVarLength {
		return 0, 0, ErrVarLengthTooLarge
	}
	if len(bin) < int(totalLen) {
		return 0, 0, errTruncatedJSONB
	}
	if totalLen < 9 || len(bin) != int(totalLen) {
		return 0, 0, ErrInvalidJSONB
	}
	cnt := binary.LittleEndian.Uint32(bin[5:9])
	if uint64(cnt)*uint64(entryBytes) > uint64(totalLen-9) {
		return 0, 0, ErrInvalidJSONB
	}
	return int(cnt), 9 + int(cnt)*entryBytes, nil
}

// ValidateArrayDir validates a JSONB array header, directory bounds, payload
// budget, and span disjointness (zero-alloc when entries are stored in order).
func ValidateArrayDir(bin []byte) (int, error) {
	if len(bin) == 0 {
		return 0, errTruncatedJSONB
	}
	if Type(bin[0]) != TypeArray {
		return 0, ErrInvalidJSONB
	}
	count, payloadStart, err := containerHeader(bin, 8)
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
			return 0, ErrInvalidJSONB
		}
		usedBytes += uint64(length)
		if usedBytes > payloadBudget {
			return 0, ErrInvalidJSONB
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
		spans := make([]byteSpan, count)
		for i := range count {
			pos := 9 + i*8
			off := int(binary.LittleEndian.Uint32(bin[pos : pos+4]))
			l := int(binary.LittleEndian.Uint32(bin[pos+4 : pos+8]))
			spans[i] = byteSpan{start: off, end: off + l}
		}
		if !checkDisjointSpans(spans) {
			return 0, ErrInvalidJSONB
		}
	}
	return count, nil
}

// ValidateObjectDir validates a JSONB object header, directory bounds, UTF-8
// strictly sorted unique keys, payload budget, and span disjointness
// (zero-alloc when entries are stored in order).
func ValidateObjectDir(bin []byte) (int, error) {
	if len(bin) == 0 {
		return 0, errTruncatedJSONB
	}
	if Type(bin[0]) != TypeObject {
		return 0, ErrInvalidJSONB
	}
	count, payloadStart, err := containerHeader(bin, 16)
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
			return 0, ErrInvalidJSONB
		}
		usedBytes += uint64(kLen) + uint64(vLen)
		if usedBytes > payloadBudget {
			return 0, ErrInvalidJSONB
		}
		kStart := int(kOff)
		kEnd := kStart + int(kLen)
		vStart := int(vOff)
		vEnd := vStart + int(vLen)
		key := bin[kStart:kEnd]
		if !utf8.Valid(key) {
			return 0, fmt.Errorf("%w: %w", ErrInvalidJSONB, ErrInvalidUTF8)
		}
		if i > 0 && bytes.Compare(prevKey, key) >= 0 {
			return 0, ErrInvalidJSONB
		}
		prevKey = key
		if kStart < prevEnd || vStart < kEnd {
			ordered = false
		} else {
			prevEnd = vEnd
		}
	}
	if !ordered {
		spans := make([]byteSpan, 0, count*2)
		for i := range count {
			dirPos := 9 + i*16
			kOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
			kLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
			vOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
			vLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))
			if kLen > 0 {
				spans = append(spans, byteSpan{start: kOff, end: kOff + kLen})
			}
			spans = append(spans, byteSpan{start: vOff, end: vOff + vLen})
		}
		if !checkDisjointSpans(spans) {
			return 0, ErrInvalidJSONB
		}
	}
	return count, nil
}

// ArrayElem returns the zero-copy element slice at idx. Callers must ensure
// bin passed ValidateArrayDir and 0 <= idx < count.
func ArrayElem(bin []byte, idx int) []byte {
	pos := 9 + idx*8
	off := int(binary.LittleEndian.Uint32(bin[pos : pos+4]))
	length := int(binary.LittleEndian.Uint32(bin[pos+4 : pos+8]))
	return bin[off : off+length]
}

// ObjectPair returns the zero-copy (key, val) slices at idx. Callers must
// ensure bin passed ValidateObjectDir and 0 <= idx < count.
func ObjectPair(bin []byte, idx int) (key, val []byte) {
	dirPos := 9 + idx*16
	kOff := int(binary.LittleEndian.Uint32(bin[dirPos : dirPos+4]))
	kLen := int(binary.LittleEndian.Uint32(bin[dirPos+4 : dirPos+8]))
	vOff := int(binary.LittleEndian.Uint32(bin[dirPos+8 : dirPos+12]))
	vLen := int(binary.LittleEndian.Uint32(bin[dirPos+12 : dirPos+16]))
	return bin[kOff : kOff+kLen], bin[vOff : vOff+vLen]
}

// Validate performs full recursive wire validation of bin across tags, exact
// lengths, NaN/Inf, MaxVarLength, UTF-8, sorted keys, disjoint spans, and MaxDepth.
func Validate(bin []byte) error {
	return validateDepth(bin, 0)
}

func validateDepth(bin []byte, depth int) error {
	if depth > MaxDepth {
		return fmt.Errorf("%w: container depth exceeds %d", ErrInvalidJSONB, MaxDepth)
	}
	if len(bin) == 0 {
		return errTruncatedJSONB
	}
	switch Type(bin[0]) {
	case TypeNull, TypeTrue, TypeFalse:
		if len(bin) != 1 {
			return ErrInvalidJSONB
		}
		return nil
	case TypeInt64:
		if len(bin) < 9 {
			return errTruncatedJSONB
		}
		if len(bin) != 9 {
			return ErrInvalidJSONB
		}
		return nil
	case TypeNumber:
		if len(bin) < 9 {
			return errTruncatedJSONB
		}
		if len(bin) != 9 {
			return ErrInvalidJSONB
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return ErrInvalidJSONB
		}
		return nil
	case TypeString:
		_, err := StringBytes(bin)
		return err
	case TypeArray:
		count, err := ValidateArrayDir(bin)
		if err != nil {
			return err
		}
		for i := range count {
			if err := validateDepth(ArrayElem(bin, i), depth+1); err != nil {
				return err
			}
		}
		return nil
	case TypeObject:
		count, err := ValidateObjectDir(bin)
		if err != nil {
			return err
		}
		for i := range count {
			_, val := ObjectPair(bin, i)
			if err := validateDepth(val, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return ErrInvalidJSONB
	}
}

// ValidateRootO1 performs O(1) root-header framing validation across all 8 tags.
func ValidateRootO1(bin []byte) error {
	if len(bin) == 0 {
		return errTruncatedJSONB
	}
	switch Type(bin[0]) {
	case TypeNull, TypeTrue, TypeFalse:
		if len(bin) != 1 {
			return ErrInvalidJSONB
		}
		return nil
	case TypeInt64:
		if len(bin) < 9 {
			return errTruncatedJSONB
		}
		if len(bin) != 9 {
			return ErrInvalidJSONB
		}
		return nil
	case TypeNumber:
		if len(bin) < 9 {
			return errTruncatedJSONB
		}
		if len(bin) != 9 {
			return ErrInvalidJSONB
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(bin[1:9]))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return ErrInvalidJSONB
		}
		return nil
	case TypeString:
		if len(bin) < 5 {
			return errTruncatedJSONB
		}
		strLen := binary.LittleEndian.Uint32(bin[1:5])
		if strLen > MaxVarLength {
			return ErrVarLengthTooLarge
		}
		need := 5 + int(strLen)
		if len(bin) < need {
			return errTruncatedJSONB
		}
		if len(bin) != need {
			return ErrInvalidJSONB
		}
		return nil
	case TypeArray:
		_, _, err := containerHeader(bin, 8)
		return err
	case TypeObject:
		_, _, err := containerHeader(bin, 16)
		return err
	default:
		return ErrInvalidJSONB
	}
}
