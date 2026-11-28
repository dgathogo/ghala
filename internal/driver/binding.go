package driver

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
)

// CompositeValuer is an interface allowing custom user types to marshal themselves
// into map[string]any for composite column binding.
type CompositeValuer interface {
	DatabaseValue() (map[string]any, error)
}

// CheckNamedValue implements driver.NamedValueChecker on Conn.
// It intercepts composite structs, maps, pointers, and custom types before database/sql default conversions.
func (c *Conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv == nil {
		return nil
	}
	if nv.Value == nil {
		return nil
	}

	// 1. If type implements CompositeValuer
	if cv, ok := nv.Value.(CompositeValuer); ok {
		m, err := cv.DatabaseValue()
		if err != nil {
			return err
		}
		nv.Value = m
		return nil
	}

	// 2. If type implements driver.Valuer (e.g. sql.NullString)
	if dv, ok := nv.Value.(driver.Valuer); ok {
		v, err := dv.Value()
		if err != nil {
			return err
		}
		nv.Value = v
		if v == nil {
			return nil
		}
		if _, stillValuer := v.(driver.Valuer); !stillValuer {
			return c.CheckNamedValue(nv)
		}
		return nil
	}

	// 3. Pointer unwrapping
	rv := reflect.ValueOf(nv.Value)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			nv.Value = nil
			return nil
		}
		nv.Value = rv.Elem().Interface()
		return c.CheckNamedValue(nv)
	}

	// 4. time.Time passes through: it is a valid driver.Value, and the
	// statement layer converts it to the column's temporal type. time.Time is
	// a struct; without this case the normalization below would convert it
	// to a map.
	if _, ok := nv.Value.(time.Time); ok {
		return nil
	}

	// 6. Struct normalization to map[string]any
	if rv.Kind() == reflect.Struct {
		m, err := structToMap(rv)
		if err != nil {
			return err
		}
		nv.Value = m
		return nil
	}

	// 7. Map normalization
	if rv.Kind() == reflect.Map {
		m, err := normalizeMap(rv)
		if err != nil {
			return err
		}
		nv.Value = m
		return nil
	}

	// 8. Slice and array normalization: a Go slice or array (other than a byte
	// slice, which is a blob) is bound as an array parameter, so `in $1`
	// accepts []string, []int, []any, and so on. Elements are carried through
	// unchanged; the comparison layer compares numeric elements by value.
	if k := rv.Kind(); k == reflect.Slice || k == reflect.Array {
		if rv.Type().Elem().Kind() != reflect.Uint8 {
			items := make([]any, rv.Len())
			for i := range rv.Len() {
				items[i] = rv.Index(i).Interface()
			}
			nv.Value = items
			return nil
		}
	}

	// 9. Base primitive scalar types and custom types supported by ZenithDB
	switch v := nv.Value.(type) {
	case int:
		nv.Value = int64(v)
	case int32:
		nv.Value = int64(v)
	case int16:
		nv.Value = int64(v)
	case int8:
		nv.Value = int64(v)
	case uint:
		if uint64(v) > math.MaxInt64 {
			return fmt.Errorf("uint parameter %d overflows int64", v)
		}
		nv.Value = int64(v)
	case uint64:
		if v > math.MaxInt64 {
			return fmt.Errorf("uint64 parameter %d overflows int64", v)
		}
		nv.Value = int64(v)
	case uint32:
		nv.Value = int64(v)
	case uint16:
		nv.Value = int64(v)
	case uint8:
		nv.Value = int64(v)
	case float32:
		nv.Value = float64(v)
	case []byte:
		cp := make([]byte, len(v))
		copy(cp, v)
		nv.Value = cp
	case int64, float64, bool, string:
		// Standard driver.Value types pass through directly
	}

	return nil
}

func structToMap(rv reflect.Value) (map[string]any, error) {
	rt := rv.Type()
	out := make(map[string]any, rt.NumField())

	for i := range rt.NumField() {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		name := strings.ToLower(sf.Name)
		tag := sf.Tag.Get("zenithdb")
		if tag != "" {
			name = strings.ToLower(tag)
		}

		fieldVal := rv.Field(i)
		if fieldVal.Kind() == reflect.Pointer {
			if fieldVal.IsNil() {
				out[name] = nil
				continue
			}
			fieldVal = fieldVal.Elem()
		}

		if fieldVal.Kind() == reflect.Struct {
			v, err := normalizeCompositeValue(fieldVal.Interface())
			if err != nil {
				return nil, err
			}
			out[name] = v
		} else {
			out[name] = fieldVal.Interface()
		}
	}

	return out, nil
}

// normalizeCompositeValue preserves time.Time, CompositeValuer, and
// driver.Valuer inside nested composite structs/maps rather than flattening
// their unexported fields to empty maps.
func normalizeCompositeValue(val any) (any, error) {
	if val == nil {
		return nil, nil
	}
	if cv, ok := val.(CompositeValuer); ok {
		return cv.DatabaseValue()
	}
	if _, ok := val.(time.Time); ok {
		return val, nil
	}
	if dv, ok := val.(driver.Valuer); ok {
		return dv.Value()
	}
	vVal := reflect.ValueOf(val)
	if vVal.Kind() == reflect.Map {
		return normalizeMap(vVal)
	}
	if vVal.Kind() == reflect.Struct {
		return structToMap(vVal)
	}
	return val, nil
}

func normalizeMap(rv reflect.Value) (map[string]any, error) {
	out := make(map[string]any, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		k := iter.Key()
		strKey, ok := reflect.TypeAssert[string](k)
		if !ok {
			return nil, fmt.Errorf("composite map keys must be string, got %T", k.Interface())
		}
		val, err := normalizeCompositeValue(iter.Value().Interface())
		if err != nil {
			return nil, err
		}
		out[strings.ToLower(strKey)] = val
	}
	return out, nil
}

// CheckNamedValue implements driver.NamedValueChecker on Stmt.
func (s *Stmt) CheckNamedValue(nv *driver.NamedValue) error {
	if s.conn == nil {
		return errors.New("statement has no connection")
	}
	return s.conn.CheckNamedValue(nv)
}
