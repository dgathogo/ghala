package stmt

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/table"
)

// ValidateAndConvertValue strictly converts and validates an incoming value against the expected column metadata.
// Invalid enum labels return exec.ErrInvalidEnumLabel; type mismatches return exec.ErrTypeMismatch.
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
			return nil, fmt.Errorf(
				"%w: column %q cannot be null",
				exec.ErrConstraintViolation,
				meta.Name,
			)
		}
		return nil, nil
	}

	targetType := meta.TypeID
	if targetType == 0 {
		return val, nil
	}

	// Fast path for non-null native values already matching a base scalar type.
	switch targetType {
	case encoding.TypeInt:
		if _, ok := val.(int64); ok {
			return val, nil
		}
	case encoding.TypeVarchar:
		if _, ok := val.(string); ok {
			return val, nil
		}
	case encoding.TypeDouble:
		if _, ok := val.(float64); ok {
			return val, nil
		}
	case encoding.TypeBoolean:
		if _, ok := val.(bool); ok {
			return val, nil
		}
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
						return nil, fmt.Errorf(
							"%w: composite field %q cannot be null",
							exec.ErrConstraintViolation,
							f.Name,
						)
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
					return nil, fmt.Errorf(
						"%w: composite field %q cannot be null",
						exec.ErrConstraintViolation,
						f.Name,
					)
				}
				if found {
					compVal.Fields[f.ID] = foundVal
				}
			}
			return compVal, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected composite value or map, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	}
	if (targetType >= encoding.FirstUserTypeID || targetType == encoding.TypeEnum) &&
		len(meta.EnumValues) > 0 {
		switch v := val.(type) {
		case encoding.EnumValue:
			if targetType != encoding.TypeEnum && v.TypeID != targetType {
				return nil, fmt.Errorf(
					"%w: enum TypeID mismatch for column %q",
					exec.ErrTypeMismatch,
					meta.Name,
				)
			}
			// The value must be a declared member value: label and value both
			// identify exactly one member per the catalog's conflict rules.
			declared := slices.Contains(meta.EnumMemberValues, v.Value)
			if !declared {
				return nil, fmt.Errorf(
					"%w: value %d is not a declared member of enum column %q",
					exec.ErrInvalidEnumLabel,
					v.Value,
					meta.Name,
				)
			}
			return v, nil
		case string:
			memberValue, ok := meta.EnumValueOf(v)
			if !ok {
				return nil, fmt.Errorf(
					"%w: invalid enum label %q for column %q",
					exec.ErrInvalidEnumLabel,
					v,
					meta.Name,
				)
			}
			return encoding.EnumValue{
				TypeID: targetType,
				Value:  memberValue,
			}, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected enum value or string, got %T",
				exec.ErrTypeMismatch,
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
			return nil, fmt.Errorf(
				"%w: column %q expected int, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeDouble:
		switch v := val.(type) {
		case float64:
			return v, nil
		case float32:
			return float64(v), nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected float64, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeBoolean:
		if b, ok := val.(bool); ok {
			return b, nil
		}
		return nil, fmt.Errorf(
			"%w: column %q expected bool, got %T",
			exec.ErrTypeMismatch,
			meta.Name,
			val,
		)
	case encoding.TypeVarchar:
		switch v := val.(type) {
		case string:
			return v, nil
		case encoding.TimestampTZ:
			// A temporal value landing in a text column stores its canonical
			// rendering rather than erroring.
			return v.String(), nil
		case encoding.Date:
			return v.String(), nil
		case encoding.TimeOfDay:
			return v.String(), nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected string, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}

	case encoding.TypeBlob:
		switch v := val.(type) {
		case []byte:
			return v, nil
		case string:
			// A string bound to a blob column stores its raw bytes.
			return []byte(v), nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected blob, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}

	case encoding.TypeUUID:
		switch v := val.(type) {
		case encoding.UUID:
			return v, nil
		case [16]byte:
			return encoding.UUID(v), nil
		case string:
			u, err := encoding.ParseUUID(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q expected UUID, got %q",
					exec.ErrTypeMismatch,
					meta.Name,
					v,
				)
			}
			return u, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected UUID, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeTimestampTZ:
		switch v := val.(type) {
		case encoding.TimestampTZ:
			return v, nil
		case encoding.Date:
			// A date operand means its midnight-UTC instant.
			return encoding.TimestampTZFromTime(v.ToTime()), nil
		case time.Time:
			return encoding.TimestampTZFromTime(v), nil
		case string:
			ts, err := encoding.ParseTimestampTZ(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return ts, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected timestamp, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeJSONB:
		switch v := val.(type) {
		case []byte:
			// Raw bytes are raw JSON text: validate by encoding.
			bin, err := jsonb.Encode(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return bin, nil
		case string:
			bin, err := jsonb.Encode([]byte(v))
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return bin, nil
		case *exec.TupleValue:
			// A PRQL tuple literal ({ k = 1 }) evaluates to a TupleValue.
			m, err := tupleValueToMap(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return marshalJSONColumn(m, meta.Name)
		case map[string]any, []any:
			return marshalJSONColumn(v, meta.Name)
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected json (text, map, or array), got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeDate:
		switch v := val.(type) {
		case encoding.Date:
			return v, nil
		case time.Time:
			return encoding.DateFromTime(v), nil
		case string:
			d, err := encoding.ParseDate(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return d, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected date, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	case encoding.TypeTime:
		switch v := val.(type) {
		case encoding.TimeOfDay:
			return v, nil
		case time.Time:
			return encoding.TimeOfDayFromTime(v), nil
		case string:
			tod, err := encoding.ParseTimeOfDay(v)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: column %q: %w",
					exec.ErrTypeMismatch,
					meta.Name,
					err,
				)
			}
			return tod, nil
		default:
			return nil, fmt.Errorf(
				"%w: column %q expected time, got %T",
				exec.ErrTypeMismatch,
				meta.Name,
				val,
			)
		}
	}

	return val, nil
}

// marshalJSONColumn marshals a Go value to JSON text and encodes it as a
// binary JSONB payload for a json column.
func marshalJSONColumn(v any, column string) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf(
			"%w: column %q: %w",
			exec.ErrTypeMismatch,
			column,
			err,
		)
	}
	bin, err := jsonb.Encode(raw)
	if err != nil {
		return nil, fmt.Errorf(
			"%w: column %q: %w",
			exec.ErrTypeMismatch,
			column,
			err,
		)
	}
	return bin, nil
}

// tupleValueToMap flattens a TupleValue into a map for JSON marshaling.
func tupleValueToMap(v *exec.TupleValue) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	m := make(map[string]any, len(v.Fields))
	for _, f := range v.Fields {
		if inner, ok := f.Value.(*exec.TupleValue); ok {
			innerMap, err := tupleValueToMap(inner)
			if err != nil {
				return nil, err
			}
			m[f.Name] = innerMap
			continue
		}
		if arr, ok := f.Value.([]any); ok {
			m[f.Name] = arr
			continue
		}
		m[f.Name] = f.Value
	}
	return m, nil
}
