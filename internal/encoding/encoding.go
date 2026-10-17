// Package encoding provides binary serialization for primitive types, variable-length fields, and JSONB payloads.
package encoding

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// TypeID represents ZenithDB's primitive and user-defined type identifiers.
type TypeID uint16

const (
	// TypeInt represents a 64-bit signed integer (INT / BIGINT).
	TypeInt TypeID = 1

	// TypeBoolean represents an 8-bit boolean (0x00 = false, 0x01 = true).
	TypeBoolean TypeID = 2

	// TypeDouble represents an IEEE 754 64-bit float.
	TypeDouble TypeID = 3

	// TypeUUID represents a raw binary array (UUIDSize bytes, RFC 4122).
	TypeUUID TypeID = 4

	// TypeTimestampTZ represents a timestamp with timezone (TimestampTZSize bytes:
	// IntSize epoch nanos + 2B minute offset).
	TypeTimestampTZ TypeID = 5

	// TypeDecimal represents an arbitrary decimal (DecimalSize bytes:
	// IntSize unscaled value + 1B scale exponent).
	TypeDecimal TypeID = 6

	// TypeVarchar represents a variable-length UTF-8 string (2B length prefix + bytes).
	TypeVarchar TypeID = 7

	// TypeBlob represents variable-length raw binary data (2B length prefix + bytes).
	TypeBlob TypeID = 8

	// TypeEnum represents an enum reference (EnumSize bytes: declared member value).
	TypeEnum TypeID = 9

	// TypeJSONB represents a binary-encoded JSON structure.
	TypeJSONB TypeID = 10

	// TypeComposite represents a flattened user-defined composite type.
	TypeComposite TypeID = 11

	// FirstUserTypeID is the minimum TypeID value assigned to user-defined
	// types (enums and composite types). TypeIDs below it are reserved for
	// base system types.
	FirstUserTypeID TypeID = 100
)

// Fixed byte sizes for ZenithDB primitive types.
const (
	// IntSize is the on-disk size in bytes for INT / BIGINT (Int64 Little-Endian).
	IntSize = 8

	// BooleanSize is the on-disk size in bytes for BOOLEAN (Uint8).
	BooleanSize = 1

	// DoubleSize is the on-disk size in bytes for DOUBLE (Float64 IEEE 754 Little-Endian).
	DoubleSize = 8

	// UUIDSize is the on-disk size in bytes for UUID (raw UUID array).
	UUIDSize = 16

	// TimestampTZSize is the on-disk size in bytes for TIMESTAMP WITH TIMEZONE
	// (IntSize Int64 UTC nanos + 2B Int16 minute offset).
	TimestampTZSize = 10

	// DecimalSize is the on-disk size in bytes for DECIMAL
	// (IntSize Int64 unscaled value + 1B Int8 scale exponent).
	DecimalSize = 9

	// EnumSize is the on-disk size in bytes for ENUM
	// (2B little-endian int16 declared member value).
	EnumSize = 2
)

var (
	// ErrBufferTooSmall indicates the buffer provided is smaller than the required type size.
	ErrBufferTooSmall = errors.New("buffer too small for type encoding")

	// ErrInvalidBoolean indicates the byte value is neither 0x00 (false) nor 0x01 (true).
	ErrInvalidBoolean = errors.New("invalid boolean byte: must be 0x00 or 0x01")

	// ErrInvalidTimestampOffset indicates the minute offset exceeds the valid range [-1439, 1439].
	ErrInvalidTimestampOffset = errors.New(
		"invalid timezone offset: must be between -1439 and 1439 minutes",
	)

	// ErrInvalidDecimalScale indicates the scale exponent is outside the valid range [0, 38].
	ErrInvalidDecimalScale = errors.New("invalid decimal scale: must be between 0 and 38")

	// ErrInvalidUUIDString indicates the string is not a valid 36-character hyphenated UUID.
	ErrInvalidUUIDString = errors.New("invalid UUID string format")
)

// UUID represents a 16-byte raw binary array (RFC 4122).
type UUID [16]byte

// String returns the 36-character hyphenated hexadecimal representation of the UUID.
func (u UUID) String() string {
	var buf [36]byte
	hex.Encode(buf[0:8], u[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], u[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], u[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], u[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], u[10:16])
	return string(buf[:])
}

// ParseUUID parses a canonical 36-character hyphenated UUID string into a UUID.
func ParseUUID(s string) (UUID, error) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return UUID{}, ErrInvalidUUIDString
	}

	var u UUID
	// Decode segments: 8, 4, 4, 4, 12 hex chars -> 4, 2, 2, 2, 6 bytes
	if _, err := hex.Decode(u[0:4], []byte(s[0:8])); err != nil {
		return UUID{}, ErrInvalidUUIDString
	}
	if _, err := hex.Decode(u[4:6], []byte(s[9:13])); err != nil {
		return UUID{}, ErrInvalidUUIDString
	}
	if _, err := hex.Decode(u[6:8], []byte(s[14:18])); err != nil {
		return UUID{}, ErrInvalidUUIDString
	}
	if _, err := hex.Decode(u[8:10], []byte(s[19:23])); err != nil {
		return UUID{}, ErrInvalidUUIDString
	}
	if _, err := hex.Decode(u[10:16], []byte(s[24:36])); err != nil {
		return UUID{}, ErrInvalidUUIDString
	}

	return u, nil
}

// TimestampTZ represents a timestamp with timezone.
// Stored on disk as 8 bytes UTC Epoch Nanos + 2 bytes Minute Offset (10 bytes total).
type TimestampTZ struct {
	Nanos         int64 // UTC nanoseconds since Unix Epoch (Jan 1 1970 00:00:00 UTC)
	OffsetMinutes int16 // Offset from UTC in minutes (range -1439 to 1439)
}

// TimestampTZFromTime constructs a TimestampTZ from a Go time.Time.
func TimestampTZFromTime(t time.Time) TimestampTZ {
	_, offsetSec := t.Zone()
	offsetMinutes := int16(offsetSec / 60)
	return TimestampTZ{
		Nanos:         t.UTC().UnixNano(),
		OffsetMinutes: offsetMinutes,
	}
}

// ToTime converts TimestampTZ to a Go time.Time with a fixed timezone corresponding to OffsetMinutes.
func (tz TimestampTZ) ToTime() time.Time {
	sec := tz.Nanos / 1e9
	nsec := tz.Nanos % 1e9
	if nsec < 0 {
		sec--
		nsec += 1e9
	}

	loc := time.FixedZone("", int(tz.OffsetMinutes)*60)
	return time.Unix(sec, nsec).In(loc)
}

// String returns the canonical RFC 3339 rendering in the stored offset.
func (tz TimestampTZ) String() string {
	return tz.ToTime().Format(time.RFC3339Nano)
}

// ErrInvalidTimestampFormat indicates a timestamp string that is neither an
// RFC 3339 instant nor a date-only literal.
var ErrInvalidTimestampFormat = errors.New(
	"invalid timestamp: must be RFC 3339 (e.g. 2026-09-15T12:00:00Z) or a date (2026-09-15)",
)

// dateOnlyLayout is the date-only literal form accepted wherever a timestamp
// is parsed; it names midnight UTC of that day.
const dateOnlyLayout = "2006-01-02"

// ParseTimestampTZ parses a timestamp literal: an RFC 3339 instant
// (2026-09-15T12:00:00Z, offsets and fractional seconds accepted) or a
// date-only literal (2026-09-15, meaning midnight UTC). The stored offset is
// the literal's own; Nanos is always the UTC instant.
func ParseTimestampTZ(s string) (TimestampTZ, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return TimestampTZFromTime(t), nil
	}
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		return TimestampTZFromTime(t), nil
	}
	return TimestampTZ{}, ErrInvalidTimestampFormat
}

// Decimal represents a fixed-point decimal value.
// Stored on disk as 8 bytes Int64 unscaled value + 1 byte Int8 scale exponent (9 bytes total).
// Value = Unscaled * 10^(-Scale).
type Decimal struct {
	Unscaled int64 // Signed integer mantissa
	Scale    int8  // Exponent: number of digits to the right of decimal point (0 to 38)
}

// Float64 converts the Decimal to a float64 approximation.
func (d Decimal) Float64() float64 {
	return float64(d.Unscaled) * math.Pow10(-int(d.Scale))
}

// String formats the Decimal as a standard numeric string without float precision loss.
func (d Decimal) String() string {
	if d.Scale == 0 {
		return strconv.FormatInt(d.Unscaled, 10)
	}

	negative := d.Unscaled < 0
	unscaledStr := strconv.FormatInt(d.Unscaled, 10)
	if negative {
		unscaledStr = unscaledStr[1:]
	}

	scale := int(d.Scale)
	var b strings.Builder
	if negative {
		b.WriteByte('-')
	}

	if len(unscaledStr) <= scale {
		b.WriteString("0.")
		for range scale - len(unscaledStr) {
			b.WriteByte('0')
		}
		b.WriteString(unscaledStr)
	} else {
		split := len(unscaledStr) - scale
		b.WriteString(unscaledStr[:split])
		b.WriteByte('.')
		b.WriteString(unscaledStr[split:])
	}

	return b.String()
}

// EncodeInt serializes a 64-bit signed integer into dst in Little-Endian format.
func EncodeInt(dst []byte, val int64) error {
	if len(dst) < IntSize {
		return ErrBufferTooSmall
	}
	binary.LittleEndian.PutUint64(dst[:IntSize], uint64(val))
	return nil
}

// DecodeInt deserializes a 64-bit signed integer from src in Little-Endian format.
func DecodeInt(src []byte) (int64, error) {
	if len(src) < IntSize {
		return 0, ErrBufferTooSmall
	}
	return int64(binary.LittleEndian.Uint64(src[:IntSize])), nil
}

// EncodeBoolean serializes a boolean into dst (0x00 for false, 0x01 for true).
func EncodeBoolean(dst []byte, val bool) error {
	if len(dst) < BooleanSize {
		return ErrBufferTooSmall
	}
	if val {
		dst[0] = 0x01
	} else {
		dst[0] = 0x00
	}
	return nil
}

// DecodeBoolean deserializes a boolean from src.
// Returns ErrInvalidBoolean if the byte is neither 0x00 nor 0x01.
func DecodeBoolean(src []byte) (bool, error) {
	if len(src) < BooleanSize {
		return false, ErrBufferTooSmall
	}
	switch src[0] {
	case 0x00:
		return false, nil
	case 0x01:
		return true, nil
	default:
		return false, ErrInvalidBoolean
	}
}

// EncodeDouble serializes a float64 into dst as IEEE 754 Little-Endian binary.
func EncodeDouble(dst []byte, val float64) error {
	if len(dst) < DoubleSize {
		return ErrBufferTooSmall
	}
	binary.LittleEndian.PutUint64(dst[:DoubleSize], math.Float64bits(val))
	return nil
}

// DecodeDouble deserializes a float64 from src as IEEE 754 Little-Endian binary.
func DecodeDouble(src []byte) (float64, error) {
	if len(src) < DoubleSize {
		return 0, ErrBufferTooSmall
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(src[:DoubleSize])), nil
}

// EncodeUUID serializes a 16-byte raw UUID into dst.
func EncodeUUID(dst []byte, val UUID) error {
	if len(dst) < UUIDSize {
		return ErrBufferTooSmall
	}
	copy(dst[:UUIDSize], val[:])
	return nil
}

// DecodeUUID deserializes a 16-byte raw UUID from src.
func DecodeUUID(src []byte) (UUID, error) {
	if len(src) < UUIDSize {
		return UUID{}, ErrBufferTooSmall
	}
	var u UUID
	copy(u[:], src[:UUIDSize])
	return u, nil
}

// EncodeTimestampTZ serializes a TimestampTZ into dst.
// Stored as 8 bytes Int64 UTC nanos + 2 bytes Int16 minute offset (Little-Endian).
func EncodeTimestampTZ(dst []byte, val TimestampTZ) error {
	if len(dst) < TimestampTZSize {
		return ErrBufferTooSmall
	}
	if val.OffsetMinutes < -1439 || val.OffsetMinutes > 1439 {
		return ErrInvalidTimestampOffset
	}

	binary.LittleEndian.PutUint64(dst[0:8], uint64(val.Nanos))
	binary.LittleEndian.PutUint16(dst[8:10], uint16(val.OffsetMinutes))
	return nil
}

// DecodeTimestampTZ deserializes a TimestampTZ from src.
func DecodeTimestampTZ(src []byte) (TimestampTZ, error) {
	if len(src) < TimestampTZSize {
		return TimestampTZ{}, ErrBufferTooSmall
	}

	nanos := int64(binary.LittleEndian.Uint64(src[0:8]))
	offset := int16(binary.LittleEndian.Uint16(src[8:10]))

	if offset < -1439 || offset > 1439 {
		return TimestampTZ{}, ErrInvalidTimestampOffset
	}

	return TimestampTZ{
		Nanos:         nanos,
		OffsetMinutes: offset,
	}, nil
}

// EncodeDecimal serializes a Decimal into dst.
// Stored as 8 bytes Int64 unscaled value + 1 byte Int8 scale exponent (Little-Endian).
func EncodeDecimal(dst []byte, val Decimal) error {
	if len(dst) < DecimalSize {
		return ErrBufferTooSmall
	}
	if val.Scale < 0 || val.Scale > 38 {
		return ErrInvalidDecimalScale
	}

	binary.LittleEndian.PutUint64(dst[0:8], uint64(val.Unscaled))
	dst[8] = byte(val.Scale)
	return nil
}

// DecodeDecimal deserializes a Decimal from src.
func DecodeDecimal(src []byte) (Decimal, error) {
	if len(src) < DecimalSize {
		return Decimal{}, ErrBufferTooSmall
	}

	unscaled := int64(binary.LittleEndian.Uint64(src[0:8]))
	scale := int8(src[8])

	if scale < 0 || scale > 38 {
		return Decimal{}, ErrInvalidDecimalScale
	}

	return Decimal{
		Unscaled: unscaled,
		Scale:    scale,
	}, nil
}

// FixedTypeSize returns the fixed on-disk byte size for a primitive TypeID,
// or (0, false) if the type is variable-length or not fixed.
func FixedTypeSize(t TypeID) (int, bool) {
	switch t {
	case TypeInt:
		return IntSize, true
	case TypeBoolean:
		return BooleanSize, true
	case TypeDouble:
		return DoubleSize, true
	case TypeUUID:
		return UUIDSize, true
	case TypeTimestampTZ:
		return TimestampTZSize, true
	case TypeDecimal:
		return DecimalSize, true
	case TypeEnum:
		return EnumSize, true
	default:
		return 0, false
	}
}
