package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrUnsupportedIndexType indicates a value type has no order-preserving key
// encoding.
var ErrUnsupportedIndexType = errors.New("unsupported index key type")

// EncodeIndexKey encodes a validated value into its typed order-preserving
// key bytes. NULL values are excluded from indexes by contract: the second
// return is false and no key is produced.
//
// Encodings (all byte-comparable, matching page.CompareKeys):
//   - int:        8B sign-flipped big-endian
//   - double:     8B memcomparable
//   - varchar:    raw UTF-8 bytes
//   - bool:       1 byte
//   - enum:       2B declaration-order index
//   - uuid:       16B raw
//   - timestamptz: 8B sign-flipped UTC nanos (offset is not part of identity)
//   - decimal:    8B sign-flipped unscaled mantissa (scale is not part of order)
//   - blob/jsonb: raw bytes
func EncodeIndexKey(meta ColumnMeta, val any) ([]byte, bool, error) {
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
		page.EncodeInt64KeyBytes(key, n)
		return key, true, nil

	case encoding.TypeDouble:
		f, ok := toFloat64(val)
		if !ok {
			return nil, false, fmt.Errorf("%w: double key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		if err := page.EncodeDoubleKeyBytes(key, f); err != nil {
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
		page.EncodeInt64KeyBytes(key, ts.Nanos)
		return key, true, nil

	case encoding.TypeDecimal:
		d, ok := val.(encoding.Decimal)
		if !ok {
			return nil, false, fmt.Errorf("%w: decimal key from %T", ErrUnsupportedIndexType, val)
		}
		key := make([]byte, 8)
		page.EncodeInt64KeyBytes(key, d.Unscaled)
		return key, true, nil

	case encoding.TypeBlob, encoding.TypeJSONB:
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: blob key from %T", ErrUnsupportedIndexType, val)
		}
		return append([]byte(nil), b...), true, nil

	default:
		// Enum columns: user TypeID >= 100 with declared values; the
		// declaration-order index is the key identity.
		if meta.TypeID >= 100 && len(meta.EnumValues) > 0 {
			ev, ok := val.(encoding.EnumValue)
			if !ok {
				return nil, false, fmt.Errorf("%w: enum key from %T", ErrUnsupportedIndexType, val)
			}
			if int(ev.Index) >= len(meta.EnumValues) {
				return nil, false, fmt.Errorf("%w: enum index %d out of range", ErrUnsupportedIndexType, ev.Index)
			}
			key := make([]byte, 2)
			if err := page.EncodeEnumKeyBytes(key, ev.Index); err != nil {
				return nil, false, err
			}
			return key, true, nil
		}
		return nil, false, fmt.Errorf("%w: TypeID %d", ErrUnsupportedIndexType, meta.TypeID)
	}
}

// ResolveIndexedValue resolves the value and column metadata an index on
// colPath sees for the given row. colPath is either a direct column name or a
// dotted leaf path into a composite column ("location.zip"). The returned
// metadata describes the leaf so key encoding is typed correctly; cat (may be
// nil) supplies declared enum values for composite enum leaves.
func ResolveIndexedValue(table *TableData, row []any, colPath string, cat *catalog.Catalog) (any, ColumnMeta, error) {
	if !strings.Contains(colPath, ".") {
		for i, col := range table.Schema {
			if strings.EqualFold(col, colPath) {
				var meta ColumnMeta
				if i < len(table.ColumnMeta) {
					meta = table.ColumnMeta[i]
				} else {
					meta = ColumnMeta{Name: col, IsNullable: true}
				}
				var val any
				if i < len(row) {
					val = row[i]
				}
				return val, meta, nil
			}
		}
		return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", colPath, table.Schema)
	}

	parts := strings.SplitN(colPath, ".", 2)
	parentName, leafName := parts[0], parts[1]
	for i, col := range table.Schema {
		if !strings.EqualFold(col, parentName) {
			continue
		}
		var meta ColumnMeta
		if i < len(table.ColumnMeta) {
			meta = table.ColumnMeta[i]
		}
		if len(meta.CompositeFields) == 0 {
			return nil, ColumnMeta{}, fmt.Errorf("column %q is not composite", parentName)
		}
		cv, _ := row[i].(*CompositeValue)
		if cv == nil || cv.Null {
			return nil, meta, nil // parent NULL: leaf is unreachable, excluded
		}
		for _, f := range meta.CompositeFields {
			if strings.EqualFold(f.Name, leafName) {
				leafMeta := ColumnMeta{
					Name:       colPath,
					TypeID:     f.TypeID,
					IsNullable: !f.NotNull,
				}
				if cat != nil {
					if et, ok := cat.GetEnumTypeByID(f.TypeID); ok {
						leafMeta.EnumValues = et.Values
					}
				}
				return cv.Fields[f.ID], leafMeta, nil
			}
		}
		return nil, ColumnMeta{}, fmt.Errorf("field %q not found in composite %q", leafName, parentName)
	}
	return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", parentName, table.Schema)
}
