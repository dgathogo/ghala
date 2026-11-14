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
// identity. It is the narrow seam between the index layer and the executor's
// richer column metadata. Enum keys carry their declared 16-bit member value
// directly — no lookup table is needed.
type KeyMeta struct {
	Name   string
	TypeID encoding.TypeID
}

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
//   - jsonb:      raw bytes
//   - blob:       raw bytes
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
		ts, ok := asTimestampKey(val)
		if !ok {
			return nil, false, fmt.Errorf(
				"%w: timestamp key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		key := make([]byte, 8)
		EncodeInt64KeyBytes(key, ts.Nanos)
		return key, true, nil

	case encoding.TypeDate:
		d, ok := asDateKey(val)
		if !ok {
			return nil, false, fmt.Errorf(
				"%w: date key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		key := make([]byte, 4)
		if err := EncodeDateKeyBytes(key, d.Days); err != nil {
			return nil, false, err
		}
		return key, true, nil

	case encoding.TypeTime:
		tod, ok := asTimeOfDayKey(val)
		if !ok {
			return nil, false, fmt.Errorf(
				"%w: time key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		key := make([]byte, 8)
		if err := EncodeTimeOfDayKeyBytes(key, tod.Nanos); err != nil {
			return nil, false, err
		}
		return key, true, nil

	case encoding.TypeJSONB:
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: jsonb key from %T", ErrUnsupportedIndexType, val)
		}
		return append([]byte(nil), b...), true, nil

	case encoding.TypeBlob:
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: blob key from %T", ErrUnsupportedIndexType, val)
		}
		return append([]byte(nil), b...), true, nil

	default:
		// Enum columns: user TypeID at or above encoding.FirstUserTypeID; the
		// declared 16-bit member value is the key identity, sign-flipped so
		// byte order preserves numeric order.
		if meta.TypeID >= encoding.FirstUserTypeID {
			ev, ok := val.(encoding.EnumValue)
			if !ok {
				return nil, false, fmt.Errorf("%w: enum key from %T", ErrUnsupportedIndexType, val)
			}
			key := make([]byte, 2)
			if err := EncodeEnumKeyBytes(key, ev.Value); err != nil {
				return nil, false, err
			}
			return key, true, nil
		}
		return nil, false, fmt.Errorf("%w: TypeID %d", ErrUnsupportedIndexType, meta.TypeID)
	}
}

// EncodeCompositeIndexKey encodes a tuple of validated values into one
// order-preserving key for a multi-column index. Each component is encoded
// with EncodeIndexKey, then escaped and terminated so the concatenation is
// unambiguous even for variable-length components: every 0x00 byte in a
// component is escaped to 0x00 0xFF, and each component is terminated by
// 0x00 0x00 (FoundationDB's tuple encoding). A component that is NULL excludes
// the whole row from the index, matching the single-column contract: the
// second return is false and no key is produced. A single-component tuple
// delegates to EncodeIndexKey so single-column indexes keep their exact
// existing encoding.
func EncodeCompositeIndexKey(metas []KeyMeta, vals []any) ([]byte, bool, error) {
	if len(metas) == 0 || len(metas) != len(vals) {
		return nil, false, fmt.Errorf(
			"%w: %d key metas for %d values",
			ErrUnsupportedIndexType,
			len(metas),
			len(vals),
		)
	}
	if len(metas) == 1 {
		return EncodeIndexKey(metas[0], vals[0])
	}
	var key []byte
	for i := range metas {
		part, ok, err := EncodeIndexKey(metas[i], vals[i])
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		key = appendEscapedComponent(key, part)
	}
	return key, true, nil
}

// CompositePrefixBounds returns the half-open key range [lo, hi) covering
// every composite key whose leading component encodes to lead (as produced by
// EncodeIndexKey). lo is the escaped component followed by the terminator; hi
// is lo with its final byte incremented, so the range selects exactly the keys
// with that leading component. A leading-column equality probe uses [lo, hi);
// the range operators use one side of it.
func CompositePrefixBounds(lead []byte) (lo, hi []byte) {
	lo = appendEscapedComponent(nil, lead)
	hi = make([]byte, len(lo))
	copy(hi, lo)
	hi[len(hi)-1]++ // lo ends with the 0x00 0x00 terminator; bump to 0x00 0x01
	return lo, hi
}

// CompositePrefixBoundsValues returns the half-open key range [lo, hi) covering
// every composite key whose leading components encode to values under metas. It
// is CompositePrefixBounds generalised to any number of leading components: each
// component is encoded with EncodeIndexKey and escaped/terminated exactly as
// EncodeCompositeIndexKey writes it, and hi is that prefix with its final
// terminator byte incremented. ok is false when any component is NULL, which
// excludes the row from the index by contract.
func CompositePrefixBoundsValues(
	metas []KeyMeta,
	values []any,
) (lo, hi []byte, ok bool, err error) {
	if len(metas) == 0 || len(metas) != len(values) {
		return nil, nil, false, fmt.Errorf(
			"%w: %d key metas for %d values",
			ErrUnsupportedIndexType,
			len(metas),
			len(values),
		)
	}
	for i := range metas {
		part, partOK, encErr := EncodeIndexKey(metas[i], values[i])
		if encErr != nil {
			return nil, nil, false, encErr
		}
		if !partOK {
			return nil, nil, false, nil
		}
		lo = appendEscapedComponent(lo, part)
	}
	hi = make([]byte, len(lo))
	copy(hi, lo)
	hi[len(hi)-1]++ // lo ends with the 0x00 0x00 terminator; bump to 0x00 0x01
	return lo, hi, true, nil
}

// appendEscapedComponent appends one encoded component to a composite key,
// escaping 0x00 as 0x00 0xFF and terminating the component with 0x00 0x00.
// The escaping keeps the concatenation order-preserving and unambiguous: a
// terminator can never be confused with an escaped NUL, and a component that
// is a prefix of another sorts first.
func appendEscapedComponent(dst, part []byte) []byte {
	for _, b := range part {
		if b == 0x00 {
			dst = append(dst, 0x00, 0xFF)
			continue
		}
		dst = append(dst, b)
	}
	return append(dst, 0x00, 0x00)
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
