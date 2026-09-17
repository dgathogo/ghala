//go:build !notelem

package telemetry

import (
	"runtime"
	"sync/atomic"
)

// Collector records in-process metrics using atomic counters.
type Collector struct {
	pagesReadTotal             atomic.Uint64
	pagesWrittenTotal          atomic.Uint64
	pagesEvictedTotal          atomic.Uint64
	walFramesWrittenTotal      atomic.Uint64
	walFramesReplayedTotal     atomic.Uint64
	transactionsCommittedTotal atomic.Uint64
	transactionsAbortedTotal   atomic.Uint64
	transactionsActive         atomic.Int32
	lockConflictsTotal         atomic.Uint64
	btreeNodeSplitsTotal       atomic.Uint64
	indexQueuePending          atomic.Uint64
	indexQueueFlushedTotal     atomic.Uint64
	errorsTotal                atomic.Uint64
}

// NewCollector creates an initialized metrics Collector.
func NewCollector() *Collector {
	return &Collector{}
}

// Default is the global default metrics collector.
var Default = NewCollector()

func (c *Collector) RecordPageRead() {
	c.pagesReadTotal.Add(1)
}

func (c *Collector) RecordPageWrite() {
	c.pagesWrittenTotal.Add(1)
}

func (c *Collector) RecordPageEvict() {
	c.pagesEvictedTotal.Add(1)
}

func (c *Collector) RecordWALFrameWritten() {
	c.walFramesWrittenTotal.Add(1)
}

func (c *Collector) RecordWALFrameReplayed() {
	c.walFramesReplayedTotal.Add(1)
}

func (c *Collector) RecordTxCommitted() {
	c.transactionsCommittedTotal.Add(1)
}

func (c *Collector) RecordTxAborted() {
	c.transactionsAbortedTotal.Add(1)
}

func (c *Collector) IncActiveTx() {
	c.transactionsActive.Add(1)
}

func (c *Collector) DecActiveTx() {
	c.transactionsActive.Add(-1)
}

func (c *Collector) RecordLockConflict() {
	c.lockConflictsTotal.Add(1)
}

func (c *Collector) RecordBTreeSplit() {
	c.btreeNodeSplitsTotal.Add(1)
}

func (c *Collector) SetIndexQueuePending(count uint64) {
	c.indexQueuePending.Store(count)
}

func (c *Collector) RecordIndexQueueFlushed(count uint64) {
	c.indexQueueFlushedTotal.Add(count)
}

func (c *Collector) RecordError() {
	c.errorsTotal.Add(1)
}

// Reset zeroes all internal counters and gauges.
func (c *Collector) Reset() {
	c.pagesReadTotal.Store(0)
	c.pagesWrittenTotal.Store(0)
	c.pagesEvictedTotal.Store(0)
	c.walFramesWrittenTotal.Store(0)
	c.walFramesReplayedTotal.Store(0)
	c.transactionsCommittedTotal.Store(0)
	c.transactionsAbortedTotal.Store(0)
	c.transactionsActive.Store(0)
	c.lockConflictsTotal.Store(0)
	c.btreeNodeSplitsTotal.Store(0)
	c.indexQueuePending.Store(0)
	c.indexQueueFlushedTotal.Store(0)
	c.errorsTotal.Store(0)
}

// Snapshot returns a point-in-time copy of all engine metrics.
func (c *Collector) Snapshot() TelemetrySnapshot {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	activeTx := c.transactionsActive.Load()
	if activeTx < 0 {
		activeTx = 0
	}

	numGoroutine := runtime.NumGoroutine()
	var activeGoroutines uint32
	if numGoroutine > 0 && numGoroutine <= 100_000_000 {
		activeGoroutines = uint32(numGoroutine)
	}

	return TelemetrySnapshot{
		PagesReadTotal:             c.pagesReadTotal.Load(),
		PagesWrittenTotal:          c.pagesWrittenTotal.Load(),
		PagesEvictedTotal:          c.pagesEvictedTotal.Load(),
		WALFramesWrittenTotal:      c.walFramesWrittenTotal.Load(),
		WALFramesReplayedTotal:     c.walFramesReplayedTotal.Load(),
		TransactionsCommittedTotal: c.transactionsCommittedTotal.Load(),
		TransactionsAbortedTotal:   c.transactionsAbortedTotal.Load(),
		TransactionsActive:         uint32(activeTx),
		LockConflictsTotal:         c.lockConflictsTotal.Load(),
		BTreeNodeSplitsTotal:       c.btreeNodeSplitsTotal.Load(),
		IndexQueuePending:          c.indexQueuePending.Load(),
		IndexQueueFlushedTotal:     c.indexQueueFlushedTotal.Load(),
		ErrorsTotal:                c.errorsTotal.Load(),
		GCAllocationsBytes:         m.Alloc,
		GoroutinesActive:           activeGoroutines,
	}
}
