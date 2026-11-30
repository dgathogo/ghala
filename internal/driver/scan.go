package driver

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// structFieldPath describes the addressable location of a destination field
// resolved from a dotted column path (e.g. "location.city").
type structFieldPath struct {
	// indexChain is the sequence of field indices to traverse from the root struct.
	indexChain []int
}

// scanPlan is a pre-resolved mapping of row columns to destination struct fields,
// cached per (struct type, column list) so repeated scans skip reflection lookups.
type scanPlan struct {
	// paths[i] describes where column i should be written; nil means discard.
	paths []*structFieldPath
}

type cachedScanPlan struct {
	cols []string
	plan *scanPlan
}

type typeScanPlans struct {
	mu      sync.RWMutex
	entries []cachedScanPlan
}

var scanPlanCache sync.Map // map[reflect.Type]*typeScanPlans

type scanScratch struct {
	targets []any
	discard any
}

var scanScratchPool = sync.Pool{
	New: func() any {
		return &scanScratch{}
	},
}

// ScanStruct inspects the columns of the current row in sql.Rows and scans values
// into matching struct fields by field name (case-insensitive) or `zenithdb:"..."` tag.
// It natively supports nested struct fields matching dotted column paths (e.g. "location.city").
//
// Field resolution results are cached per (struct type, column list), so repeated
// scans of the same query skip reflection entirely.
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

	plan := resolveScanPlan(elem.Type(), cols)

	scratch := scanScratchPool.Get().(*scanScratch)
	if cap(scratch.targets) < len(cols) {
		scratch.targets = make([]any, len(cols))
	} else {
		scratch.targets = scratch.targets[:len(cols)]
	}
	targets := scratch.targets
	for i, p := range plan.paths {
		if p == nil {
			targets[i] = &scratch.discard
			continue
		}
		var (
			fieldVal reflect.Value
			ok       bool
		)
		if len(p.indexChain) == 1 {
			fieldVal = elem.Field(p.indexChain[0])
			ok = true
		} else {
			fieldVal, ok = resolveByIndexChain(elem, p.indexChain)
		}
		if !ok || !fieldVal.CanAddr() {
			targets[i] = &scratch.discard
			continue
		}
		targets[i] = fieldVal.Addr().Interface()
	}

	scanErr := rows.Scan(targets...)
	clear(targets)
	scratch.discard = nil
	scanScratchPool.Put(scratch)
	return scanErr
}

// resolveScanPlan returns a cached scan plan for the struct type and column list,
// computing one via reflection on first use.
func resolveScanPlan(typ reflect.Type, cols []string) *scanPlan {
	var tp *typeScanPlans
	if cached, ok := scanPlanCache.Load(typ); ok {
		tp = cached.(*typeScanPlans)
	} else {
		fresh := &typeScanPlans{}
		actual, _ := scanPlanCache.LoadOrStore(typ, fresh)
		tp = actual.(*typeScanPlans)
	}

	tp.mu.RLock()
	for i := range tp.entries {
		if slices.Equal(tp.entries[i].cols, cols) {
			p := tp.entries[i].plan
			tp.mu.RUnlock()
			return p
		}
	}
	tp.mu.RUnlock()

	plan := &scanPlan{
		paths: make([]*structFieldPath, len(cols)),
	}
	for i, col := range cols {
		if chain, found := findFieldIndexPath(typ, col); found {
			plan.paths[i] = &structFieldPath{indexChain: chain}
		}
	}

	tp.mu.Lock()
	for i := range tp.entries {
		if slices.Equal(tp.entries[i].cols, cols) {
			p := tp.entries[i].plan
			tp.mu.Unlock()
			return p
		}
	}
	tp.entries = append(tp.entries, cachedScanPlan{
		cols: slices.Clone(cols),
		plan: plan,
	})
	tp.mu.Unlock()
	return plan
}

// resolveByIndexChain traverses the struct following the cached index chain,
// allocating nested pointer fields as needed.
func resolveByIndexChain(root reflect.Value, chain []int) (reflect.Value, bool) {
	curr := root
	for _, idx := range chain {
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
		curr = curr.Field(idx)
	}
	return curr, true
}

// findFieldIndexPath resolves a dotted column path to a field index chain using
// reflection once; the result is safe to cache because struct layouts are static.
func findFieldIndexPath(typ reflect.Type, colPath string) ([]int, bool) {
	// 1. Direct tag match (e.g. tag `zenithdb:"location.street"`)
	for i := range typ.NumField() {
		sf := typ.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("zenithdb")
		if tag == colPath || strings.EqualFold(tag, colPath) {
			return []int{i}, true
		}
	}

	// 2. Nested traversal
	parts := strings.Split(colPath, ".")
	chain := make([]int, 0, len(parts))
	curr := typ

	for _, part := range parts {
		for curr.Kind() == reflect.Pointer {
			curr = curr.Elem()
		}
		if curr.Kind() != reflect.Struct {
			return nil, false
		}

		idx, found := findFieldIndex(curr, part)
		if !found {
			return nil, false
		}
		chain = append(chain, idx)
		curr = curr.Field(idx).Type
	}

	return chain, true
}

func findFieldIndex(typ reflect.Type, name string) (int, bool) {
	for i := range typ.NumField() {
		sf := typ.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("zenithdb")
		if tag == name || sf.Name == name || strings.EqualFold(tag, name) || strings.EqualFold(sf.Name, name) {
			return i, true
		}
	}
	return 0, false
}
