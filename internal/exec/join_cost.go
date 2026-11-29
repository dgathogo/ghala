package exec

import (
	"math"

	"github.com/dgathogo/zenithdb/internal/table"
)

// joinStrategy identifies a physical join strategy — the unit a cost comparison
// selects between. The zero value is the nested loop, the universal fallback.
type joinStrategy int

const (
	// joinStrategyNested is the nested-loop join: every outer×inner pair.
	joinStrategyNested joinStrategy = iota
	// joinStrategyHash is the hash join: build one side's table, probe with the
	// other.
	joinStrategyHash
	// joinStrategyIndex is the index nested-loop join: one index probe per outer
	// row.
	joinStrategyIndex
)

// String names the strategy, for labels and test failures.
func (s joinStrategy) String() string {
	switch s {
	case joinStrategyIndex:
		return "index"
	case joinStrategyHash:
		return "hash"
	default:
		return "nested"
	}
}

// joinCosts are the estimated costs of the three join strategies for one join, in
// abstract units (one unit ≈ one row touched). Only their order matters, so the
// constants are relative, not absolute.
type joinCosts struct {
	// probe is the index nested-loop cost: one B-tree descent per outer row plus
	// the candidates it decodes.
	probe float64
	// build is the hash cost: build one side's table, probe with the other, and
	// emit the output.
	build float64
	// nested is the nested-loop cost: every outer×inner pair.
	nested float64
}

// estimateJoinCosts prices the three join strategies assuming one expected
// match per outer key. Callers with inner-index cardinality statistics should
// call estimateJoinCostsWithMatches.
func estimateJoinCosts(outerRows, innerRows, keys int, hasIndex bool) joinCosts {
	return estimateJoinCostsWithMatches(outerRows, innerRows, keys, hasIndex, 1.0)
}

// estimateJoinCostsWithMatches prices the three join strategies from the input
// cardinalities, the number of cross-side equality keys, whether an inner index
// can serve the probe, and the expected inner matches per outer key:
//
//	probe  = outer × (log₂ inner + expectedMatches × keys + (expectedMatches - 1))
//	build  = (inner + outer) × keys + outer × expectedMatches
//	nested = outer × inner
//
// Each additional candidate matched by an index probe beyond the first pays a
// heap-fetch/decode penalty relative to an in-memory hash match, so a
// low-cardinality non-unique index naturally prices above a hash build when
// outer × expectedMatches approaches inner.
func estimateJoinCostsWithMatches(
	outerRows, innerRows, keys int,
	hasIndex bool,
	expectedMatches float64,
) joinCosts {
	o := float64(outerRows)
	i := float64(innerRows)
	k := float64(keys)
	if k < 1 {
		k = 1
	}
	if expectedMatches < 1.0 {
		expectedMatches = 1.0
	}
	output := o * expectedMatches
	costs := joinCosts{
		build:  i*k + o*k + output,
		nested: o * i,
	}
	if hasIndex && innerRows > 0 {
		costs.probe = o * (math.Log2(i) + expectedMatches*k + (expectedMatches - 1.0))
	} else {
		costs.probe = math.Inf(1)
	}
	return costs
}

// cost returns the cost a strategy carries in a joinCosts.
func (c joinCosts) cost(s joinStrategy) float64 {
	switch s {
	case joinStrategyIndex:
		return c.probe
	case joinStrategyHash:
		return c.build
	default:
		return c.nested
	}
}

// cheapest returns the least-cost strategy among those the caller marks available,
// preferring the safer strategy on a tie: nested, then hash, then index. hasNested
// is false for an equi-join, where a hash join dominates a nested loop
// asymptotically (O(inner+outer) vs O(outer×inner)), so the nested cost is not a
// candidate there.
//
// The tie-break is fixed and total, so the choice is deterministic for a given
// estimate.
func (c joinCosts) cheapest(hasHash, hasIndex, hasNested bool) joinStrategy {
	best := joinStrategyNested
	bestCost := math.Inf(1)
	if hasNested {
		bestCost = c.nested
	}
	if hasHash && c.build < bestCost {
		best, bestCost = joinStrategyHash, c.build
	}
	if hasIndex && c.probe < bestCost {
		best = joinStrategyIndex
	}
	return best
}

// chooseJoinStrategy returns the least-cost strategy for a join, given the two
// inputs' estimated cardinalities and which strategies are available. An unknown
// cardinality returns the nested loop, the safe strategy; a caller that needs a
// different default keeps its own when the index join is not chosen.
func chooseJoinStrategy(outer, inner Operator, keys int, hasHash, hasIndex, hasNested bool) joinStrategy {
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return joinStrategyNested
	}
	return estimateJoinCosts(outerRows, innerRows, keys, hasIndex).cheapest(hasHash, hasIndex, hasNested)
}

// chooseJoinStrategyForKeys prices strategies using the inner index's
// distinct-key cardinality to estimate expectedMatches per probe.
func chooseJoinStrategyForKeys(
	outer, inner Operator,
	keys []joinKey,
	hasHash, hasIndex, hasNested bool,
) joinStrategy {
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return joinStrategyNested
	}
	matches := expectedInnerMatches(inner, keys)
	costs := estimateJoinCostsWithMatches(outerRows, innerRows, len(keys), hasIndex, matches)
	if hasIndex && innerRows > 0 && isKeyCoveredJoin(inner, keys) {
		k := float64(max(1, len(keys)))
		costs.probe = float64(outerRows) * (math.Log2(float64(innerRows)) + max(1.0, matches)*k)
	}
	return costs.cheapest(hasHash, hasIndex, hasNested)
}

// isKeyCoveredJoin reports whether an equality index probe on inner can be
// served directly from the index keys without fetching heap rows.
func isKeyCoveredJoin(inner Operator, keys []joinKey) bool {
	scan, ok := inner.(*TableScanOperator)
	if !ok || scan.table == nil {
		return false
	}
	if _, isOverlay := scan.table.(table.IndexOverlay); isOverlay {
		return false
	}
	name, _, ok := matchCompositeIndex(scan.table, keys)
	if !ok {
		return false
	}
	idxMeta, found := findIndex(scan.table, name)
	if !found {
		return false
	}
	schema := scan.table.Schema()
	if !projectionIndexCovered(scan.Project, idxMeta.Columns, schema) {
		return false
	}
	metas := scan.table.ColumnMeta()
	for _, colName := range idxMeta.Columns {
		pos := indexOfColumn(schema, colName)
		if pos < 0 || pos >= len(metas) || !keyCoveredValueSafeType(metas[pos].TypeID) {
			return false
		}
	}
	return true
}

// expectedInnerMatches estimates how many inner rows match one outer key value,
// derived from the inner scan's row count and indexed distinct-key counts.
// Returns 1.0 when the key is unique or cardinality metadata is unavailable.
func expectedInnerMatches(inner Operator, keys []joinKey) float64 {
	if len(keys) == 0 {
		return 1.0
	}
	view := scanView(inner)
	if view == nil {
		return 1.0
	}
	rows := view.RowCount()
	if rows <= 0 {
		return 1.0
	}
	schema := view.Schema()
	meta := view.ColumnMeta()
	if name, _, ok := matchCompositeIndex(view, keys); ok {
		if idx, found := findIndex(view, name); found && len(idx.Columns) == len(keys) && idx.KeyUnique(meta) {
			return 1.0
		}
	}
	div := 1
	any := false
	for _, k := range keys {
		if k.innerIdx < 0 || k.innerIdx >= len(schema) {
			continue
		}
		idx, ok := singleColumnIndex(view, schema[k.innerIdx])
		if !ok {
			continue
		}
		if idx.KeyUnique(meta) {
			return 1.0
		}
		if d, ok := indexDistinctKeys(view, idx.Name); ok && d > 0 {
			div = cappedMul(div, d)
			any = true
		}
	}
	if !any || div <= 0 {
		return 1.0
	}
	return max(1.0, float64(rows)/float64(div))
}
