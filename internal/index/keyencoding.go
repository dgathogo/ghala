// Key byte encodings for index keys: the memcomparable transformations that
// let bytes.Compare order encoded keys like the values they represent. These
// live with the index layer rather than page: the B+Tree stores keys as
// opaque already-ordered bytes and never decodes or compares them by type —
// only the encoder (and the tests pinning its ordering contracts) needs
// these functions.
package index

import (
	"encoding/binary"
	"errors"
	"math"
)

// ErrInvalidKeySize indicates a key buffer is smaller than the required encoding size.
var ErrInvalidKeySize = errors.New("key buffer is smaller than required encoding size")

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

// EncodeEnumKeyBytes encodes a declared int16 member value into a 2-byte
// order-preserving big-endian key (sign bit flipped, mirroring the int64
// encoding, so byte order tracks numeric order including negatives).
func EncodeEnumKeyBytes(dst []byte, value int16) error {
	if len(dst) < 2 {
		return ErrInvalidKeySize
	}
	binary.BigEndian.PutUint16(dst[:2], uint16(value)^0x8000)
	return nil
}
