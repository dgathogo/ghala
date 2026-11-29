package exec

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/dgathogo/zenithdb/internal/prql"
)

type typedSort1[K cmp.Ordered] struct {
	tup *Tuple
	k   K
}

type typedSort2[K0, K1 cmp.Ordered] struct {
	tup *Tuple
	k0  K0
	k1  K1
}

// tryTypedSort sorts tuples directly on typed columns when 1 or 2 direct column
// sort keys share a uniform concrete Go type without NULLs or NaNs. It returns
// false without mutating tuples when a generic fallback is required.
func tryTypedSort(
	ctx context.Context,
	tuples []*Tuple,
	fields []prql.SortField,
	colIdx []int,
) (bool, error) {
	if len(tuples) <= 1 {
		return true, nil
	}
	switch len(fields) {
	case 1:
		c0 := colIdx[0]
		if c0 < 0 || c0 >= len(tuples[0].Values) {
			return false, nil
		}
		switch tuples[0].Values[c0].(type) {
		case int64:
			return sortTyped1[int64](ctx, tuples, c0, fields[0].Desc, nil)
		case string:
			return sortTyped1[string](ctx, tuples, c0, fields[0].Desc, nil)
		case float64:
			return sortTyped1(ctx, tuples, c0, fields[0].Desc, validFloat64)
		}
	case 2:
		c0, c1 := colIdx[0], colIdx[1]
		if c0 < 0 || c1 < 0 || c0 >= len(tuples[0].Values) || c1 >= len(tuples[0].Values) {
			return false, nil
		}
		d0, d1 := fields[0].Desc, fields[1].Desc
		switch tuples[0].Values[c0].(type) {
		case int64:
			switch tuples[0].Values[c1].(type) {
			case int64:
				return sortTyped2[int64, int64](ctx, tuples, c0, c1, d0, d1, nil, nil)
			case string:
				return sortTyped2[int64, string](ctx, tuples, c0, c1, d0, d1, nil, nil)
			}
		case string:
			switch tuples[0].Values[c1].(type) {
			case int64:
				return sortTyped2[string, int64](ctx, tuples, c0, c1, d0, d1, nil, nil)
			case string:
				return sortTyped2[string, string](ctx, tuples, c0, c1, d0, d1, nil, nil)
			}
		}
	}
	return false, nil
}

func validFloat64(v float64) bool {
	return !math.IsNaN(v)
}

func sortTyped1[K cmp.Ordered](
	ctx context.Context,
	tuples []*Tuple,
	col int,
	desc bool,
	valid func(K) bool,
) (bool, error) {
	items := make([]typedSort1[K], len(tuples))
	for i, tup := range tuples {
		if i&255 == 0 {
			if err := CheckContext(ctx); err != nil {
				return false, err
			}
		}
		if col >= len(tup.Values) {
			return false, nil
		}
		k, ok := tup.Values[col].(K)
		if !ok || (valid != nil && !valid(k)) {
			return false, nil
		}
		items[i] = typedSort1[K]{tup: tup, k: k}
	}
	slices.SortStableFunc(items, func(a, b typedSort1[K]) int {
		c := cmp.Compare(a.k, b.k)
		if desc {
			return -c
		}
		return c
	})
	for i := range items {
		tuples[i] = items[i].tup
	}
	return true, nil
}

func sortTyped2[K0, K1 cmp.Ordered](
	ctx context.Context,
	tuples []*Tuple,
	c0, c1 int,
	d0, d1 bool,
	v0 func(K0) bool,
	v1 func(K1) bool,
) (bool, error) {
	items := make([]typedSort2[K0, K1], len(tuples))
	for i, tup := range tuples {
		if i&255 == 0 {
			if err := CheckContext(ctx); err != nil {
				return false, err
			}
		}
		if c0 >= len(tup.Values) || c1 >= len(tup.Values) {
			return false, nil
		}
		k0, ok0 := tup.Values[c0].(K0)
		k1, ok1 := tup.Values[c1].(K1)
		if !ok0 || !ok1 || (v0 != nil && !v0(k0)) || (v1 != nil && !v1(k1)) {
			return false, nil
		}
		items[i] = typedSort2[K0, K1]{tup: tup, k0: k0, k1: k1}
	}
	slices.SortStableFunc(items, func(a, b typedSort2[K0, K1]) int {
		if c := cmp.Compare(a.k0, b.k0); c != 0 {
			if d0 {
				return -c
			}
			return c
		}
		c := cmp.Compare(a.k1, b.k1)
		if d1 {
			return -c
		}
		return c
	})
	for i := range items {
		tuples[i] = items[i].tup
	}
	return true, nil
}
