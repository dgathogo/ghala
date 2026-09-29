// Package index owns the physical secondary-index layer: the multi-page
// B+Tree structure that backs every index, and the typed order-preserving key
// encoding that feeds it.
package index

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// KeyMeta carries the typed facts key encoding needs from a column: its type
// identity and, for enums, the declared values. It is the narrow seam between
// the index layer and the executor's richer column metadata.
type KeyMeta struct {
	Name       string
	TypeID     encoding.TypeID
	EnumValues []string
}

// EnumTypeIDFloor is the smallest user-declared enum TypeID, matching
// encoding.FirstUserTypeID. Values at or above it are enum types keyed by
// declaration-order index.
const EnumTypeIDFloor = encoding.FirstUserTypeID

// ErrUnsupportedIndexType indicates a value type has no order-preserving key
// encoding.
var ErrUnsupportedIndexType = errors.New("unsupported index key type")

// EncodeIndexKey encodes a validated value into its typed order-preserving
// key bytes. NULL values are excluded from indexes by contract: the second
// return is false and no key is produced. It is defined on KeyMeta rather
// than the executor's column metadata so the index layer stays below exec.
//
// Encodings (all byte-comparable; the memcomparable transforms live in
// keyencoding.go):
//   - int:        8B sign-flipped big-endian
//   - double:     8B memcomparable
//   - varchar:    raw UTF-8 bytes
//   - bool:       1 byte
//   - enum:       2B declaration-order index
//   - uuid:       16B raw
//   - timestamptz: 8B sign-flipped UTC nanos (offset is not part of identity)
//   - decimal:    8B sign-flipped unscaled mantissa (scale is not part of order)
//   - blob/jsonb: raw bytes
func EncodeIndexKey(meta KeyMeta, val any) ([]byte, bool, error) {
	if val == nil {
		return nil, false, nil
	}

	switch meta.TypeID {
	case encoding.TypeInt:
		n, ok := toInt64(val)
		if !ok {
			return nil, false, fmt.Errorf("%w: int key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		EncodeInt64KeyBytes(key, n)
		return key, true, nil

	case encoding.TypeDouble:
		f, ok := toFloat64(val)
		if !ok {
			return nil, false, fmt.Errorf("%w: double key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		if err := EncodeDoubleKeyBytes(key, f); err != nil {
			return nil, false, err
		}
		return key, true, nil

	case encoding.TypeVarchar:
		s, ok := val.(string)
		if !ok {
			return nil, false, fmt.Errorf("%w: varchar key from %T", ErrUnsupportedIndexType, val)
		}
		return []byte(s), true, nil

	case encoding.TypeBoolean:
		b, ok := val.(bool)
		if !ok {
			return nil, false, fmt.Errorf("%w: bool key from %T", ErrUnsupportedIndexType, val)
		}
		if b {
			return []byte{0x01}, true, nil
		}
		return []byte{0x00}, true, nil

	case encoding.TypeUUID:
		u, ok := val.(encoding.UUID)
		if !ok {
			return nil, false, fmt.Errorf("%w: uuid key from %T", ErrUnsupportedIndexType, val)
		}
		return append([]byte(nil), u[:]...), true, nil

	case encoding.TypeTimestampTZ:
		ts, ok := val.(encoding.TimestampTZ)
		if !ok {
			return nil, false, fmt.Errorf("%w: timestamp key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		EncodeInt64KeyBytes(key, ts.Nanos)
		return key, true, nil

	case encoding.TypeDecimal:
		d, ok := val.(encoding.Decimal)
		if !ok {
			return nil, false, fmt.Errorf("%w: decimal key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		EncodeInt64KeyBytes(key, d.Unscaled)
		return key, true, nil

	case encoding.TypeBlob, encoding.TypeJSONB:
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: blob key from %T", ErrUnsupportedIndexType, val)
		}
		return append([]byte(nil), b...), true, nil

	default:
		// Enum columns: user TypeID at or above EnumTypeIDFloor with declared
		// values; the declaration-order index is the key identity.
		if meta.TypeID >= EnumTypeIDFloor && len(meta.EnumValues) > 0 {
			ev, ok := val.(encoding.EnumValue)
			if !ok {
				return nil, false, fmt.Errorf("%w: enum key from %T", ErrUnsupportedIndexType, val)
			}
			if int(ev.Index) >= len(meta.EnumValues) {
				return nil, false, fmt.Errorf("%w: enum index %d out of range", ErrUnsupportedIndexType, ev.Index)
			}
			key := make([]byte, 2)
			if err := EncodeEnumKeyBytes(key, ev.Index); err != nil {
				return nil, false, err
			}
			return key, true, nil
		}
		return nil, false, fmt.Errorf("%w: TypeID %d", ErrUnsupportedIndexType, meta.TypeID)
	}
}

// toInt64 coerces the integer-adjacent runtime value kinds key encoding
// accepts. It mirrors exec's evaluator coercions so a value that compares as
// an int encodes as one.
func toInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case int32:
		return int64(val), true
	default:
		return 0, false
	}
}

// toFloat64 coerces the float-adjacent runtime value kinds key encoding
// accepts, mirroring exec's evaluator coercions.
func toFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case int32:
		return float64(val), true
	default:
		return 0, false
	}
}
