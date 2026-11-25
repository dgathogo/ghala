package exec

import "math"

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

// estimateJoinCosts prices the three join strategies from the input
// cardinalities, the number of cross-side equality keys, and whether an inner
// index can serve the probe:
//
//	probe  = outer × (log₂ inner + expectedMatches × keys)
//	build  = (inner + outer) × keys + outputRows
//	nested = outer × inner
//
// expectedMatches is the estimated inner rows one outer key matches. The engine
// keeps no statistics, so until Phase 5's per-index distinct-key counts land an
// equality probe is assumed selective — one match — and outputRows = outer. keys
// scales the per-row key-encoding work (each row's key encodes that many columns),
// so a compound key costs more per row. A join with no usable index has an
// infinite probe cost, so the index strategy is never chosen.
func estimateJoinCosts(outerRows, innerRows, keys int, hasIndex bool) joinCosts {
	o := float64(outerRows)
	i := float64(innerRows)
	k := float64(keys)
	if k < 1 {
		k = 1
	}
	const expectedMatches = 1.0
	output := o * expectedMatches
	costs := joinCosts{
		build:  i*k + o*k + output,
		nested: o * i,
	}
	if hasIndex && innerRows > 0 {
		costs.probe = o * (math.Log2(i) + expectedMatches*k)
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
// estimate — the stability policy T5.5 requires of the statistics layer. The
// planner keeps the written join order (it does not reorder), and the plan cache
// re-plans only on a schema change (epoch), so a repeated query reuses its plan
// and its strategy rather than re-deciding on a drifting estimate.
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
