// Package telemetry provides per-database, zero-dependency metric collection
// for the engine. A Collector is plain atomic counters; the zero-overhead mode
// is a nil Collector, not a build tag.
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

// Metric is one named measurement reported by information_schema.telemetry and Engine.Stats.
type Metric struct {
	Name  string
	Value int64
	Kind  MetricKind
}

// Collector records engine metrics for one database using atomic counters.
// The nil *Collector is a disabled collector: every recorder is a no-op and
// every getter returns 0.
type Collector struct {
	txCommitted            atomic.Uint64
	txAborted              atomic.Uint64
	txActive               atomic.Int64
	txGroupCommitBatches   atomic.Uint64
	txUpdateCallsCommitted atomic.Uint64
	txSavepointRollbacks   atomic.Uint64
	gateBusy               atomic.Uint64
	queries                atomic.Uint64
	queryErrors            atomic.Uint64
}

// NewCollector creates an initialized metrics Collector.
func NewCollector() *Collector {
	return &Collector{}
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
