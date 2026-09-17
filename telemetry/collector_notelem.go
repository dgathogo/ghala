//go:build notelem

package telemetry

// Collector is a zero-cost no-op stub when compiled with -tags notelem.
type Collector struct{}

// NewCollector returns a stub Collector.
func NewCollector() *Collector {
	return &Collector{}
}

// Default is the global stub collector.
var Default = NewCollector()

func (c *Collector) RecordPageRead()                      {}
func (c *Collector) RecordPageWrite()                     {}
func (c *Collector) RecordPageEvict()                     {}
func (c *Collector) RecordWALFrameWritten()               {}
func (c *Collector) RecordWALFrameReplayed()              {}
func (c *Collector) RecordTxCommitted()                   {}
func (c *Collector) RecordTxAborted()                     {}
func (c *Collector) IncActiveTx()                         {}
func (c *Collector) DecActiveTx()                         {}
func (c *Collector) RecordLockConflict()                  {}
func (c *Collector) RecordBTreeSplit()                    {}
func (c *Collector) SetIndexQueuePending(count uint64)    {}
func (c *Collector) RecordIndexQueueFlushed(count uint64) {}
func (c *Collector) RecordError()                         {}
func (c *Collector) Reset()                               {}

func (c *Collector) Snapshot() TelemetrySnapshot {
	return TelemetrySnapshot{}
}
