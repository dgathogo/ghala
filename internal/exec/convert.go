package exec

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// ValidateAndConvertValue strictly converts and validates an incoming value against the expected column metadata.
// Invalid enum labels return ErrInvalidEnumLabel; type mismatches return ErrTypeMismatch.
// isUpdate indicates whether this is an UPDATE (which permits partial composite fields to be merged).
func ValidateAndConvertValue(meta table.ColumnMeta, val any) (any, error) {
	return validateAndConvertValueInternal(meta, val, false)
}

// ValidateAndConvertUpdateValue validates an incoming value for UPDATE operations.
func ValidateAndConvertUpdateValue(meta table.ColumnMeta, val any) (any, error) {
	return validateAndConvertValueInternal(meta, val, true)
}

func validateAndConvertValueInternal(meta table.ColumnMeta, val any, isUpdate bool) (any, error) {
	if val == nil {
		if !meta.IsNullable || meta.IsPrimary {
			return nil, fmt.Errorf("%w: column %q cannot be null", ErrConstraintViolation, meta.Name)
		}
		return nil, nil
	}

	targetType := meta.TypeID
	if targetType == 0 {
		return val, nil
	}

	// 3. Composite types
	if len(meta.CompositeFields) > 0 {
		switch v := val.(type) {
		case *composite.Record:
			if v == nil || v.Null {
				return nil, nil
			}
			// On insert, verify not_null constraint on fields
			if !isUpdate {
				for _, f := range meta.CompositeFields {
					fVal := v.Fields[f.ID]
					if f.NotNull && fVal == nil {
						return nil, fmt.Errorf("%w: composite field %q cannot be null", ErrConstraintViolation, f.Name)
					}
				}
			}
			return v, nil
		case map[string]any:
			if v == nil {
				return nil, nil
			}
			compVal := &composite.Record{
				TypeID: targetType,
				Fields: make(map[catalog.FieldID]any, len(meta.CompositeFields)),
			}
			for _, f := range meta.CompositeFields {
				var foundVal any
				found := false
				for k, val := range v {
					if strings.EqualFold(k, f.Name) {
						foundVal = val
						found = true
						break
					}
				}
				if !isUpdate && f.NotNull && (!found || foundVal == nil) {
					return nil, fmt.Errorf("%w: composite field %q cannot be null", ErrConstraintViolation, f.Name)
				}
				if found {
					compVal.Fields[f.ID] = foundVal
				}
			}
			return compVal, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected composite value or map, got %T",
				ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	}
	if (targetType >= encoding.FirstUserTypeID || targetType == encoding.TypeEnum) && len(meta.EnumValues) > 0 {
		switch v := val.(type) {
		case encoding.EnumValue:
			if targetType != encoding.TypeEnum && v.TypeID != targetType {
				return nil, fmt.Errorf(
					"%w: enum TypeID mismatch for column %q",
					ErrTypeMismatch,
					meta.Name,
				)
			}
			if int(v.Index) >= len(meta.EnumValues) {
				return nil, fmt.Errorf(
					"%w: invalid enum index %d for column %q",
					ErrInvalidEnumLabel,
					v.Index,
					meta.Name,
				)
			}
			return v, nil
		case string:
			foundIdx := -1
			for idx, ev := range meta.EnumValues {
				if strings.EqualFold(ev, v) {
					foundIdx = idx
					break
				}
			}
			if foundIdx == -1 {
				return nil, fmt.Errorf(
					"%w: invalid enum label %q for column %q",
					ErrInvalidEnumLabel,
					v,
					meta.Name,
				)
			}
			return encoding.EnumValue{
				TypeID: targetType,
				Index:  uint16(foundIdx),
			}, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected enum value or string, got %T",
				ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	}

	// 2. Base types
	switch targetType {
	case encoding.TypeInt:
		switch v := val.(type) {
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case int32:
			return int64(v), nil
		default:
			return nil, fmt.Errorf("%w: column %q expected int, got %T", ErrTypeMismatch, meta.Name, val)
		}
	case encoding.TypeDouble:
		switch v := val.(type) {
		case float64:
			return v, nil
		case float32:
			return float64(v), nil
		default:
			return nil, fmt.Errorf("%w: column %q expected float64, got %T", ErrTypeMismatch, meta.Name, val)
		}
	case encoding.TypeBoolean:
		if b, ok := val.(bool); ok {
			return b, nil
		}
		return nil, fmt.Errorf("%w: column %q expected bool, got %T", ErrTypeMismatch, meta.Name, val)
	case encoding.TypeVarchar:
		if s, ok := val.(string); ok {
			return s, nil
		}
		return nil, fmt.Errorf("%w: column %q expected string, got %T", ErrTypeMismatch, meta.Name, val)
	case encoding.TypeBlob:
		if b, ok := val.([]byte); ok {
			// Copy bytes to ensure immutability
			cp := make([]byte, len(b))
			copy(cp, b)
			return cp, nil
		}
		return nil, fmt.Errorf("%w: column %q expected []byte, got %T", ErrTypeMismatch, meta.Name, val)
	case encoding.TypeUUID:
		if u, ok := val.(encoding.UUID); ok {
			return u, nil
		}
		return nil, fmt.Errorf("%w: column %q expected UUID, got %T", ErrTypeMismatch, meta.Name, val)
	case encoding.TypeTimestampTZ:
		if ts, ok := val.(encoding.TimestampTZ); ok {
			return ts, nil
		}
		return nil, fmt.Errorf("%w: column %q expected TimestampTZ, got %T", ErrTypeMismatch, meta.Name, val)
	case encoding.TypeDecimal:
		if d, ok := val.(encoding.Decimal); ok {
			return d, nil
		}
		return nil, fmt.Errorf("%w: column %q expected Decimal, got %T", ErrTypeMismatch, meta.Name, val)
	}

	return val, nil
}
