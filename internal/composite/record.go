// Package composite holds the canonical in-memory representation of composite
// struct values and the leaf flattening/assembly used to persist them. It sits
// below both query evaluation (internal/exec) and physical storage
// (internal/table), so neither has to depend on the other for the value
// representation.
package composite

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Record represents the internal canonical representation of a composite struct.
// Keys are durable FieldIDs, never strings.
type Record struct {
	TypeID     encoding.TypeID
	Null       bool
	Fields     map[catalog.FieldID]any
	FieldNames map[string]catalog.FieldID
}

// Flatten maps a Record into physical leaf values ordered by the table's leaf schema.
// Returns the ordered leaf values, whether the parent is null, or an error.
func Flatten(
	val *Record,
	schema *catalog.CompositeTypeSchema,
	leaves []catalog.LeafColumnSchema,
) ([]any, bool, error) {
	if val == nil || val.Null {
		nullLeaves := make([]any, len(leaves))
		return nullLeaves, true, nil
	}

	leafValues := make([]any, len(leaves))
	for i, leaf := range leaves {
		// Navigate the field path: leaf.FieldPath contains [rootFieldID, childFieldID, ...]
		currVal := any(val)
		for _, fid := range leaf.FieldPath {
			cv, ok := currVal.(*Record)
			if !ok || cv == nil || cv.Null {
				currVal = nil
				break
			}
			currVal = cv.Fields[fid]
		}
		leafValues[i] = currVal
	}

	return leafValues, false, nil
}

// Assemble reconstructs a Record from ordered physical leaf values.
func Assemble(
	leafValues []any,
	schema *catalog.CompositeTypeSchema,
	leaves []catalog.LeafColumnSchema,
	parentNull bool,
) (*Record, error) {
	if parentNull {
		return nil, nil
	}
	if schema == nil {
		return nil, errors.New("cannot assemble composite record with nil schema")
	}

	root := &Record{
		TypeID: schema.TypeID,
		Fields: make(map[catalog.FieldID]any, len(schema.Fields)),
	}

	for i, leaf := range leaves {
		if i >= len(leafValues) {
			break
		}
		val := leafValues[i]
		path := leaf.FieldPath
		if len(path) == 0 {
			continue
		}

		// Navigate / scaffold nested Records along the path
		curr := root
		for pIdx := range len(path) - 1 {
			fid := path[pIdx]
			nested, ok := curr.Fields[fid].(*Record)
			if !ok || nested == nil {
				nested = &Record{
					Fields: make(map[catalog.FieldID]any),
				}
				curr.Fields[fid] = nested
			}
			curr = nested
		}
		curr.Fields[path[len(path)-1]] = val
	}

	return root, nil
}

// ToMap converts a Record into a map[string]any for driver row projection and display.
func (cv *Record) ToMap(schema *catalog.CompositeTypeSchema) map[string]any {
	if cv == nil || cv.Null {
		return nil
	}
	out := make(map[string]any, len(cv.Fields))
	var fieldMap map[catalog.FieldID]catalog.CompositeField
	if schema != nil && len(schema.Fields) > 0 {
		fieldMap = make(map[catalog.FieldID]catalog.CompositeField, len(schema.Fields))
		for _, f := range schema.Fields {
			fieldMap[f.ID] = f
		}
	}

	for fid, val := range cv.Fields {
		// Resolve the field name from the schema; only fall back to the synthetic
		// "field_<id>" name (an allocation) when the schema has no entry.
		name, named := "", false
		if fieldMap != nil {
			if fDef, ok := fieldMap[fid]; ok {
				name, named = fDef.Name, true
			}
		}
		if !named && len(cv.FieldNames) > 0 {
			for fn, id := range cv.FieldNames {
				if id == fid {
					name, named = fn, true
					break
				}
			}
		}
		if !named {
			name = fmt.Sprintf("field_%d", fid)
		}
		if nested, ok := val.(*Record); ok {
			out[name] = nested.ToMap(nil)
		} else {
			out[name] = val
		}
	}
	return out
}
