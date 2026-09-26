package page

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
)

// ErrInvalidKeySize indicates a key buffer is smaller than the required encoding size.
var ErrInvalidKeySize = errors.New("key buffer is smaller than required encoding size")

// KeyType enumerates the B+Tree key types with type-specific comparators.
type KeyType uint16

const (
	// KeyTypeUUID compares raw 16-byte UUID keys byte-wise lexicographically.
	KeyTypeUUID KeyType = 1

	// KeyTypeTimestamp compares epoch-nanos timestamp keys.
	KeyTypeTimestamp KeyType = 2

	// KeyTypeDecimal compares unscaled decimal keys.
	KeyTypeDecimal KeyType = 3

	// KeyTypeDouble compares memcomparable big-endian DOUBLE keys.
	KeyTypeDouble KeyType = 4

	// KeyTypeEnum compares 2-byte declaration-order index enum keys.
	KeyTypeEnum KeyType = 5
)

// EncodeDoubleKey encodes a float64 into an 8-byte memcomparable uint64 that sorts correctly
// via bytes.Compare:
//   - Positive floats: flip the sign bit (val ^ (1 << 63)).
//   - Negative floats: flip all bits (^val).
//   - NaN: encoded as 0xFFFFFFFFFFFFFFFF (greater than all non-NaN values).
func EncodeDoubleKey(val float64) uint64 {
	if math.IsNaN(val) {
		return 0xFFFFFFFFFFFFFFFF
	}
	bits := math.Float64bits(val)
	if bits&(1<<63) != 0 {
		return ^bits
	}
	return bits | (1 << 63)
}

// DecodeDoubleKey reverses the memcomparable DOUBLE encoding back to a float64.
func DecodeDoubleKey(encoded uint64) float64 {
	if encoded == 0xFFFFFFFFFFFFFFFF {
		return math.NaN()
	}
	if encoded&(1<<63) != 0 {
		return math.Float64frombits(encoded &^ (1 << 63))
	}
	return math.Float64frombits(^encoded)
}

// EncodeDoubleKeyBytes writes the 8-byte big-endian memcomparable DOUBLE encoding into dst.
func EncodeDoubleKeyBytes(dst []byte, val float64) error {
	if len(dst) < 8 {
		return ErrInvalidKeySize
	}
	binary.BigEndian.PutUint64(dst[:8], EncodeDoubleKey(val))
	return nil
}

// EncodeInt64Key encodes a signed int64 into an 8-byte memcomparable big-endian uint64
// (sign bit flipped) so that byte-wise comparison preserves numeric order.
func EncodeInt64Key(val int64) uint64 {
	return uint64(val) ^ (1 << 63)
}

// EncodeInt64KeyBytes writes the 8-byte big-endian memcomparable int64 encoding into dst.
func EncodeInt64KeyBytes(dst []byte, val int64) []byte {
	binary.BigEndian.PutUint64(dst[:8], EncodeInt64Key(val))
	return dst
}

// CompareUUID compares two 16-byte UUID keys byte-wise lexicographically (RFC 4122).
func CompareUUID(a, b []byte) int {
	return bytes.Compare(a, b)
}

// CompareTimestamp compares two 8-byte epoch-nanos timestamp keys.
func CompareTimestamp(a, b []byte) int {
	return bytes.Compare(a, b)
}

// CompareDecimal compares two 8-byte unscaled decimal keys.
func CompareDecimal(a, b []byte) int {
	return bytes.Compare(a, b)
}

// CompareDouble compares two 8-byte memcomparable big-endian DOUBLE keys.
func CompareDouble(a, b []byte) int {
	return bytes.Compare(a, b)
}

// EncodeEnumKeyBytes encodes an enum declaration index into a 2-byte big-endian key.
func EncodeEnumKeyBytes(dst []byte, index uint16) error {
	if len(dst) < 2 {
		return ErrInvalidKeySize
	}
	binary.BigEndian.PutUint16(dst[:2], index)
	return nil
}

// CompareEnum compares two 2-byte declaration index enum keys.
func CompareEnum(a, b []byte) int {
	return bytes.Compare(a, b)
}

// CompareKeys dispatches to the type-specific comparator for the given key type.
func CompareKeys(keyType KeyType, a, b []byte) int {
	switch keyType {
	case KeyTypeUUID:
		return CompareUUID(a, b)
	case KeyTypeTimestamp:
		return CompareTimestamp(a, b)
	case KeyTypeDecimal:
		return CompareDecimal(a, b)
	case KeyTypeDouble:
		return CompareDouble(a, b)
	case KeyTypeEnum:
		return CompareEnum(a, b)
	default:
		return bytes.Compare(a, b)
	}
}
