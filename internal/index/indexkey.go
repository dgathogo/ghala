// Package index owns the physical secondary-index layer: the multi-page
// B+Tree structure that backs every index, and the typed order-preserving key
// encoding that feeds it.
package index

import (
	"encoding/binary"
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
	return EncodeIndexKeyInto(nil, meta, val)
}

// EncodeIndexKeyInto is EncodeIndexKey appending the encoded key to dst, so a
// caller that encodes many keys reuses one buffer instead of allocating per key.
// The returned slice may alias dst; the caller must not retain it past the next
// call. A NULL value returns dst unchanged with ok=false.
func EncodeIndexKeyInto(dst []byte, meta KeyMeta, val any) ([]byte, bool, error) {
	if val == nil {
		return dst, false, nil
	}

	switch meta.TypeID {
	case encoding.TypeInt:
		n, ok := toInt64(val)
		if !ok {
			return dst, false, fmt.Errorf("%w: int key from %T", ErrUnsupportedIndexType, val)
		}
		return appendInt64Key(dst, n), true, nil

	case encoding.TypeDouble:
		f, ok := toFloat64(val)
		if !ok {
			return dst, false, fmt.Errorf("%w: double key from %T", ErrUnsupportedIndexType, val)
		}
		start := len(dst)
		dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
		if err := EncodeDoubleKeyBytes(dst[start:], f); err != nil {
			return dst[:start], false, err
		}
		return dst, true, nil

	case encoding.TypeVarchar:
		s, ok := val.(string)
		if !ok {
			return dst, false, fmt.Errorf("%w: varchar key from %T", ErrUnsupportedIndexType, val)
		}
		if dst == nil && len(s) == 0 {
			return []byte{}, true, nil
		}
		return append(dst, s...), true, nil

	case encoding.TypeBoolean:
		b, ok := val.(bool)
		if !ok {
			return dst, false, fmt.Errorf("%w: bool key from %T", ErrUnsupportedIndexType, val)
		}
		if b {
			return append(dst, 0x01), true, nil
		}
		return append(dst, 0x00), true, nil

	case encoding.TypeUUID:
		u, ok := val.(encoding.UUID)
		if !ok {
			return dst, false, fmt.Errorf("%w: uuid key from %T", ErrUnsupportedIndexType, val)
		}
		return append(dst, u[:]...), true, nil

	case encoding.TypeTimestampTZ:
		ts, ok := asTimestampKey(val)
		if !ok {
			return dst, false, fmt.Errorf(
				"%w: timestamp key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		return appendInt64Key(dst, ts.Nanos), true, nil

	case encoding.TypeDate:
		d, ok := asDateKey(val)
		if !ok {
			return dst, false, fmt.Errorf(
				"%w: date key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		start := len(dst)
		dst = append(dst, 0, 0, 0, 0)
		if err := EncodeDateKeyBytes(dst[start:], d.Days); err != nil {
			return dst[:start], false, err
		}
		return dst, true, nil

	case encoding.TypeTime:
		tod, ok := asTimeOfDayKey(val)
		if !ok {
			return dst, false, fmt.Errorf(
				"%w: time key from %T",
				ErrUnsupportedIndexType,
				val,
			)
		}
		start := len(dst)
		dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
		if err := EncodeTimeOfDayKeyBytes(dst[start:], tod.Nanos); err != nil {
			return dst[:start], false, err
		}
		return dst, true, nil

	case encoding.TypeJSONB:
		b, ok := val.([]byte)
		if !ok {
			return dst, false, fmt.Errorf("%w: jsonb key from %T", ErrUnsupportedIndexType, val)
		}
		if dst == nil && len(b) == 0 {
			return []byte{}, true, nil
		}
		return append(dst, b...), true, nil

	case encoding.TypeBlob:
		b, ok := val.([]byte)
		if !ok {
			return dst, false, fmt.Errorf("%w: blob key from %T", ErrUnsupportedIndexType, val)
		}
		if dst == nil && len(b) == 0 {
			return []byte{}, true, nil
		}
		return append(dst, b...), true, nil

	default:
		// Enum columns: user TypeID at or above encoding.FirstUserTypeID; the
		// declared 16-bit member value is the key identity, sign-flipped so
		// byte order preserves numeric order.
		if meta.TypeID >= encoding.FirstUserTypeID {
			ev, ok := val.(encoding.EnumValue)
			if !ok {
				return dst, false, fmt.Errorf("%w: enum key from %T", ErrUnsupportedIndexType, val)
			}
			start := len(dst)
			dst = append(dst, 0, 0)
			if err := EncodeEnumKeyBytes(dst[start:], ev.Value); err != nil {
				return dst[:start], false, err
			}
			return dst, true, nil
		}
		return dst, false, fmt.Errorf("%w: TypeID %d", ErrUnsupportedIndexType, meta.TypeID)
	}
}

// appendInt64Key appends an 8-byte sign-flipped big-endian int key to dst.
func appendInt64Key(dst []byte, n int64) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
	EncodeInt64KeyBytes(dst[start:], n)
	return dst
}

// nullComponentSentinel encodes a NULL component in a composite key. Every
// component starts with a 1-byte presence tag: 0x00 for NULL, 0x01 followed by
// the escaped, 0x00 0x00-terminated payload for non-NULL. NULL therefore sorts
// strictly before every non-NULL value (including the empty string "").
var nullComponentSentinel = []byte{0x00}

// EncodeCompositeIndexKey encodes a tuple of validated values into one
// order-preserving key for a multi-column index. Each component is encoded
// with EncodeIndexKey, then escaped and terminated so the concatenation is
// unambiguous even for variable-length components: every 0x00 byte in a
// component is escaped to 0x00 0xFF, and each component is terminated by
// 0x00 0x00 (FoundationDB's tuple encoding). A single-component tuple delegates
// to EncodeIndexKey so single-column indexes keep their exact existing encoding.
//
// A NULL component is encoded as nullComponentSentinel so the row is still
// indexed under its leading columns — a leading-prefix probe must find a row
// whose trailing indexed column is NULL. ok reports that no component is NULL,
// so a probe or uniqueness check (which must treat a NULL key as matching
// nothing) skips it; the key is produced regardless.
func EncodeCompositeIndexKey(metas []KeyMeta, vals []any) ([]byte, bool, error) {
	return EncodeCompositeIndexKeyInto(nil, metas, vals)
}

// EncodeCompositeIndexKeyInto is EncodeCompositeIndexKey appending the encoded
// key to dst, so a caller that encodes many keys reuses one buffer. The returned
// slice may alias dst; the caller must not retain it past the next call.
func EncodeCompositeIndexKeyInto(dst []byte, metas []KeyMeta, vals []any) ([]byte, bool, error) {
	if len(metas) == 0 || len(metas) != len(vals) {
		return dst, false, fmt.Errorf(
			"%w: %d key metas for %d values",
			ErrUnsupportedIndexType,
			len(metas),
			len(vals),
		)
	}
	if len(metas) == 1 {
		return EncodeIndexKeyInto(dst, metas[0], vals[0])
	}
	var scratch []byte
	allNonNull := true
	for i := range metas {
		part, ok, err := EncodeIndexKeyInto(scratch[:0], metas[i], vals[i])
		if err != nil {
			return dst, false, err
		}
		if !ok {
			dst = append(dst, nullComponentSentinel...)
			allNonNull = false
			continue
		}
		scratch = part
		dst = appendEscapedComponent(dst, part)
	}
	return dst, allNonNull, nil
}

// CompositePrefixBounds returns the half-open key range [lo, hi) covering
// every composite key whose leading component encodes to lead (as produced by
// EncodeIndexKey). lo is the escaped component followed by the terminator; hi
// is lo with its final byte incremented, so the range selects exactly the keys
// with that leading component. A leading-column equality probe uses [lo, hi);
// the range operators use one side of it.
func CompositePrefixBounds(lead []byte) (lo, hi []byte) {
	return CompositePrefixBoundsInto(nil, nil, lead)
}

// CompositePrefixBoundsInto is CompositePrefixBounds writing lo into loDst and
// hi into hiDst, so a caller that probes repeatedly (an index nested-loop join's
// range probe) reuses two buffers instead of allocating per probe. The returned
// slices may alias the destinations; the caller must not retain them past the
// next call.
func CompositePrefixBoundsInto(loDst, hiDst, lead []byte) (lo, hi []byte) {
	lo = appendEscapedComponent(loDst[:0], lead)
	hi = append(hiDst[:0], lo...)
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
	return CompositePrefixBoundsValuesInto(nil, nil, metas, values)
}

// CompositePrefixBoundsValuesInto is CompositePrefixBoundsValues writing lo into
// loDst and hi into hiDst, so a caller that probes repeatedly reuses two
// buffers. The returned slices may alias the destinations; the caller must not
// retain them past the next call.
func CompositePrefixBoundsValuesInto(
	loDst, hiDst []byte,
	metas []KeyMeta,
	values []any,
) (lo, hi []byte, ok bool, err error) {
	if len(metas) == 0 || len(metas) != len(values) {
		return loDst, hiDst, false, fmt.Errorf(
			"%w: %d key metas for %d values",
			ErrUnsupportedIndexType,
			len(metas),
			len(values),
		)
	}
	lo = loDst[:0]
	var scratch []byte
	for i := range metas {
		part, partOK, encErr := EncodeIndexKeyInto(scratch[:0], metas[i], values[i])
		if encErr != nil {
			return lo, hiDst, false, encErr
		}
		if !partOK {
			return lo, hiDst, false, nil
		}
		scratch = part
		lo = appendEscapedComponent(lo, part)
	}
	hi = append(hiDst[:0], lo...)
	hi[len(hi)-1]++ // lo ends with the 0x00 0x00 terminator; bump to 0x00 0x01
	return lo, hi, true, nil
}

// DecodeIndexKey decodes a value of meta's type from a single-column index key,
// where the whole key is the value. It reverses EncodeIndexKey. It treats key as
// hostile: a key shorter than the type's fixed encoding returns ErrInvalidKeySize,
// and a type with no key encoding returns ErrUnsupportedIndexType.
func DecodeIndexKey(meta KeyMeta, key []byte) (any, error) {
	switch meta.TypeID {
	case encoding.TypeInt:
		if len(key) < 8 {
			return nil, ErrInvalidKeySize
		}
		return int64(binary.BigEndian.Uint64(key[:8]) ^ (1 << 63)), nil

	case encoding.TypeDouble:
		if len(key) < 8 {
			return nil, ErrInvalidKeySize
		}
		return DecodeDoubleKey(binary.BigEndian.Uint64(key[:8])), nil

	case encoding.TypeVarchar:
		return string(key), nil

	case encoding.TypeBoolean:
		if len(key) < 1 {
			return nil, ErrInvalidKeySize
		}
		return key[0] != 0, nil

	case encoding.TypeUUID:
		if len(key) < 16 {
			return nil, ErrInvalidKeySize
		}
		var u encoding.UUID
		copy(u[:], key[:16])
		return u, nil

	case encoding.TypeTimestampTZ:
		if len(key) < 8 {
			return nil, ErrInvalidKeySize
		}
		return encoding.TimestampTZ{Nanos: int64(binary.BigEndian.Uint64(key[:8]) ^ (1 << 63))}, nil

	case encoding.TypeDate:
		if len(key) < 4 {
			return nil, ErrInvalidKeySize
		}
		return encoding.Date{Days: int32(binary.BigEndian.Uint32(key[:4]) ^ 0x80000000)}, nil

	case encoding.TypeTime:
		if len(key) < 8 {
			return nil, ErrInvalidKeySize
		}
		return encoding.TimeOfDay{Nanos: int64(binary.BigEndian.Uint64(key[:8]) ^ (1 << 63))}, nil

	case encoding.TypeJSONB, encoding.TypeBlob:
		out := make([]byte, len(key))
		copy(out, key)
		return out, nil

	default:
		// Enum columns: the declared 16-bit member value, sign-flipped so byte
		// order preserves numeric order, mirroring the int64 encoding.
		if meta.TypeID >= encoding.FirstUserTypeID {
			if len(key) < 2 {
				return nil, ErrInvalidKeySize
			}
			return encoding.EnumValue{
				TypeID: meta.TypeID,
				Value:  int16(binary.BigEndian.Uint16(key[:2]) ^ 0x8000),
			}, nil
		}
		return nil, fmt.Errorf("%w: TypeID %d", ErrUnsupportedIndexType, meta.TypeID)
	}
}

// DecodeCompositeComponentsInto decodes the escaped, terminated components of a
// composite index key into dst, one value per meta. It reverses the encoding
// appendEscapedComponent writes: each component is unescaped (0x00 0xFF -> 0x00)
// and terminated by 0x00 0x00, then decoded by its column type. It is the
// trailing-column decoder for a leading-prefix probe, where the key's leading
// components are already known from the probe. scratch backs the unescaping; a
// caller that decodes repeatedly passes a reused buffer and keeps the returned
// one, so a probe allocates no scratch per candidate. It treats key as hostile:
// a truncated component, a bad escape, a missing terminator, or trailing bytes
// after the last component returns ErrInvalidKeySize.
func DecodeCompositeComponentsInto(
	dst []any,
	metas []KeyMeta,
	key, scratch []byte,
) ([]any, []byte, error) {
	if len(metas) == 0 {
		return dst, scratch, fmt.Errorf("%w: no key metas", ErrUnsupportedIndexType)
	}
	dst = dst[:0]
	for i := range metas {
		comp, rest, isNull, ok := nextComponent(scratch[:0], key)
		if !ok {
			return dst, scratch, ErrInvalidKeySize
		}
		scratch = comp
		key = rest
		if isNull {
			dst = append(dst, nil)
			continue
		}
		val, err := DecodeIndexKey(metas[i], comp)
		if err != nil {
			return dst, scratch, err
		}
		dst = append(dst, val)
	}
	if len(key) != 0 {
		return dst, scratch, ErrInvalidKeySize
	}
	return dst, scratch, nil
}

// nextComponent unescapes the next component from key into scratch, returning
// the unescaped bytes and the remaining key. isNull reports a NULL-component
// sentinel (0x00 0x01), for which comp is empty. ok is false when key holds no
// complete component: it ends before a terminator, or carries a 0x00 byte that
// is neither an escaped NUL (0x00 0xFF), a terminator (0x00 0x00), nor the
// sentinel (0x00 0x01).
func nextComponent(scratch, key []byte) (comp, rest []byte, isNull, ok bool) {
	if len(key) == 0 {
		return nil, nil, false, false
	}
	switch key[0] {
	case 0x00:
		return scratch[:0], key[1:], true, true
	case 0x01:
		key = key[1:]
	default:
		return nil, nil, false, false
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		if b != 0x00 {
			scratch = append(scratch, b)
			continue
		}
		if i+1 >= len(key) {
			return nil, nil, false, false
		}
		switch key[i+1] {
		case 0xFF:
			scratch = append(scratch, 0x00)
			i++
		case 0x00:
			return scratch, key[i+2:], false, true
		default:
			return nil, nil, false, false
		}
	}
	return nil, nil, false, false
}

// appendEscapedComponent appends one non-NULL encoded component to a composite
// key: leading 0x01 tag (sorting after 0x00 NULL), payload with 0x00 escaped
// as 0x00 0xFF, and 0x00 0x00 terminator.
func appendEscapedComponent(dst, part []byte) []byte {
	dst = append(dst, 0x01)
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
