package driver

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ScanStruct inspects the columns of the current row in sql.Rows and scans values
// into matching struct fields by field name (case-insensitive) or `zenithdb:"..."` tag.
// It natively supports nested struct fields matching dotted column paths (e.g. "location.city").
func ScanStruct(rows *sql.Rows, dest any) error {
	if rows == nil {
		return errors.New("rows cannot be nil")
	}
	if dest == nil {
		return errors.New("destination cannot be nil")
	}

	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("destination must be a non-nil pointer to struct, got %T", dest)
	}

	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return fmt.Errorf("destination must point to a struct, got pointer to %s", elem.Kind())
	}

	cols, err := rows.Columns()
	if err != nil {
		return err
	}

	targets := make([]any, len(cols))
	for i, col := range cols {
		fieldVal, found := findFieldByPath(elem, col)
		if found && fieldVal.CanAddr() {
			targets[i] = fieldVal.Addr().Interface()
		} else {
			// Discard column value into a dummy sink
			var discard any
			targets[i] = &discard
		}
	}

	return rows.Scan(targets...)
}

func findFieldByPath(structVal reflect.Value, colPath string) (reflect.Value, bool) {
	parts := strings.Split(colPath, ".")
	curr := structVal

	for _, part := range parts {
		if curr.Kind() == reflect.Pointer {
			if curr.IsNil() {
				if !curr.CanSet() {
					return reflect.Value{}, false
				}
				curr.Set(reflect.New(curr.Type().Elem()))
			}
			curr = curr.Elem()
		}

		if curr.Kind() != reflect.Struct {
			return reflect.Value{}, false
		}

		f, found := findFieldInStruct(curr, part)
		if !found {
			return reflect.Value{}, false
		}
		curr = f
	}

	return curr, true
}

func findFieldInStruct(val reflect.Value, name string) (reflect.Value, bool) {
	typ := val.Type()
	for i := range typ.NumField() {
		sf := typ.Field(i)
		tag := sf.Tag.Get("zenithdb")
		if strings.EqualFold(tag, name) || strings.EqualFold(sf.Name, name) {
			return val.Field(i), true
		}
	}
	return reflect.Value{}, false
}
