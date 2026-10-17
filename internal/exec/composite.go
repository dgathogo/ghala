package exec

import (
	"slices"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
)

// CompareComposites performs leaf-by-leaf equality comparison with SQL null
// semantics. Returns (comparisonResult, isUnknown); isUnknown is true when the
// parent or any leaf is NULL, so the caller can yield an unknown result.
func CompareComposites(left, right *composite.Record) (int, bool) {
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
		lc, isLComp := lv.(*composite.Record)
		rc, isRComp := rv.(*composite.Record)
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

		if res := CompareValues(lv, rv); res != 0 {
			return res, false
		}
	}

	return 0, false
}
