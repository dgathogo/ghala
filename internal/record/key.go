package record

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
)

const (
	keyNullFirst byte = 0x00
	keyNonNull   byte = 0x01
	keyNullLast  byte = 0x02

	keyNonCanonicalNegZero uint64 = 0x7fffffffffffffff
	keyCanonicalNaNEncoded uint64 = 0xfff8000000000000
	keyPosInfEncoded       uint64 = 0xfff0000000000000
	keyNegInfEncoded       uint64 = 0x000fffffffffffff
)

// KeyColumnSpec configures memcomparable encoding and ordering for one index key column.
type KeyColumnSpec struct {
	Type       Type
	Desc       bool
	NullsFirst bool
	EnumID     int
}

func validateKeySpecs(specs []KeyColumnSpec) error {
	if len(specs) == 0 || len(specs) > MaxKeyColumns {
		return ErrInvalidKeySpec
	}
	for i, spec := range specs {
		if !spec.Type.ValidColumnType() {
			return fmt.Errorf("%w: key column %d invalid type %v", ErrInvalidKeySpec, i, spec.Type)
		}
		if !spec.Type.KeyOrderable() {
			return fmt.Errorf("%w: %w: key column %d type %v", ErrTypeMismatch, ErrUnsupportedKeyType, i, spec.Type)
		}
	}
	return nil
}

func validateKeyOperand(spec KeyColumnSpec, v Value) error {
	if v.IsToast() {
		return fmt.Errorf("%w: TOAST value must be detoasted before key encoding", ErrInvalidArgument)
	}
	if v.IsNull() {
		return nil
	}
	if v.Type() != spec.Type {
		return ErrTypeMismatch
	}
	switch spec.Type {
	case TypeText:
		if !utf8.ValidString(v.Text()) {
			return ErrInvalidUTF8
		}
	case TypeTime:
		if v.TimeNanos() < 0 || v.TimeNanos() >= MaxTimeNanos {
			return ErrValueOutOfRange
		}
	case TypeTimestamp:
		if _, nsec := v.Timestamp(); nsec > MaxTimestampNanos {
			return ErrValueOutOfRange
		}
	}
	return nil
}

// CompareKeyValue compares two Values according to a single KeyColumnSpec.
func CompareKeyValue(spec KeyColumnSpec, a, b Value) (int, error) {
	if err := validateKeySpecs([]KeyColumnSpec{spec}); err != nil {
		return 0, err
	}
	if err := validateKeyOperand(spec, a); err != nil {
		return 0, err
	}
	if err := validateKeyOperand(spec, b); err != nil {
		return 0, err
	}

	if a.IsNull() || b.IsNull() {
		if a.IsNull() && b.IsNull() {
			return 0, nil
		}
		if a.IsNull() {
			if spec.NullsFirst {
				return -1, nil
			}
			return 1, nil
		}
		if spec.NullsFirst {
			return 1, nil
		}
		return -1, nil
	}

	var c int
	switch spec.Type {
	case TypeBool:
		if a.Bool() != b.Bool() {
			if !a.Bool() {
				c = -1
			} else {
				c = 1
			}
		}
	case TypeInt:
		c = cmp.Compare(a.Int64(), b.Int64())
	case TypeFloat:
		c = cmp.Compare(encodeSortableFloatBits(a.Float64()), encodeSortableFloatBits(b.Float64()))
	case TypeText:
		c = cmp.Compare(a.Text(), b.Text())
	case TypeBlob:
		c = bytes.Compare(a.bytes, b.bytes)
	case TypeDate:
		c = cmp.Compare(a.DateDays(), b.DateDays())
	case TypeTime:
		c = cmp.Compare(a.TimeNanos(), b.TimeNanos())
	case TypeTimestamp:
		as, an := a.Timestamp()
		bs, bn := b.Timestamp()
		if as != bs {
			c = cmp.Compare(as, bs)
		} else {
			c = cmp.Compare(an, bn)
		}
	case TypeUUID:
		au := a.UUID()
		bu := b.UUID()
		c = bytes.Compare(au[:], bu[:])
	case TypeEnum:
		c = cmp.Compare(a.Enum(), b.Enum())
	}

	if spec.Desc {
		c = -c
	}
	return c, nil
}

// CompareKeyTuples compares two value tuples according to specs.
func CompareKeyTuples(specs []KeyColumnSpec, a, b []Value) (int, error) {
	if err := validateKeySpecs(specs); err != nil {
		return 0, err
	}
	if len(a) != len(specs) || len(b) != len(specs) {
		return 0, ErrSchemaMismatch
	}
	for i, spec := range specs {
		if err := validateKeyOperand(spec, a[i]); err != nil {
			return 0, err
		}
		if err := validateKeyOperand(spec, b[i]); err != nil {
			return 0, err
		}
	}
	for i, spec := range specs {
		c, err := CompareKeyValue(spec, a[i], b[i])
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return 0, nil
}

// EncodeKey encodes vals according to specs into a memcomparable composite key appended to dst.
func EncodeKey(dst []byte, specs []KeyColumnSpec, vals []Value) ([]byte, error) {
	base := len(dst)
	if err := validateKeySpecs(specs); err != nil {
		return dst[:base], err
	}
	if len(vals) != len(specs) {
		return dst[:base], ErrSchemaMismatch
	}
	out, err := encodeKeyColumns(dst, base, specs, vals)
	if err != nil {
		return dst[:base], err
	}
	return out, nil
}

func encodeKeyColumns(dst []byte, base int, specs []KeyColumnSpec, vals []Value) ([]byte, error) {
	for i, spec := range specs {
		if err := validateKeyOperand(spec, vals[i]); err != nil {
			return dst, err
		}
	}
	for i, spec := range specs {
		v := vals[i]
		if v.IsNull() {
			if len(dst)-base+1 > MaxIndexKeyBytes {
				return dst, ErrIndexKeyTooLarge
			}
			if spec.NullsFirst {
				dst = append(dst, keyNullFirst)
			} else {
				dst = append(dst, keyNullLast)
			}
			continue
		}

		if len(dst)-base+1 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		dst = append(dst, keyNonNull)

		payloadStart := len(dst)
		var err error
		dst, err = encodeKeyPayload(dst, base, spec.Type, v)
		if err != nil {
			return dst, err
		}
		if spec.Desc {
			for k := payloadStart; k < len(dst); k++ {
				dst[k] = ^dst[k]
			}
		}
	}
	return dst, nil
}

func encodeSortableFloatBits(f float64) uint64 {
	bits := math.Float64bits(canonicalFloat64(f))
	if bits&(1<<63) != 0 {
		return ^bits
	}
	return bits ^ (1 << 63)
}

func encodeKeyPayload(dst []byte, base int, typ Type, v Value) ([]byte, error) {
	switch typ {
	case TypeBool:
		if len(dst)-base+1 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		if v.Bool() {
			return append(dst, 0x01), nil
		}
		return append(dst, 0x00), nil
	case TypeInt:
		if len(dst)-base+8 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		return binary.BigEndian.AppendUint64(dst, uint64(v.Int64())^(1<<63)), nil
	case TypeFloat:
		if len(dst)-base+8 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		return binary.BigEndian.AppendUint64(dst, encodeSortableFloatBits(v.Float64())), nil
	case TypeText:
		return encodeEscapedString(dst, base, v.Text())
	case TypeBlob:
		return encodeEscapedBytes(dst, base, v.bytes)
	case TypeDate:
		if len(dst)-base+4 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		return binary.BigEndian.AppendUint32(dst, uint32(v.DateDays())^(1<<31)), nil
	case TypeTime:
		if len(dst)-base+8 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		return binary.BigEndian.AppendUint64(dst, uint64(v.TimeNanos())), nil
	case TypeTimestamp:
		if len(dst)-base+12 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		sec, nsec := v.Timestamp()
		dst = binary.BigEndian.AppendUint64(dst, uint64(sec)^(1<<63))
		return binary.BigEndian.AppendUint32(dst, nsec), nil
	case TypeUUID:
		if len(dst)-base+16 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		u := v.UUID()
		return append(dst, u[:]...), nil
	case TypeEnum:
		if len(dst)-base+2 > MaxIndexKeyBytes {
			return dst, ErrIndexKeyTooLarge
		}
		return binary.BigEndian.AppendUint16(dst, uint16(v.Enum())^0x8000), nil
	default:
		return dst, ErrTypeMismatch
	}
}

func encodeEscapedString(dst []byte, base int, s string) ([]byte, error) {
	for i := range len(s) {
		b := s[i]
		if b == 0x00 {
			if len(dst)-base+2 > MaxIndexKeyBytes {
				return dst, ErrIndexKeyTooLarge
			}
			dst = append(dst, 0x00, 0xFF)
		} else {
			if len(dst)-base+1 > MaxIndexKeyBytes {
				return dst, ErrIndexKeyTooLarge
			}
			dst = append(dst, b)
		}
	}
	if len(dst)-base+2 > MaxIndexKeyBytes {
		return dst, ErrIndexKeyTooLarge
	}
	return append(dst, 0x00, 0x00), nil
}

func encodeEscapedBytes(dst []byte, base int, raw []byte) ([]byte, error) {
	for _, b := range raw {
		if b == 0x00 {
			if len(dst)-base+2 > MaxIndexKeyBytes {
				return dst, ErrIndexKeyTooLarge
			}
			dst = append(dst, 0x00, 0xFF)
		} else {
			if len(dst)-base+1 > MaxIndexKeyBytes {
				return dst, ErrIndexKeyTooLarge
			}
			dst = append(dst, b)
		}
	}
	if len(dst)-base+2 > MaxIndexKeyBytes {
		return dst, ErrIndexKeyTooLarge
	}
	return append(dst, 0x00, 0x00), nil
}

// DecodeKey decodes a memcomparable composite key from src according to specs and appends values to dst.
func DecodeKey(src []byte, specs []KeyColumnSpec, dst []Value) ([]Value, error) {
	base := len(dst)
	if err := validateKeySpecs(specs); err != nil {
		return dst[:base], err
	}
	if len(src) > MaxIndexKeyBytes {
		return dst[:base], ErrCorruptKey
	}

	pos := 0
	for _, spec := range specs {
		if pos >= len(src) {
			return dst[:base], ErrCorruptKey
		}
		tag := src[pos]
		pos++

		switch tag {
		case keyNullFirst:
			if !spec.NullsFirst {
				return dst[:base], ErrCorruptKey
			}
			dst = append(dst, NullValue())
			continue
		case keyNullLast:
			if spec.NullsFirst {
				return dst[:base], ErrCorruptKey
			}
			dst = append(dst, NullValue())
			continue
		case keyNonNull:
		default:
			return dst[:base], ErrCorruptKey
		}

		v, nextPos, err := decodeKeyPayload(src, pos, spec)
		if err != nil {
			return dst[:base], err
		}
		dst = append(dst, v)
		pos = nextPos
	}

	if pos != len(src) {
		return dst[:base], ErrCorruptKey
	}
	return dst, nil
}

func readFixedKeyBytes(src []byte, pos int, dst []byte, desc bool) (int, error) {
	if len(src)-pos < len(dst) {
		return pos, ErrCorruptKey
	}
	copy(dst, src[pos:pos+len(dst)])
	if desc {
		for i := range dst {
			dst[i] = ^dst[i]
		}
	}
	return pos + len(dst), nil
}

func decodeKeyPayload(src []byte, pos int, spec KeyColumnSpec) (Value, int, error) {
	switch spec.Type {
	case TypeBool:
		var b [1]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		switch b[0] {
		case 0x00:
			return BoolValue(false), nextPos, nil
		case 0x01:
			return BoolValue(true), nextPos, nil
		default:
			return Value{}, pos, ErrCorruptKey
		}
	case TypeInt:
		var b [8]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		u := binary.BigEndian.Uint64(b[:]) ^ (1 << 63)
		return IntValue(int64(u)), nextPos, nil
	case TypeFloat:
		var b [8]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		enc := binary.BigEndian.Uint64(b[:])
		if enc == keyNonCanonicalNegZero {
			return Value{}, pos, ErrCorruptKey
		}
		if enc < keyNegInfEncoded || (enc > keyPosInfEncoded && enc != keyCanonicalNaNEncoded) {
			return Value{}, pos, ErrCorruptKey
		}
		var bits uint64
		if enc&(1<<63) != 0 {
			bits = enc ^ (1 << 63)
		} else {
			bits = ^enc
		}
		return FloatValue(math.Float64frombits(bits)), nextPos, nil
	case TypeText:
		raw, nextPos, err := decodeEscapedBytes(src, pos, spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		if !utf8.Valid(raw) {
			return Value{}, pos, fmt.Errorf("%w: %w", ErrCorruptKey, ErrInvalidUTF8)
		}
		return TextValue(string(raw)), nextPos, nil
	case TypeBlob:
		raw, nextPos, err := decodeEscapedBytes(src, pos, spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		return Value{typ: TypeBlob, bytes: raw}, nextPos, nil
	case TypeDate:
		var b [4]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		u := binary.BigEndian.Uint32(b[:]) ^ (1 << 31)
		return DateValue(int32(u)), nextPos, nil
	case TypeTime:
		var b [8]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		u := binary.BigEndian.Uint64(b[:])
		if u >= uint64(MaxTimeNanos) {
			return Value{}, pos, ErrCorruptKey
		}
		return Value{typ: TypeTime, i64: int64(u)}, nextPos, nil
	case TypeTimestamp:
		var b [12]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		sec := int64(binary.BigEndian.Uint64(b[0:8]) ^ (1 << 63))
		nsec := binary.BigEndian.Uint32(b[8:12])
		if nsec > MaxTimestampNanos {
			return Value{}, pos, ErrCorruptKey
		}
		return Value{typ: TypeTimestamp, i64: sec, u32: nsec}, nextPos, nil
	case TypeUUID:
		var u [16]byte
		nextPos, err := readFixedKeyBytes(src, pos, u[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		return UUIDValue(u), nextPos, nil
	case TypeEnum:
		var b [2]byte
		nextPos, err := readFixedKeyBytes(src, pos, b[:], spec.Desc)
		if err != nil {
			return Value{}, pos, err
		}
		u := binary.BigEndian.Uint16(b[:]) ^ 0x8000
		return EnumValue(int16(u)), nextPos, nil
	default:
		return Value{}, pos, ErrCorruptKey
	}
}

func decodeEscapedBytes(src []byte, pos int, desc bool) ([]byte, int, error) {
	var flip byte
	if desc {
		flip = 0xFF
	}
	out := make([]byte, 0, 16)
	for pos < len(src) {
		b := src[pos] ^ flip
		pos++
		if b != 0x00 {
			out = append(out, b)
			continue
		}
		if pos >= len(src) {
			return nil, pos, ErrCorruptKey
		}
		esc := src[pos] ^ flip
		pos++
		switch esc {
		case 0x00:
			return slices.Clip(out), pos, nil
		case 0xFF:
			out = append(out, 0x00)
		default:
			return nil, pos, ErrCorruptKey
		}
	}
	return nil, pos, ErrCorruptKey
}

// AppendRowKey appends a memcomparable 8-byte big-endian signed int64 RowKey to dst.
func AppendRowKey(dst []byte, rowKey int64) []byte {
	return binary.BigEndian.AppendUint64(dst, uint64(rowKey)^(1<<63))
}

// DecodeRowKey decodes an 8-byte memcomparable RowKey from src.
func DecodeRowKey(src []byte) (int64, error) {
	if len(src) != 8 {
		return 0, ErrCorruptKey
	}
	return int64(binary.BigEndian.Uint64(src) ^ (1 << 63)), nil
}
