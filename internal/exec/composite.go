package exec

import (
	"slices"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
)

// compositeHasNull reports whether rec is null or contains any NULL leaf field.
func compositeHasNull(rec *composite.Record) bool {
	if rec == nil || rec.Null {
		return true
	}
	for _, v := range rec.Fields {
		if v == nil {
			return true
		}
		if nested, ok := v.(*composite.Record); ok && compositeHasNull(nested) {
			return true
		}
	}
	return false
}

// CompareComposites performs leaf-by-leaf equality comparison with SQL null
// semantics. Returns (comparisonResult, isUnknown); isUnknown is true when the
// parent is NULL or when all non-NULL leaves match and at least one leaf is NULL.
func CompareComposites(left, right *composite.Record) (int, bool) {
	if left == nil || left.Null || right == nil || right.Null {
		return 0, true
	}
	if left.TypeID != right.TypeID {
		if left.TypeID < right.TypeID {
			return -1, false
		}
		return 1, false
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

	sawUnknown := false
	for _, k := range allKeys {
		lv := left.Fields[k]
		rv := right.Fields[k]

		if lv == nil || rv == nil {
			sawUnknown = true
			continue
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
				sawUnknown = true
				continue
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

	if sawUnknown {
		return 0, true
	}
	return 0, false
}
