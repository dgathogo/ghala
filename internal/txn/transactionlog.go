package txn

import "github.com/dgathogo/zenithdb/internal/wal"

// txStartOffset records the WAL offset at which a transaction began.
type txStartOffset struct {
	txID   uint32
	offset int64
}

// TransactionLog manages transaction lifecycle in the WAL with append-only abort semantics.
//
// On rollback, an Abort Mark (FrameTypeAbortMark) is appended to the WAL and the transaction's frames are
// discarded during recovery. No on-disk WAL truncation is performed for statement rollbacks:
// the WAL grows append-only, and the Abort Mark simply marks the
// transaction as aborted so recovery skips its frames.
type TransactionLog struct {
	wal          *wal.Writer
	startOffsets []txStartOffset
}

// NewTransactionLog creates a TransactionLog bound to the given WAL writer.
func NewTransactionLog(w *wal.Writer) *TransactionLog {
	return &TransactionLog{
		wal:          w,
		startOffsets: make([]txStartOffset, 0, 8),
	}
}

// Begin records the current WAL offset as the transaction's start offset.
func (tl *TransactionLog) Begin(txID uint32) error {
	offset := tl.wal.Offset()
	tl.startOffsets = append(tl.startOffsets, txStartOffset{txID: txID, offset: offset})
	return nil
}

// Rollback appends an Abort Mark (FrameTypeAbortMark) for the transaction without truncating the WAL.
func (tl *TransactionLog) Rollback(txID uint32) error {
	return tl.wal.Abort(txID)
}

// Commit appends a Commit Mark (FrameTypeCommitMark) and fsyncs the WAL for durability.
func (tl *TransactionLog) Commit(txID uint32) error {
	return tl.wal.Commit(txID)
}

// StartOffset returns the recorded start offset for a transaction, or -1 if not begun.
func (tl *TransactionLog) StartOffset(txID uint32) int64 {
	for _, entry := range tl.startOffsets {
		if entry.txID == txID {
			return entry.offset
		}
	}
	return -1
}
