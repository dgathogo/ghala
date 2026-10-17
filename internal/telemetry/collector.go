// Package telemetry provides per-database, zero-dependency metric collection
// for the engine. A Collector is plain atomic counters; the zero-overhead mode
// is a nil Collector, not a build tag. Metrics are declared once in a fixed
// registry that both Snapshot and the information_schema.telemetry virtual
// table derive from, so names, kinds, and ordering cannot drift.
package telemetry

import "sync/atomic"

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
	poolHits         atomic.Uint64
	poolMisses       atomic.Uint64
	pagesEvicted     atomic.Uint64
	pagesFlushed     atomic.Uint64
	flushRefusals    atomic.Uint64
	walFramesWritten atomic.Uint64
	walFramesReplay  atomic.Int64
	txCommitted      atomic.Uint64
	txAborted        atomic.Uint64
	txActive         atomic.Int64
	gateBusy         atomic.Uint64
	errors           atomic.Uint64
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

// OnFlushRefusal counts a dirty frame the durability tripwire held back
// because its WAL record is not yet durable.
func (c *Collector) OnFlushRefusal() {
	if c == nil {
		return
	}
	c.flushRefusals.Add(1)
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

// metricDesc declares one metric: its stable name, kind, and loader.
type metricDesc struct {
	name string
	kind MetricKind
	load func(c *Collector) int64
}

// registry is the single source of truth for the metric set. Snapshot and the
// information_schema.telemetry virtual table both derive from it, in this
// order.
var registry = [...]metricDesc{
	{"pool_hits_total", KindCounter, func(c *Collector) int64 { return int64(c.poolHits.Load()) }},
	{"pool_misses_total", KindCounter, func(c *Collector) int64 { return int64(c.poolMisses.Load()) }},
	{"pages_evicted_total", KindCounter, func(c *Collector) int64 { return int64(c.pagesEvicted.Load()) }},
	{"pages_flushed_total", KindCounter, func(c *Collector) int64 { return int64(c.pagesFlushed.Load()) }},
	{"flush_refusals_total", KindCounter, func(c *Collector) int64 { return int64(c.flushRefusals.Load()) }},
	{"wal_frames_written_total", KindCounter, func(c *Collector) int64 { return int64(c.walFramesWritten.Load()) }},
	{"wal_frames_replayed_total", KindCounter, func(c *Collector) int64 { return c.walFramesReplay.Load() }},
	{"tx_committed_total", KindCounter, func(c *Collector) int64 { return int64(c.txCommitted.Load()) }},
	{"tx_aborted_total", KindCounter, func(c *Collector) int64 { return int64(c.txAborted.Load()) }},
	{"tx_active", KindGauge, func(c *Collector) int64 { return c.txActive.Load() }},
	{"gate_busy_total", KindCounter, func(c *Collector) int64 { return int64(c.gateBusy.Load()) }},
	{"errors_total", KindCounter, func(c *Collector) int64 { return int64(c.errors.Load()) }},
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
