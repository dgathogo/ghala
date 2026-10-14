package table

import (
	"strings"

	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// SerializeRow encodes a row's logical values into the physical payload stored
// in the heap. Composite columns flatten into one leaf per declared field, in
// declaration order; a NULL parent contributes NULL leaves plus a parent-null
// flag so parent-NULL vs leaf-NULL survives the round trip. Enum columns given
// as strings are converted to declaration-order enum values.
func SerializeRow(tbl *Table, vals []any) ([]byte, error) {
	// Preallocate exact physical capacity: composites expand to one leaf per
	// declared field, scalars contribute one leaf each. SerializeRow runs per
	// row on insert/update/delete, so per-row growth reallocations add up.
	leafCap := len(vals)
	parentCap := 0
	if len(tbl.ColumnMeta) == len(vals) {
		leafCap = 0
		for _, cm := range tbl.ColumnMeta {
			if len(cm.CompositeFields) > 0 {
				leafCap += len(cm.CompositeFields)
				parentCap++
			} else {
				leafCap++
			}
		}
	}
	colTypes := make([]encoding.TypeID, 0, leafCap)
	encodedValues := make([]any, 0, leafCap)
	var parentNulls []bool
	if parentCap > 0 {
		parentNulls = make([]bool, 0, parentCap)
	}

	if len(tbl.ColumnMeta) == len(vals) {
		for i, val := range vals {
			if i >= len(tbl.ColumnMeta) {
				break
			}
			cm := tbl.ColumnMeta[i]

			// Composite columns flatten into one physical leaf per declared field,
			// in declaration order. A NULL parent contributes NULL leaves plus a
			// parent-null flag so parent-NULL vs leaf-NULL survives the round trip.
			if len(cm.CompositeFields) > 0 {
				cv, _ := val.(*composite.Record)
				parentNull := cv == nil || cv.Null
				parentNulls = append(parentNulls, parentNull)
				for _, f := range cm.CompositeFields {
					colTypes = append(colTypes, f.TypeID)
					if parentNull {
						encodedValues = append(encodedValues, nil)
					} else {
						encodedValues = append(encodedValues, cv.Fields[f.ID])
					}
				}
				continue
			}

			typeID := cm.TypeID
			if typeID == 0 {
				typeID = inferTypeID(val)
			}

			// Convert string to EnumValue if column is an enum
			encoded := val
			if (typeID >= encoding.FirstUserTypeID || typeID == encoding.TypeEnum) && len(cm.EnumValues) > 0 {
				if str, ok := val.(string); ok {
					foundIdx := -1
					for idx, v := range cm.EnumValues {
						if strings.EqualFold(v, str) {
							foundIdx = idx
							break
						}
					}
					if foundIdx >= 0 {
						encoded = encoding.EnumValue{
							TypeID: typeID,
							Index:  uint16(foundIdx),
						}
					}
				}
			}
			colTypes = append(colTypes, typeID)
			encodedValues = append(encodedValues, encoded)
		}
	} else {
		for _, v := range vals {
			colTypes = append(colTypes, inferTypeID(v))
			encodedValues = append(encodedValues, v)
		}
	}

	schema := encoding.RowSchema{Columns: colTypes, ParentCount: len(parentNulls)}
	var buf [page.PageSize]byte
	n, err := encoding.EncodeRow(buf[:], schema, encodedValues, parentNulls)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, nil
}

// inferTypeID guesses the physical type of a value that has no declared column
// metadata, so rows from inline relations can still be serialized.
func inferTypeID(v any) encoding.TypeID {
	switch v.(type) {
	case int, int64, int32, uint, uint64, uint32:
		return encoding.TypeInt
	case float64, float32:
		return encoding.TypeDouble
	case bool:
		return encoding.TypeBoolean
	case string:
		return encoding.TypeVarchar
	case []byte:
		return encoding.TypeBlob
	case encoding.UUID:
		return encoding.TypeUUID
	case encoding.TimestampTZ:
		return encoding.TypeTimestampTZ
	case encoding.Decimal:
		return encoding.TypeDecimal
	case encoding.EnumValue:
		return encoding.TypeEnum
	default:
		return encoding.TypeVarchar
	}
}
