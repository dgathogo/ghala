package exec

// OpCounters reports an operator's execution counters for `explain analyze`.
// The zero value means the operator reports none. The counters turn a plan's
// shape into evidence: an index join's probes and candidates decoded, a nested
// loop's pairs evaluated, a hash join's build and probe rows. They are cheap
// integer increments on the hot path, so a plan can be attributed without a
// profiler.
type OpCounters struct {
	// IndexProbes is the number of index lookups the operator issued.
	IndexProbes int64
	// CandidatesDecoded is the number of index candidates decoded into rows.
	CandidatesDecoded int64
	// PairsEvaluated is the number of join pairs the predicate was evaluated on.
	PairsEvaluated int64
	// CombinesEvaluated is the number of combined rows a nested-loop join
	// materialized; with the fast predicate it equals the output row count.
	CombinesEvaluated int64
	// BuildRows is the number of rows the hash join built its table from.
	BuildRows int64
	// ProbeRows is the number of rows the hash join probed with.
	ProbeRows int64
}

// counterOperator is implemented by operators that expose execution counters.
type counterOperator interface {
	Counters() OpCounters
}

// Counters reports the index join's probes and decoded candidates.
func (op *IndexJoinOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes, CandidatesDecoded: op.candidatesDecoded}
}

// Counters reports the index scan's probes and decoded candidates.
func (op *IndexScanOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes, CandidatesDecoded: op.candidatesDecoded}
}

// Counters reports the ordered index scan's probes and decoded candidates.
func (op *IndexOrderScanOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes, CandidatesDecoded: op.candidatesDecoded}
}

// Counters reports the nested-loop join's evaluated pairs and materialized rows.
func (op *NestedLoopJoinOperator) Counters() OpCounters {
	return OpCounters{PairsEvaluated: op.pairsEvaluated, CombinesEvaluated: op.combines}
}

// Counters reports the hash join's build and probe rows.
func (op *HashJoinOperator) Counters() OpCounters {
	return OpCounters{BuildRows: op.buildRowCount, ProbeRows: op.probeRows}
}

// Counters reports the hash anti-join's build and probe rows.
func (op *HashAntiJoinOperator) Counters() OpCounters {
	return OpCounters{BuildRows: op.buildRowCount, ProbeRows: op.probeRows}
}

// Counters reports the text scan's decoded candidates.
func (op *TextScanOperator) Counters() OpCounters {
	return OpCounters{CandidatesDecoded: op.candidatesDecoded}
}

// Counters reports the text search's decoded candidates.
func (op *TextSearchOperator) Counters() OpCounters {
	return OpCounters{CandidatesDecoded: op.candidatesDecoded}
}
