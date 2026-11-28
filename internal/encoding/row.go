package encoding

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// Row format v3 constants and sentinels.
const (
	// RowFormatV3Tag is the 1-byte version tag identifying a v3 row payload.
	RowFormatV3Tag byte = 0x03

	// MaxRowSize is the maximum binary size of an on-disk row.
	MaxRowSize = 8100
)

var (
	// ErrCorruptedRow indicates a row payload is malformed, truncated, or contains unexpected trailing bytes.
	ErrCorruptedRow = errors.New("corrupted row binary payload")

	// ErrRowTooLarge indicates the encoded row exceeds the MaxRowSize page boundary limit.
	ErrRowTooLarge = errors.New("row size exceeds page limit (8100 bytes)")

	// ErrUnsupportedRowVersion indicates the row header does not carry the expected RowFormatV3Tag version tag.
	ErrUnsupportedRowVersion = errors.New("unsupported row format version")

	// ErrSchemaMismatch indicates the row's physical column count or parent count does not match the schema.
	ErrSchemaMismatch = errors.New("row schema mismatch")

	// ErrTypeMismatch indicates a value passed for encoding does not match the column's expected TypeID.
	ErrTypeMismatch = errors.New("value type mismatch for column encoding")
)

// EnumValue is a resolved enum value in the engine: the column's enum type
// identity and the member's declared 16-bit value. It is directly comparable
// and occupies two bytes of row payload; NULL is owned by the row's null
// bitmap and never appears here.
type EnumValue struct {
	TypeID TypeID
	Value  int16
}

// RowSchema describes the physical layout expected by the row encoder/decoder.
type RowSchema struct {
	Columns     []TypeID // Ordered TypeID for each physical leaf or top-level column
	ParentCount int      // Number of composite parents tracked for parent-null flags
}

// EncodeRow serializes a row of values into dst according to the provided schema.
// Schema ordering is strictly maintained with zero inline tags.
// Returns the total number of bytes written, or an error. A row larger than
// MaxRowSize is rejected with ErrRowTooLarge; use EncodeRowUnbounded to build a
// row that will be split across overflow pages.
func EncodeRow(dst []byte, schema RowSchema, values []any, parentNulls []bool) (int, error) {
	n, err := encodeRow(dst, schema, values, parentNulls)
	if err != nil {
		return 0, err
	}
	if n > MaxRowSize {
		return 0, ErrRowTooLarge
	}
	return n, nil
}

// EncodeRowUnbounded encodes a row without the MaxRowSize limit, allocating a
// buffer sized to the row. The table layer uses it to build a row that will be
// split across overflow pages.
func EncodeRowUnbounded(schema RowSchema, values []any, parentNulls []bool) ([]byte, error) {
	buf := make([]byte, encodedRowSize(schema, values))
	n, err := encodeRow(buf, schema, values, parentNulls)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// encodedRowSize returns an upper bound on the encoded row size. A value whose
// type does not match its column is sized conservatively; encodeRow still
// rejects it with ErrTypeMismatch before writing.
func encodedRowSize(schema RowSchema, values []any) int {
	leafBytes := (len(schema.Columns) + 7) / 8
	parentBytes := (schema.ParentCount + 7) / 8
	size := 4 + leafBytes + parentBytes
	for i, v := range values {
		if i >= len(schema.Columns) {
			break
		}
		if v == nil {
			continue
		}
		switch schema.Columns[i] {
		case TypeInt:
			size += IntSize
		case TypeBoolean:
			size += BooleanSize
		case TypeDouble:
			size += DoubleSize
		case TypeUUID:
			size += UUIDSize
		case TypeTimestampTZ:
			size += TimestampTZSize
		case TypeDate:
			size += DateSize
		case TypeTime:
			size += TimeOfDaySize
		case TypeVarchar:
			if s, ok := v.(string); ok {
				size += 2 + len(s)
			}
		case TypeBlob:
			if b, ok := v.([]byte); ok {
				size += 2 + len(b)
			}
		case TypeJSONB:
			if b, ok := v.([]byte); ok {
				size += 2 + len(b)
			}
		default:
			size += EnumSize
		}
	}
	return size
}

// encodeRow is EncodeRow without the MaxRowSize limit.
func encodeRow(dst []byte, schema RowSchema, values []any, parentNulls []bool) (int, error) {
	colCount := len(schema.Columns)
	if len(values) != colCount {
		return 0, fmt.Errorf(
			"%w: expected %d values, got %d",
			ErrSchemaMismatch,
			colCount,
			len(values),
		)
	}
	if colCount > math.MaxUint16 {
		return 0, fmt.Errorf(
			"%w: column count %d exceeds maximum %d", ErrSchemaMismatch, colCount, math.MaxUint16,
		)
	}
	if schema.ParentCount > math.MaxUint8 {
		return 0, fmt.Errorf(
			"%w: parent count %d exceeds maximum %d", ErrSchemaMismatch, schema.ParentCount, math.MaxUint8,
		)
	}
	if len(parentNulls) > 0 && len(parentNulls) != schema.ParentCount {
		return 0, fmt.Errorf(
			"%w: expected %d parent null flags, got %d",
			ErrSchemaMismatch,
			schema.ParentCount,
			len(parentNulls),
		)
	}

	leafBytes := (colCount + 7) / 8
	parentBytes := (schema.ParentCount + 7) / 8
	bitmapSize := leafBytes + parentBytes
	headerSize := 4 + bitmapSize

	if len(dst) < headerSize {
		return 0, ErrBufferTooSmall
	}

	dst[0] = RowFormatV3Tag
	binary.LittleEndian.PutUint16(dst[1:3], uint16(colCount))
	dst[3] = byte(schema.ParentCount)

	// Clear null bitmap bytes
	clear(dst[4:headerSize])

	// Populate leaf null bits
	for i, v := range values {
		if v == nil {
			dst[4+i/8] |= 1 << uint(i%8)
		}
	}

	// Populate parent null bits
	for p := range parentNulls {
		if parentNulls[p] {
			dst[4+leafBytes+p/8] |= 1 << uint(p%8)
		}
	}

	off := headerSize

	// Encode non-null values sequentially in schema order
	for i, v := range values {
		if v == nil {
			continue
		}

		typeID := schema.Columns[i]
		switch typeID {
		case TypeInt:
			val, ok := toInt64(v)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected int64, got %T", ErrTypeMismatch, i, v)
			}
			if len(dst)-off < IntSize {
				return 0, ErrBufferTooSmall
			}
			binary.LittleEndian.PutUint64(dst[off:off+IntSize], uint64(val))
			off += IntSize

		case TypeBoolean:
			val, ok := v.(bool)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected bool, got %T", ErrTypeMismatch, i, v)
			}
			if len(dst)-off < BooleanSize {
				return 0, ErrBufferTooSmall
			}
			if val {
				dst[off] = 0x01
			} else {
				dst[off] = 0x00
			}
			off += BooleanSize

		case TypeDouble:
			val, ok := toFloat64(v)
			if !ok {
				return 0, fmt.Errorf(
					"%w: column %d expected float64, got %T",
					ErrTypeMismatch,
					i,
					v,
				)
			}
			if len(dst)-off < DoubleSize {
				return 0, ErrBufferTooSmall
			}
			if err := EncodeDouble(dst[off:], val); err != nil {
				return 0, err
			}
			off += DoubleSize

		case TypeUUID:
			val, ok := v.(UUID)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected UUID, got %T", ErrTypeMismatch, i, v)
			}
			if len(dst)-off < UUIDSize {
				return 0, ErrBufferTooSmall
			}
			copy(dst[off:off+UUIDSize], val[:])
			off += UUIDSize

		case TypeTimestampTZ:
			val, ok := v.(TimestampTZ)
			if !ok {
				return 0, fmt.Errorf(
					"%w: column %d expected TimestampTZ, got %T",
					ErrTypeMismatch,
					i,
					v,
				)
			}
			if len(dst)-off < TimestampTZSize {
				return 0, ErrBufferTooSmall
			}
			if err := EncodeTimestampTZ(dst[off:off+TimestampTZSize], val); err != nil {
				return 0, err
			}
			off += TimestampTZSize

		case TypeDate:
			val, ok := v.(Date)
			if !ok {
				return 0, fmt.Errorf(
					"%w: column %d expected Date, got %T",
					ErrTypeMismatch,
					i,
					v,
				)
			}
			if len(dst)-off < DateSize {
				return 0, ErrBufferTooSmall
			}
			if err := EncodeDate(dst[off:off+DateSize], val); err != nil {
				return 0, err
			}
			off += DateSize

		case TypeTime:
			val, ok := v.(TimeOfDay)
			if !ok {
				return 0, fmt.Errorf(
					"%w: column %d expected TimeOfDay, got %T",
					ErrTypeMismatch,
					i,
					v,
				)
			}
			if len(dst)-off < TimeOfDaySize {
				return 0, ErrBufferTooSmall
			}
			if err := EncodeTimeOfDay(dst[off:off+TimeOfDaySize], val); err != nil {
				return 0, err
			}
			off += TimeOfDaySize

		case TypeVarchar:
			val, ok := v.(string)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected string, got %T", ErrTypeMismatch, i, v)
			}
			n, err := EncodeVarchar(dst[off:], val)
			if err != nil {
				return 0, err
			}
			off += n

		case TypeBlob:
			val, ok := v.([]byte)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected []byte, got %T", ErrTypeMismatch, i, v)
			}
			if len(val) > 65535 {
				return 0, ErrVarLengthTooLarge
			}
			needed := 2 + len(val)
			if len(dst)-off < needed {
				return 0, ErrBufferTooSmall
			}
			binary.LittleEndian.PutUint16(dst[off:off+2], uint16(len(val)))
			copy(dst[off+2:off+needed], val)
			off += needed

		case TypeJSONB:
			val, ok := v.([]byte)
			if !ok {
				return 0, fmt.Errorf("%w: column %d expected []byte, got %T", ErrTypeMismatch, i, v)
			}
			if len(val) > 65535 {
				return 0, ErrVarLengthTooLarge
			}
			needed := 2 + len(val)
			if len(dst)-off < needed {
				return 0, ErrBufferTooSmall
			}
			binary.LittleEndian.PutUint16(dst[off:off+2], uint16(len(val)))
			copy(dst[off+2:off+needed], val)
			off += needed

		default:
			// Enum types: either generic TypeEnum or specific user TypeID >= FirstUserTypeID.
			ev, ok := v.(EnumValue)
			if !ok {
				return 0, fmt.Errorf(
					"%w: column %d expected EnumValue, got %T",
					ErrTypeMismatch,
					i,
					v,
				)
			}
			if typeID != TypeEnum && ev.TypeID != typeID {
				return 0, fmt.Errorf(
					"%w: enum TypeID mismatch: expected %d, got %d",
					ErrTypeMismatch,
					typeID,
					ev.TypeID,
				)
			}
			if len(dst)-off < EnumSize {
				return 0, ErrBufferTooSmall
			}
			binary.LittleEndian.PutUint16(dst[off:off+2], uint16(ev.Value))
			off += EnumSize
		}

	}

	return off, nil
}

// DecodeRow deserializes a row binary payload into values and parent-null flags according to schema.
// Rejects unexpected trailing bytes, corrupt fields, or header mismatches.
func DecodeRow(src []byte, schema RowSchema) (values []any, parentNulls []bool, err error) {
	return DecodeRowInto(nil, src, schema)
}

// DecodeRowInto is DecodeRow with a caller-supplied destination for the decoded
// values. dst is resized to len(schema.Columns), reusing its backing array when
// it has the capacity, so a hot caller can decode row after row without
// allocating a fresh values slice. The returned slice aliases dst.
func DecodeRowInto(dst []any, src []byte, schema RowSchema) (values []any, parentNulls []bool, err error) {
	return decodeRowInto(dst, src, schema, nil)
}

// DecodeRowIntoProjected is DecodeRowInto restricted to a projection: only the
// columns whose project[i] is true are materialized, and every other column is
// left nil. The whole row is still walked, so the trailing-bytes check and the
// bounds checks hold exactly as in a full decode; only the materialization of
// unselected values is skipped. A nil project decodes every column.
//
// project must have len == len(schema.Columns). The skip path bounds-checks an
// unselected value but does not validate its contents (a boolean byte or a
// UTF-8 string), since the value is never materialized.
func DecodeRowIntoProjected(
	dst []any,
	src []byte,
	schema RowSchema,
	project []bool,
) (values []any, parentNulls []bool, err error) {
	return decodeRowInto(dst, src, schema, project)
}

// decodeRowInto is the shared body of DecodeRowInto and DecodeRowIntoProjected.
// A nil project decodes every column.
func decodeRowInto(
	dst []any,
	src []byte,
	schema RowSchema,
	project []bool,
) (values []any, parentNulls []bool, err error) {
	if len(src) < 4 {
		return nil, nil, ErrCorruptedRow
	}
	if src[0] != RowFormatV3Tag {
		return nil, nil, ErrUnsupportedRowVersion
	}

	colCount := int(binary.LittleEndian.Uint16(src[1:3]))
	if colCount > len(schema.Columns) {
		return nil, nil, ErrSchemaMismatch
	}
	// A row written before a column was added has fewer physical columns than
	// the current schema; the missing trailing columns read as NULL.

	parentCount := int(src[3])
	if parentCount != schema.ParentCount {
		return nil, nil, ErrSchemaMismatch
	}

	leafBytes := (colCount + 7) / 8
	parentBytes := (parentCount + 7) / 8
	bitmapSize := leafBytes + parentBytes
	headerSize := 4 + bitmapSize

	if len(src) < headerSize {
		return nil, nil, ErrCorruptedRow
	}

	// Decode parent-null flags
	if parentCount > 0 {
		parentNulls = make([]bool, parentCount)
		for p := range parentCount {
			parentNulls[p] = (src[4+leafBytes+p/8] & (1 << uint(p%8))) != 0
		}
	}

	if cap(dst) >= len(schema.Columns) {
		values = dst[:len(schema.Columns)]
		clear(values)
	} else {
		values = make([]any, len(schema.Columns))
	}
	off := headerSize

	// Decode the columns the row actually carries, in schema order. Any schema
	// columns past colCount keep their zero value (nil).
	for i := range colCount {
		expectedType := schema.Columns[i]
		// Check leaf null bit
		if (src[4+i/8] & (1 << uint(i%8))) != 0 {
			values[i] = nil
			continue
		}

		if off >= len(src) {
			return nil, nil, ErrCorruptedRow
		}

		// An unselected column is walked, not materialized: advance past its
		// encoded bytes so the trailing-bytes check still holds.
		if project != nil && i < len(project) && !project[i] {
			next, err := skipValue(src, off, expectedType)
			if err != nil {
				return nil, nil, err
			}
			off = next
			continue
		}

		switch expectedType {
		case TypeInt:
			if len(src)-off < IntSize {
				return nil, nil, ErrCorruptedRow
			}
			val := int64(binary.LittleEndian.Uint64(src[off : off+IntSize]))
			values[i] = val
			off += IntSize

		case TypeBoolean:
			if len(src)-off < BooleanSize {
				return nil, nil, ErrCorruptedRow
			}
			switch src[off] {
			case 0x01:
				values[i] = true
			case 0x00:
				values[i] = false
			default:
				return nil, nil, ErrCorruptedRow
			}
			off += BooleanSize

		case TypeDouble:
			if len(src)-off < DoubleSize {
				return nil, nil, ErrCorruptedRow
			}
			val, err := DecodeDouble(src[off : off+DoubleSize])
			if err != nil {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = val
			off += DoubleSize

		case TypeUUID:
			if len(src)-off < UUIDSize {
				return nil, nil, ErrCorruptedRow
			}
			val, err := DecodeUUID(src[off : off+UUIDSize])
			if err != nil {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = val
			off += UUIDSize

		case TypeTimestampTZ:
			if len(src)-off < TimestampTZSize {
				return nil, nil, ErrCorruptedRow
			}
			val, err := DecodeTimestampTZ(src[off : off+TimestampTZSize])
			if err != nil {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = val
			off += TimestampTZSize

		case TypeDate:
			if len(src)-off < DateSize {
				return nil, nil, ErrCorruptedRow
			}
			val, err := DecodeDate(src[off : off+DateSize])
			if err != nil {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = val
			off += DateSize

		case TypeTime:
			if len(src)-off < TimeOfDaySize {
				return nil, nil, ErrCorruptedRow
			}
			val, err := DecodeTimeOfDay(src[off : off+TimeOfDaySize])
			if err != nil {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = val
			off += TimeOfDaySize

		case TypeVarchar:
			if len(src)-off < 2 {
				return nil, nil, ErrCorruptedRow
			}
			length := int(binary.LittleEndian.Uint16(src[off : off+2]))
			if len(src)-off < 2+length {
				return nil, nil, ErrCorruptedRow
			}
			payload := src[off+2 : off+2+length]
			if !utf8.Valid(payload) {
				return nil, nil, ErrCorruptedRow
			}
			values[i] = string(payload)
			off += 2 + length

		case TypeBlob:
			if len(src)-off < 2 {
				return nil, nil, ErrCorruptedRow
			}
			length := int(binary.LittleEndian.Uint16(src[off : off+2]))
			if len(src)-off < 2+length {
				return nil, nil, ErrCorruptedRow
			}
			payload := make([]byte, length)
			copy(payload, src[off+2:off+2+length])
			values[i] = payload
			off += 2 + length

		case TypeJSONB:
			if len(src)-off < 2 {
				return nil, nil, ErrCorruptedRow
			}
			length := int(binary.LittleEndian.Uint16(src[off : off+2]))
			if len(src)-off < 2+length {
				return nil, nil, ErrCorruptedRow
			}
			payload := make([]byte, length)
			copy(payload, src[off+2:off+2+length])
			values[i] = payload
			off += 2 + length

		default:
			// Enum column: two bytes carrying the declared member value. The
			// schema TypeID is authoritative; no in-payload type tag is stored.
			if len(src)-off < EnumSize {
				return nil, nil, ErrCorruptedRow
			}
			raw := binary.LittleEndian.Uint16(src[off : off+2])
			values[i] = EnumValue{
				TypeID: expectedType,
				Value:  int16(raw),
			}
			off += EnumSize
		}
	}

	// Any unconsumed bytes represent trailing garbage/corruption
	if off != len(src) {
		return nil, nil, ErrCorruptedRow
	}

	return values, parentNulls, nil
}

// skipValue advances off past the encoded value of the given type without
// materializing it, bounds-checking exactly as the decode path does. It backs
// the projected decode: an unselected column is walked, not decoded.
func skipValue(src []byte, off int, t TypeID) (int, error) {
	switch t {
	case TypeInt:
		if len(src)-off < IntSize {
			return 0, ErrCorruptedRow
		}
		return off + IntSize, nil
	case TypeBoolean:
		if len(src)-off < BooleanSize {
			return 0, ErrCorruptedRow
		}
		return off + BooleanSize, nil
	case TypeDouble:
		if len(src)-off < DoubleSize {
			return 0, ErrCorruptedRow
		}
		return off + DoubleSize, nil
	case TypeUUID:
		if len(src)-off < UUIDSize {
			return 0, ErrCorruptedRow
		}
		return off + UUIDSize, nil
	case TypeTimestampTZ:
		if len(src)-off < TimestampTZSize {
			return 0, ErrCorruptedRow
		}
		return off + TimestampTZSize, nil
	case TypeDate:
		if len(src)-off < DateSize {
			return 0, ErrCorruptedRow
		}
		return off + DateSize, nil
	case TypeTime:
		if len(src)-off < TimeOfDaySize {
			return 0, ErrCorruptedRow
		}
		return off + TimeOfDaySize, nil
	case TypeVarchar, TypeBlob, TypeJSONB:
		if len(src)-off < 2 {
			return 0, ErrCorruptedRow
		}
		length := int(binary.LittleEndian.Uint16(src[off : off+2]))
		if len(src)-off < 2+length {
			return 0, ErrCorruptedRow
		}
		return off + 2 + length, nil
	default:
		// Enum column: two bytes carrying the declared member value.
		if len(src)-off < EnumSize {
			return 0, ErrCorruptedRow
		}
		return off + EnumSize, nil
	}
}

func toInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case int32:
		return int64(val), true
	case uint64:
		if val > math.MaxInt64 {
			return 0, false
		}
		return int64(val), true
	case uint32:
		return int64(val), true
	case uint:
		if uint64(val) > math.MaxInt64 {
			return 0, false
		}
		return int64(val), true
	default:
		return 0, false
	}
}

func toFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	default:
		return 0, false
	}
}
