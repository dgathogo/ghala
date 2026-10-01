package exec

import (
	"fmt"
	"slices"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// CompositeValue represents the internal canonical representation of a composite struct.
// Keys are durable FieldIDs, never strings.
type CompositeValue struct {
	TypeID     encoding.TypeID
	Null       bool
	Fields     map[catalog.FieldID]any
	FieldNames map[string]catalog.FieldID
}

// FlattenComposite maps a CompositeValue into physical leaf values ordered by the table's leaf schema.
// Returns the ordered leaf values, whether the parent is null, or an error.
func FlattenComposite(
	val *CompositeValue,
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
			cv, ok := currVal.(*CompositeValue)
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

// AssembleComposite reconstructs a CompositeValue from ordered physical leaf values.
func AssembleComposite(
	leafValues []any,
	schema *catalog.CompositeTypeSchema,
	leaves []catalog.LeafColumnSchema,
	parentNull bool,
) (*CompositeValue, error) {
	if parentNull {
		return nil, nil
	}

	root := &CompositeValue{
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

		// Navigate / scaffold nested CompositeValues along the path
		curr := root
		for pIdx := range len(path) - 1 {
			fid := path[pIdx]
			nested, ok := curr.Fields[fid].(*CompositeValue)
			if !ok || nested == nil {
				nested = &CompositeValue{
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

// CompareComposites performs leaf-by-leaf equality comparison with SQL null
// semantics. Returns (comparisonResult, isUnknown); isUnknown is true when the
// parent or any leaf is NULL, so the caller can yield an unknown result.
func CompareComposites(left, right *CompositeValue) (int, bool) {
	if left == nil || left.Null || right == nil || right.Null {
		return 0, true
	}
	if left.TypeID != right.TypeID {
		return -1, false
	}

	// Compare field by field across sorted FieldIDs
	allKeys := make([]catalog.FieldID, 0, len(left.Fields))
	for k := range left.Fields {
		allKeys = append(allKeys, k)
	}
	for k := range right.Fields {
		if !slices.Contains(allKeys, k) {
			allKeys = append(allKeys, k)
		}
	}
	slices.Sort(allKeys)

	for _, k := range allKeys {
		lv := left.Fields[k]
		rv := right.Fields[k]

		if lv == nil || rv == nil {
			return 0, true
		}

		// If field is nested composite
		lc, isLComp := lv.(*CompositeValue)
		rc, isRComp := rv.(*CompositeValue)
		if isLComp || isRComp {
			if !isLComp || !isRComp {
				return -1, false
			}
			res, unknown := CompareComposites(lc, rc)
			if unknown {
				return 0, true
			}
			if res != 0 {
				return res, false
			}
			continue
		}

		if res := compareValues(lv, rv); res != 0 {
			return res, false
		}
	}

	return 0, false
}

// ToMap converts a CompositeValue into a map[string]any for driver row projection and display.
func (cv *CompositeValue) ToMap(schema *catalog.CompositeTypeSchema) map[string]any {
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
		name := fmt.Sprintf("field_%d", fid)
		if fieldMap != nil {
			if fDef, ok := fieldMap[fid]; ok {
				name = fDef.Name
			}
		}
		if nested, ok := val.(*CompositeValue); ok {
			out[name] = nested.ToMap(nil)
		} else {
			out[name] = val
		}
	}
	return out
}
