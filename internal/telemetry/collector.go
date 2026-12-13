// Package telemetry provides per-database, zero-dependency metric collection
// for the engine. A Collector is plain atomic counters; the zero-overhead mode
// is a nil Collector, not a build tag. Metrics are declared once in a fixed
// registry that both Snapshot and the information_schema.telemetry virtual
// table derive from, so names, kinds, and ordering cannot drift.
package telemetry

import (
	"math"
	"sync/atomic"
)

// ClampUint64ToInt64 converts v to int64, clamping values above math.MaxInt64.
func ClampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// MetricKind classifies a metric's behavior over time.
type MetricKind string

const (
	// KindCounter marks a monotonically increasing total.
	KindCounter MetricKind = "counter"
	// KindGauge marks a value that rises and falls with engine state.
	KindGauge MetricKind = "gauge"
)

// Metric is one named measurement as reported by Snapshot.
type Metric struct {
	Name  string
	Value int64
	Kind  MetricKind
}

// Collector records engine metrics for one database using atomic counters.
// The nil *Collector is a disabled collector: every recorder is a no-op and
// Snapshot reports nothing.
//
// The On* methods implement the buffer pool's observer seam (structural
// conformance — neither package imports the other); the Record* methods are
// the direct recording API for the remaining seams.
type Collector struct {
	poolHits               atomic.Uint64
	poolMisses             atomic.Uint64
	pagesEvicted           atomic.Uint64
	pagesFlushed           atomic.Uint64
	walFramesWritten       atomic.Uint64
	walFramesReplay        atomic.Int64
	txCommitted            atomic.Uint64
	txAborted              atomic.Uint64
	txActive               atomic.Int64
	txGroupCommitBatches   atomic.Uint64
	txUpdateCallsCommitted atomic.Uint64
	txSavepointRollbacks   atomic.Uint64
	gateBusy               atomic.Uint64
	queries                atomic.Uint64
	queryErrors            atomic.Uint64
	errors                 atomic.Uint64
}

// NewCollector creates an initialized metrics Collector.
func NewCollector() *Collector {
	return &Collector{}
}

// OnPoolHit counts a page fetch served from a resident frame.
func (c *Collector) OnPoolHit() {
	if c == nil {
		return
	}
	c.poolHits.Add(1)
}

// OnPoolMiss counts a page fetch that required storage I/O.
func (c *Collector) OnPoolMiss() {
	if c == nil {
		return
	}
	c.poolMisses.Add(1)
}

// OnPageEvict counts a resident frame evicted from the pool.
func (c *Collector) OnPageEvict() {
	if c == nil {
		return
	}
	c.pagesEvicted.Add(1)
}

// OnPageFlush counts a dirty frame successfully written to storage.
func (c *Collector) OnPageFlush() {
	if c == nil {
		return
	}
	c.pagesFlushed.Add(1)
}

// RecordWALFrameWritten counts one frame appended to the write-ahead log.
func (c *Collector) RecordWALFrameWritten() {
	if c == nil {
		return
	}
	c.walFramesWritten.Add(1)
}

// RecordWALFrameReplayed counts frames applied during startup recovery. A
// non-positive count records nothing.
func (c *Collector) RecordWALFrameReplayed(n int) {
	if c == nil || n <= 0 {
		return
	}
	c.walFramesReplay.Add(int64(n))
}

// RecordTxCommitted counts one durable commit mark, whether from an explicit
// transaction or an autocommit statement.
func (c *Collector) RecordTxCommitted() {
	if c == nil {
		return
	}
	c.txCommitted.Add(1)
}

// RecordTxAborted counts one aborted transaction.
func (c *Collector) RecordTxAborted() {
	if c == nil {
		return
	}
	c.txAborted.Add(1)
}

// IncActiveTx raises the open write transaction gauge by one.
func (c *Collector) IncActiveTx() {
	if c == nil {
		return
	}
	c.txActive.Add(1)
}

// DecActiveTx lowers the open write transaction gauge by one.
func (c *Collector) DecActiveTx() {
	if c == nil {
		return
	}
	c.txActive.Add(-1)
}

// RecordGateBusy counts a writer that could not take the write gate within
// the busy timeout.
func (c *Collector) RecordGateBusy() {
	if c == nil {
		return
	}
	c.gateBusy.Add(1)
}

// RecordError counts one internally swallowed error.
func (c *Collector) RecordError() {
	if c == nil {
		return
	}
	c.errors.Add(1)
}

// RecordGroupCommitBatch counts one committed physical group-commit batch.
func (c *Collector) RecordGroupCommitBatch() {
	if c == nil {
		return
	}
	c.txGroupCommitBatches.Add(1)
}

// RecordUpdateCallCommitted counts one committed logical Engine.Update caller.
func (c *Collector) RecordUpdateCallCommitted() {
	if c == nil {
		return
	}
	c.txUpdateCallsCommitted.Add(1)
}

// RecordSavepointRollback counts one transaction or batch savepoint rollback.
func (c *Collector) RecordSavepointRollback() {
	if c == nil {
		return
	}
	c.txSavepointRollbacks.Add(1)
}

// RecordQuery counts one executed query or statement.
func (c *Collector) RecordQuery() {
	if c == nil {
		return
	}
	c.queries.Add(1)
}

// RecordQueryError counts one failed query or statement execution.
func (c *Collector) RecordQueryError() {
	if c == nil {
		return
	}
	c.queryErrors.Add(1)
}

// TxCommitted returns the total committed physical write transactions.
func (c *Collector) TxCommitted() uint64 {
	if c == nil {
		return 0
	}
	return c.txCommitted.Load()
}

// TxAborted returns the total aborted physical write transactions.
func (c *Collector) TxAborted() uint64 {
	if c == nil {
		return 0
	}
	return c.txAborted.Load()
}

// TxActive returns the current number of active physical write transactions.
func (c *Collector) TxActive() int64 {
	if c == nil {
		return 0
	}
	return c.txActive.Load()
}

// TxGroupCommitBatches returns the number of committed group-commit batches.
func (c *Collector) TxGroupCommitBatches() uint64 {
	if c == nil {
		return 0
	}
	return c.txGroupCommitBatches.Load()
}

// TxUpdateCallsCommitted returns the number of committed logical Engine.Update callers.
func (c *Collector) TxUpdateCallsCommitted() uint64 {
	if c == nil {
		return 0
	}
	return c.txUpdateCallsCommitted.Load()
}

// TxSavepointRollbacks returns the number of rolled-back transaction or batch savepoints.
func (c *Collector) TxSavepointRollbacks() uint64 {
	if c == nil {
		return 0
	}
	return c.txSavepointRollbacks.Load()
}

// GateBusy returns the number of lock busy timeouts encountered.
func (c *Collector) GateBusy() uint64 {
	if c == nil {
		return 0
	}
	return c.gateBusy.Load()
}

// Queries returns the total queries/statements executed.
func (c *Collector) Queries() uint64 {
	if c == nil {
		return 0
	}
	return c.queries.Load()
}

// QueryErrors returns the total failed queries/statements executed.
func (c *Collector) QueryErrors() uint64 {
	if c == nil {
		return 0
	}
	return c.queryErrors.Load()
}

// Errors returns the total internal swallowed errors recorded on Collector.
func (c *Collector) Errors() uint64 {
	if c == nil {
		return 0
	}
	return c.errors.Load()
}

// metricDesc declares one metric: its stable name, kind, and loader.
type metricDesc struct {
	name string
	kind MetricKind
	load func(c *Collector) int64
}

// registry is the single source of truth for the Collector-owned metric set.
var registry = [...]metricDesc{
	{"pool_hits_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.poolHits.Load()) }},
	{"pool_misses_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.poolMisses.Load()) }},
	{"pages_evicted_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.pagesEvicted.Load()) }},
	{"pages_flushed_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.pagesFlushed.Load()) }},
	{
		"wal_frames_written_total",
		KindCounter,
		func(c *Collector) int64 { return ClampUint64ToInt64(c.walFramesWritten.Load()) },
	},
	{"wal_frames_replayed_total", KindCounter, func(c *Collector) int64 { return c.walFramesReplay.Load() }},
	{"tx_committed_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.txCommitted.Load()) }},
	{"tx_aborted_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.txAborted.Load()) }},
	{"tx_active", KindGauge, func(c *Collector) int64 { return c.txActive.Load() }},
	{
		"tx_group_commit_batches_total",
		KindCounter,
		func(c *Collector) int64 { return ClampUint64ToInt64(c.txGroupCommitBatches.Load()) },
	},
	{
		"tx_update_calls_committed_total",
		KindCounter,
		func(c *Collector) int64 { return ClampUint64ToInt64(c.txUpdateCallsCommitted.Load()) },
	},
	{
		"tx_savepoint_rollbacks_total",
		KindCounter,
		func(c *Collector) int64 { return ClampUint64ToInt64(c.txSavepointRollbacks.Load()) },
	},
	{"gate_busy_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.gateBusy.Load()) }},
	{"queries_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.queries.Load()) }},
	{"query_errors_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.queryErrors.Load()) }},
	{"errors_total", KindCounter, func(c *Collector) int64 { return ClampUint64ToInt64(c.errors.Load()) }},
}

// Snapshot returns the current metrics in registry order. A nil collector
// reports nil.
func (c *Collector) Snapshot() []Metric {
	if c == nil {
		return nil
	}
	out := make([]Metric, 0, len(registry))
	for i := range registry {
		d := &registry[i]
		out = append(out, Metric{Name: d.name, Value: d.load(c), Kind: d.kind})
	}
	return out
}
