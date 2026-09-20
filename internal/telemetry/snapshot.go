// Package telemetry provides zero-dependency, local-only metric collection and structured logging.
package telemetry

// Snapshot is a point-in-time snapshot of engine metrics.
type Snapshot struct {
	PagesReadTotal             uint64
	PagesWrittenTotal          uint64
	PagesEvictedTotal          uint64
	WALFramesWrittenTotal      uint64
	WALFramesReplayedTotal     uint64
	TransactionsCommittedTotal uint64
	TransactionsAbortedTotal   uint64
	TransactionsActive         uint32
	LockConflictsTotal         uint64
	BTreeNodeSplitsTotal       uint64
	IndexQueuePending          uint64
	IndexQueueFlushedTotal     uint64
	ErrorsTotal                uint64
	GCAllocationsBytes         uint64
	GoroutinesActive           uint32
}
