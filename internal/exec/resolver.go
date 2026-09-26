package exec

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ResolveField navigates a potentially nested or flattened field path on a tuple.
func ResolveField(tuple *Tuple, schema []string, fieldPath string) (any, error) {
	if tuple == nil {
		return nil, errors.New("cannot resolve field on nil tuple")
	}

	// 1. Direct match (e.g. flattened column "address.city")
	for i, col := range schema {
		if col == fieldPath || strings.EqualFold(col, fieldPath) {
			if i < len(tuple.Values) {
				return tuple.Values[i], nil
			}
			return nil, nil
		}
	}

	// 1b. Suffix match for unqualified column (e.g. "price" matches "orders.price")
	if !strings.Contains(fieldPath, ".") {
		suffix := "." + strings.ToLower(fieldPath)
		matchIdx := -1
		for i, col := range schema {
			if strings.HasSuffix(strings.ToLower(col), suffix) {
				if matchIdx == -1 {
					matchIdx = i
				} else {
					// Ambiguous
					matchIdx = -2
					break
				}
			}
		}
		if matchIdx >= 0 {
			if matchIdx < len(tuple.Values) {
				return tuple.Values[matchIdx], nil
			}
			return nil, nil
		}
	}

	parts := strings.Split(fieldPath, ".")
	if len(parts) <= 1 {
		return nil, fmt.Errorf("column %q not found in schema %v", fieldPath, schema)
	}

	// 2. Prefix match (e.g. schema has "address", path is "address.city")
	for k := len(parts) - 1; k >= 1; k-- {
		prefix := strings.Join(parts[:k], ".")
		for colIdx, col := range schema {
			if strings.EqualFold(col, prefix) {
				if colIdx >= len(tuple.Values) {
					return nil, nil
				}
				currentVal := tuple.Values[colIdx]
				return navigatePath(currentVal, parts[k:])
			}
		}
	}

	return nil, fmt.Errorf("column %q not found in schema %v", fieldPath, schema)
}

func navigatePath(val any, parts []string) (any, error) {
	curr := val
	for _, part := range parts {
		if curr == nil {
			return nil, nil
		}

		next, found, err := extractField(curr, part)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}
		curr = next
	}
	return curr, nil
}

func extractField(obj any, fieldName string) (any, bool, error) {
	if obj == nil {
		return nil, false, nil
	}

	switch v := obj.(type) {
	case *CompositeValue:
		if v == nil || v.Null {
			return nil, false, nil
		}
		// If the CompositeValue fields were populated with FieldID, we also support
		// looking up when schema is available or if field is mapped.
		// For unkeyed FieldIDs, check child values:
		for _, val := range v.Fields {
			if val != nil {
				// If nested composite
				if nested, ok := val.(*CompositeValue); ok {
					if res, found, _ := extractField(nested, fieldName); found {
						return res, true, nil
					}
				}
			}
		}
		return nil, false, nil

	case map[string]any:
		for k, val := range v {
			if strings.EqualFold(k, fieldName) {
				return val, true, nil
			}
		}
		return nil, false, nil

	case map[any]any:
		for k, val := range v {
			if strKey, ok := k.(string); ok && strings.EqualFold(strKey, fieldName) {
				return val, true, nil
			}
		}
		return nil, false, nil

	default:
		// Reflection for Go structs
		rv := reflect.ValueOf(obj)
		for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
			if rv.IsNil() {
				return nil, false, nil
			}
			rv = rv.Elem()
		}

		if rv.Kind() != reflect.Struct {
			return nil, false, fmt.Errorf("cannot access field %q on non-struct type %T", fieldName, obj)
		}

		rt := rv.Type()
		for i := range rt.NumField() {
			sf := rt.Field(i)
			tag := sf.Tag.Get("zenithdb")
			if strings.EqualFold(tag, fieldName) || strings.EqualFold(sf.Name, fieldName) {
				fieldVal := rv.Field(i)
				if !fieldVal.CanInterface() {
					return nil, false, fmt.Errorf("field %q is unexported", sf.Name)
				}
				return fieldVal.Interface(), true, nil
			}
		}

		return nil, false, nil
	}
}
