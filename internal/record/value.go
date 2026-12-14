package record

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
)

// Value is an unboxed tagged column value (zero heap boxing for scalars,
// UUIDs, and ToastPointers).
type Value struct {
	typ     Type
	toasted bool
	i64     int64
	u32     uint32
	raw16   [16]byte
	str     string
	bytes   []byte
	fields  []Value
}

// NullValue returns a SQL NULL Value.
func NullValue() Value {
	return Value{typ: TypeNull}
}

// BoolValue returns a boolean Value.
func BoolValue(v bool) Value {
	var i int64
	if v {
		i = 1
	}
	return Value{typ: TypeBool, i64: i}
}

// IntValue returns a 64-bit signed integer Value.
func IntValue(v int64) Value {
	return Value{typ: TypeInt, i64: v}
}

func canonicalFloat64(v float64) float64 {
	if math.IsNaN(v) {
		return math.Float64frombits(CanonicalNaNBits)
	}
	if v == 0 {
		return 0
	}
	return v
}

// FloatValue returns a canonicalized IEEE-754 float64 Value (-0.0 -> +0.0,
// all NaN bit patterns -> CanonicalNaNBits).
func FloatValue(v float64) Value {
	bits := math.Float64bits(canonicalFloat64(v))
	return Value{typ: TypeFloat, i64: int64(bits)}
}

// TextValue wraps s as a TypeText Value (UTF-8 is validated on schema/encode/key paths).
func TextValue(v string) Value {
	return Value{typ: TypeText, str: v}
}

// BlobValue clones v and returns a TypeBlob Value.
func BlobValue(v []byte) Value {
	if len(v) == 0 {
		return Value{typ: TypeBlob, bytes: []byte{}}
	}
	return Value{typ: TypeBlob, bytes: slices.Clone(v)}
}

// DateValue returns a TypeDate Value representing days since 1970-01-01.
func DateValue(days int32) Value {
	return Value{typ: TypeDate, i64: int64(days)}
}

// TimeValue validates nanos in [0, MaxTimeNanos) and returns a TypeTime Value.
func TimeValue(nanos int64) (Value, error) {
	if nanos < 0 || nanos >= MaxTimeNanos {
		return Value{}, fmt.Errorf("%w: time nanoseconds %d out of [0, %d)", ErrValueOutOfRange, nanos, MaxTimeNanos)
	}
	return Value{typ: TypeTime, i64: nanos}, nil
}

// TimestampValue validates nanos <= MaxTimestampNanos and returns a TypeTimestamp Value.
func TimestampValue(unixSec int64, nanos uint32) (Value, error) {
	if nanos > MaxTimestampNanos {
		return Value{}, fmt.Errorf("%w: timestamp nanoseconds %d > %d", ErrValueOutOfRange, nanos, MaxTimestampNanos)
	}
	return Value{typ: TypeTimestamp, i64: unixSec, u32: nanos}, nil
}

// ParseTimestamp parses an RFC3339Nano timestamp, validates the timezone offset
// within ±23:59, and normalizes to UTC.
func ParseTimestamp(rfc3339 string) (Value, error) {
	t, err := time.Parse(time.RFC3339Nano, rfc3339)
	if err != nil {
		return Value{}, fmt.Errorf("%w: %w", ErrValueOutOfRange, err)
	}
	_, offset := t.Zone()
	if offset < -MaxTimezoneOffsetSec || offset > MaxTimezoneOffsetSec {
		return Value{}, fmt.Errorf("%w: timezone offset %d exceeds ±23:59", ErrValueOutOfRange, offset)
	}
	utc := t.UTC()
	return TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
}

// UUIDValue returns a 16-byte TypeUUID Value.
func UUIDValue(v [16]byte) Value {
	return Value{typ: TypeUUID, raw16: v}
}

// EnumValue returns a signed int16 ordinal TypeEnum Value.
func EnumValue(ordinal int16) Value {
	return Value{typ: TypeEnum, i64: int64(ordinal)}
}

// JSONBValue validates bin recursively across all JSONB tags (0x00..0x07),
// clones bin, and returns a TypeJSON Value.
func JSONBValue(bin []byte) (Value, error) {
	if err := validateJSONBFull(bin); err != nil {
		return Value{}, err
	}
	return Value{typ: TypeJSON, bytes: slices.Clone(bin)}, nil
}

// JSONTextValue parses rawJSON via internal/jsonb and returns a TypeJSON Value.
func JSONTextValue(rawJSON []byte) (Value, error) {
	bin, err := jsonb.Encode(rawJSON)
	if err != nil {
		if errors.Is(err, jsonb.ErrVarLengthTooLarge) {
			return Value{}, fmt.Errorf("%w: %w", ErrValueTooLarge, err)
		}
		return Value{}, fmt.Errorf("%w: %w", ErrInvalidJSONB, err)
	}
	return Value{typ: TypeJSON, bytes: bin}, nil
}

// StructValue deep-clones fields and returns a TypeStruct Value.
func StructValue(fields []Value) Value {
	cloned := make([]Value, len(fields))
	for i := range fields {
		cloned[i] = fields[i].Clone()
	}
	return Value{typ: TypeStruct, fields: cloned}
}

// ToastValue wraps a validated 20-byte ToastPointer for a ToastEligible logical type.
func ToastValue(logicalType Type, ptr ToastPointer) (Value, error) {
	if !logicalType.ToastEligible() {
		return Value{}, fmt.Errorf("%w: type %s is not toast-eligible", ErrInvalidArgument, logicalType)
	}
	if err := ValidateToastPointer(ptr); err != nil {
		return Value{}, err
	}
	if logicalType == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
		return Value{}, ErrStructTooLarge
	}
	var packed [16]byte
	binary.LittleEndian.PutUint32(packed[0:4], uint32(ptr.FirstPageID))
	binary.LittleEndian.PutUint32(packed[4:8], ptr.TotalByteLen)
	binary.LittleEndian.PutUint32(packed[8:12], ptr.ChunkCount)
	binary.LittleEndian.PutUint32(packed[12:16], ptr.PlainCRC32C)
	return Value{typ: logicalType, toasted: true, raw16: packed}, nil
}

// Type returns TypeNull when NULL, or the logical Type (including for ToastValue).
func (v Value) Type() Type { return v.typ }

// IsNull reports whether v is SQL NULL.
func (v Value) IsNull() bool { return v.typ == TypeNull }

// IsToast reports whether v holds an out-of-line ToastPointer.
func (v Value) IsToast() bool { return v.toasted }

// Bool returns the boolean value when Type() == TypeBool.
func (v Value) Bool() bool { return v.typ == TypeBool && v.i64 != 0 }

// Int64 returns the int64 value when Type() == TypeInt.
func (v Value) Int64() int64 { return v.i64 }

// Float64 returns the canonical float64 value when Type() == TypeFloat.
func (v Value) Float64() float64 { return math.Float64frombits(uint64(v.i64)) }

// Text returns the string payload when Type() == TypeText.
func (v Value) Text() string { return v.str }

// Bytes returns a capacity-clamped slice for TypeBlob or TypeJSON.
func (v Value) Bytes() []byte {
	if (v.typ != TypeBlob && v.typ != TypeJSON) || v.toasted {
		return nil
	}
	return slices.Clip(v.bytes)
}

// DateDays returns the signed epoch-day offset when Type() == TypeDate.
func (v Value) DateDays() int32 { return int32(v.i64) }

// TimeNanos returns nanoseconds since midnight when Type() == TypeTime.
func (v Value) TimeNanos() int64 { return v.i64 }

// Timestamp returns UTC Unix seconds and nanoseconds when Type() == TypeTimestamp.
func (v Value) Timestamp() (unixSec int64, nanos uint32) {
	return v.i64, v.u32
}

// UUID returns the 16-byte UUID when Type() == TypeUUID.
func (v Value) UUID() [16]byte { return v.raw16 }

// Enum returns the signed int16 ordinal when Type() == TypeEnum.
func (v Value) Enum() int16 { return int16(v.i64) }

// StructFields returns a capacity-clamped slice of fields for an inline TypeStruct.
func (v Value) StructFields() []Value {
	if v.typ != TypeStruct || v.toasted {
		return nil
	}
	return slices.Clip(v.fields)
}

// Toast returns the unpacked ToastPointer when IsToast() is true.
func (v Value) Toast() ToastPointer {
	if !v.toasted {
		return ToastPointer{}
	}
	return ToastPointer{
		FirstPageID:  page.ID(binary.LittleEndian.Uint32(v.raw16[0:4])),
		TotalByteLen: binary.LittleEndian.Uint32(v.raw16[4:8]),
		ChunkCount:   binary.LittleEndian.Uint32(v.raw16[8:12]),
		PlainCRC32C:  binary.LittleEndian.Uint32(v.raw16[12:16]),
	}
}

// Clone returns an isolated copy of v, deep-cloning slice-backed types
// (TypeBlob, TypeJSON, TypeStruct) and performing zero allocations for scalars,
// TypeNull, TypeText, TypeUUID, and ToastValue.
func (v Value) Clone() Value {
	if v.toasted {
		return v
	}
	switch v.typ {
	case TypeBlob, TypeJSON:
		out := v
		if len(v.bytes) == 0 {
			out.bytes = []byte{}
		} else {
			out.bytes = slices.Clone(v.bytes)
		}
		return out
	case TypeStruct:
		out := v
		cloned := make([]Value, len(v.fields))
		for i := range v.fields {
			cloned[i] = v.fields[i].Clone()
		}
		out.fields = cloned
		return out
	default:
		return v
	}
}

func mapJSONBFullErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, jsonb.ErrVarLengthTooLarge) {
		return ErrValueTooLarge
	}
	if errors.Is(err, jsonb.ErrInvalidUTF8) {
		return fmt.Errorf("%w: %w", ErrInvalidJSONB, ErrInvalidUTF8)
	}
	return ErrInvalidJSONB
}

func mapJSONBRootO1Err(err error) error {
	if err == nil {
		return nil
	}
	return ErrInvalidJSONB
}

func validateJSONBFull(bin []byte) error {
	return mapJSONBFullErr(jsonb.Validate(bin))
}

// validateJSONBRootO1 checks O(1) root-header framing across all 8 JSONB tags on decode.
func validateJSONBRootO1(bin []byte) error {
	return mapJSONBRootO1Err(jsonb.ValidateRootO1(bin))
}
