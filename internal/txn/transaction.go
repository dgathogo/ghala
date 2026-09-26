package txn

import (
	"errors"
	"sync"
)

// TxState enumerates the transaction states.
type TxState uint8

const (
	// TxIdle indicates no active transaction.
	TxIdle TxState = 0

	// TxActive indicates an active transaction.
	TxActive TxState = 1

	// TxAborted indicates the transaction was aborted by a statement failure;
	// only ROLLBACK is accepted (PostgreSQL behavior).
	TxAborted TxState = 2
)

var (
	// ErrTransactionAborted indicates an operation was rejected because the transaction is in
	// an aborted state after a statement failure; only ROLLBACK is accepted.
	ErrTransactionAborted = errors.New("current transaction is aborted, only ROLLBACK accepted")

	// ErrNoActiveTransaction indicates an operation requires an active transaction.
	ErrNoActiveTransaction = errors.New("no active transaction")

	// ErrTransactionClosed indicates an operation was attempted on a closed transaction context.
	ErrTransactionClosed = errors.New("transaction context is closed")
)

// TxIndexQueue represents the transaction lifecycle hooks for a deferred index queue.
type TxIndexQueue interface {
	SetTxID(txID uint32)
	Commit(txID uint32) error
	Rollback() error
}

// IndexFlusher defines the interface for flushing deferred index changes to the B+Tree
// before the transaction's Commit Mark is written.
type IndexFlusher interface {
	FlushIndexes() error
}

// Transaction tracks transaction state and enforces strict abort-on-error semantics:
//
// On any statement failure, the transaction is automatically marked as aborted (Abort Mark,
// Type 4) and enters an error state where only ROLLBACK is accepted.
// ROLLBACK clears the error state, allowing a new transaction to begin.
type Transaction struct {
	mu      sync.Mutex
	tl      *TransactionLog
	iq      TxIndexQueue
	flusher IndexFlusher
	state   TxState
	txID    uint32
	seeded  bool
	closed  bool
}

// NewTransaction creates a Transaction bound to the given TransactionLog.
func NewTransaction(tl *TransactionLog) *Transaction {
	return &Transaction{
		tl:    tl,
		state: TxIdle,
	}
}

// NewTransactionWithID creates a Transaction whose transactions use the given
// engine-assigned ID instead of a per-instance counter, so WAL frames from
// concurrent transactions never share a TxID.
func NewTransactionWithID(tl *TransactionLog, id uint32) *Transaction {
	return &Transaction{
		tl:     tl,
		state:  TxIdle,
		txID:   id,
		seeded: true,
	}
}

// State returns the current transaction state.
func (t *Transaction) State() TxState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// TxID returns the current transaction ID (0 if none active).
func (t *Transaction) TxID() uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.txID
}

// SetIndexQueue associates a TxIndexQueue with this transaction.
func (t *Transaction) SetIndexQueue(iq TxIndexQueue) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.iq = iq
}

// SetIndexFlusher sets the IndexFlusher (e.g. *FlushTrigger) that flushes deferred index
// changes to the B+Tree before the transaction's Commit Mark is written.
func (t *Transaction) SetIndexFlusher(flusher IndexFlusher) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flusher = flusher
}

// IsClosed reports whether the transaction context has been closed.
func (t *Transaction) IsClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// InTransaction reports whether a transaction is active.
func (t *Transaction) InTransaction() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state == TxActive
}

// IsInErrorState reports whether the transaction is in an aborted state.
func (t *Transaction) IsInErrorState() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state == TxAborted
}

// Begin starts a new transaction, assigning a monotonically increasing TxID.
func (t *Transaction) Begin() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrTransactionClosed
	}
	if t.state == TxAborted {
		return ErrTransactionAborted
	}

	if !t.seeded {
		t.txID++
	}
	if t.iq != nil {
		t.iq.SetTxID(t.txID)
	}
	if err := t.tl.Begin(t.txID); err != nil {
		return err
	}
	t.state = TxActive
	return nil
}

// StatementError is invoked on any statement failure. It appends an Abort Mark (Type 4) and
// enters the error state where only ROLLBACK is accepted.
func (t *Transaction) StatementError() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrTransactionClosed
	}
	if t.state == TxAborted {
		return ErrTransactionAborted
	}
	if t.state != TxActive {
		return ErrNoActiveTransaction
	}

	if t.iq != nil {
		_ = t.iq.Rollback()
	}
	if err := t.tl.Rollback(t.txID); err != nil {
		return err
	}
	t.state = TxAborted
	return nil
}

// commitLocked commits the active transaction. Caller must hold t.mu.
func (t *Transaction) commitLocked() error {
	if t.state == TxAborted {
		return ErrTransactionAborted
	}
	if t.state != TxActive {
		return ErrNoActiveTransaction
	}

	if t.iq != nil {
		if err := t.iq.Commit(t.txID); err != nil {
			return err
		}
	}
	if t.flusher != nil {
		if err := t.flusher.FlushIndexes(); err != nil {
			return err
		}
	}
	if err := t.tl.Commit(t.txID); err != nil {
		return err
	}
	t.state = TxIdle
	return nil
}

// Commit commits the active transaction and returns to the idle state.
func (t *Transaction) Commit() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrTransactionClosed
	}
	return t.commitLocked()
}

// Rollback rolls back the active transaction or clears the error state, returning to idle.
func (t *Transaction) Rollback() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrTransactionClosed
	}

	if t.state == TxAborted {
		if t.iq != nil {
			_ = t.iq.Rollback()
		}
		t.state = TxIdle
		return nil
	}
	if t.state != TxActive {
		return ErrNoActiveTransaction
	}

	if t.iq != nil {
		_ = t.iq.Rollback()
	}
	if err := t.tl.Rollback(t.txID); err != nil {
		return err
	}
	t.state = TxIdle
	return nil
}

// Close closes the transaction context, performing an atomic implicit commit if a transaction is active.
// Subsequent calls to Close are no-ops.
func (t *Transaction) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return nil
	}
	t.closed = true

	if t.state == TxActive {
		return t.commitLocked()
	}
	return nil
}
