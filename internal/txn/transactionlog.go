package txn

import "github.com/dgathogo/zenithdb/internal/wal"

// TransactionLog drives transaction lifecycle through WAL marks with
// append-only semantics.
//
// Rollback appends an Abort Mark (FrameTypeAbortMark); the transaction's
// frames are discarded during recovery — no on-disk truncation happens for
// statement rollbacks. Commit appends a Commit Mark (FrameTypeCommitMark) and
// fsyncs the WAL for durability. Recovery identifies transactions by their
// marks and each frame's TxID; no begin record is written or needed.
type TransactionLog struct {
	wal *wal.Writer
}

// NewTransactionLog creates a TransactionLog bound to the given WAL writer.
func NewTransactionLog(w *wal.Writer) *TransactionLog {
	return &TransactionLog{wal: w}
}

// Rollback appends an Abort Mark (FrameTypeAbortMark) for the transaction without truncating the WAL.
func (tl *TransactionLog) Rollback(txID uint32) error {
	return tl.wal.Abort(txID)
}

// Commit appends a Commit Mark (FrameTypeCommitMark) and fsyncs the WAL for durability.
func (tl *TransactionLog) Commit(txID uint32) error {
	return tl.wal.Commit(txID)
}
