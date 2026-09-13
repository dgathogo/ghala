package txn

import (
	"errors"
	"sync"
)

// SessionState enumerates the connection-level transaction states.
type SessionState uint8

const (
	// SessionIdle indicates no active transaction.
	SessionIdle SessionState = 0

	// SessionInTransaction indicates an active transaction.
	SessionInTransaction SessionState = 1

	// SessionError indicates the transaction was aborted by a statement failure;
	// only ROLLBACK is accepted (PostgreSQL behavior).
	SessionError SessionState = 2
)

var (
	// ErrTransactionAborted indicates an operation was rejected because the connection is in
	// an error state after a statement failure; only ROLLBACK is accepted.
	ErrTransactionAborted = errors.New("current transaction is aborted, only ROLLBACK accepted")

	// ErrNoActiveTransaction indicates an operation requires an active transaction.
	ErrNoActiveTransaction = errors.New("no active transaction")

	// ErrSessionClosed indicates an operation was attempted on a closed session.
	ErrSessionClosed = errors.New("session is closed")
)

// SessionIndexQueue represents the transaction lifecycle hooks for a deferred index queue.
type SessionIndexQueue interface {
	SetTxID(txID uint32)
	Commit(txID uint32) error
	Rollback() error
}

// IndexFlusher defines the interface for flushing deferred index changes to the B+Tree
// before the transaction's Commit Mark is written (SPEC.md Section 5).
type IndexFlusher interface {
	FlushIndexes() error
}

// Session tracks connection-level transaction state and enforces strict abort-on-error
// semantics (SPEC.md Section 5):
//
// On any statement failure, the transaction is automatically marked as aborted (Abort Mark,
// Type 4) and the connection enters an error state where only ROLLBACK is accepted.
// ROLLBACK clears the error state, allowing a new transaction to begin.
type Session struct {
	mu      sync.Mutex
	tl      *TransactionLog
	iq      SessionIndexQueue
	flusher IndexFlusher
	state   SessionState
	txID    uint32
	closed  bool
}

// NewSession creates a Session bound to the given TransactionLog.
func NewSession(tl *TransactionLog) *Session {
	return &Session{
		tl:    tl,
		state: SessionIdle,
	}
}

// State returns the current session state.
func (s *Session) State() SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// TxID returns the current transaction ID (0 if none active).
func (s *Session) TxID() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txID
}

// SetIndexQueue associates a SessionIndexQueue with this session.
func (s *Session) SetIndexQueue(iq SessionIndexQueue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iq = iq
}

// SetIndexFlusher sets the IndexFlusher (e.g. *FlushTrigger) that flushes deferred index
// changes to the B+Tree before the transaction's Commit Mark is written (SPEC.md Section 5).
func (s *Session) SetIndexFlusher(flusher IndexFlusher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flusher = flusher
}

// IsClosed reports whether the session has been closed.
func (s *Session) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// InTransaction reports whether a transaction is active.
func (s *Session) InTransaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == SessionInTransaction
}

// IsInErrorState reports whether the connection is in an error state.
func (s *Session) IsInErrorState() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == SessionError
}

// Begin starts a new transaction, assigning a monotonically increasing TxID.
func (s *Session) Begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrSessionClosed
	}
	if s.state == SessionError {
		return ErrTransactionAborted
	}

	s.txID++
	if s.iq != nil {
		s.iq.SetTxID(s.txID)
	}
	if err := s.tl.Begin(s.txID); err != nil {
		return err
	}
	s.state = SessionInTransaction
	return nil
}

// StatementError is invoked on any statement failure. It appends an Abort Mark (Type 4) and
// enters the error state where only ROLLBACK is accepted.
func (s *Session) StatementError() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrSessionClosed
	}
	if s.state == SessionError {
		return ErrTransactionAborted
	}
	if s.state != SessionInTransaction {
		return ErrNoActiveTransaction
	}

	if s.iq != nil {
		_ = s.iq.Rollback()
	}
	if err := s.tl.Rollback(s.txID); err != nil {
		return err
	}
	s.state = SessionError
	return nil
}

// commitLocked commits the active transaction. Caller must hold s.mu.
func (s *Session) commitLocked() error {
	if s.state == SessionError {
		return ErrTransactionAborted
	}
	if s.state != SessionInTransaction {
		return ErrNoActiveTransaction
	}

	if s.iq != nil {
		if err := s.iq.Commit(s.txID); err != nil {
			return err
		}
	}
	if s.flusher != nil {
		if err := s.flusher.FlushIndexes(); err != nil {
			return err
		}
	}
	if err := s.tl.Commit(s.txID); err != nil {
		return err
	}
	s.state = SessionIdle
	return nil
}

// Commit commits the active transaction and returns to the idle state.
func (s *Session) Commit() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrSessionClosed
	}
	return s.commitLocked()
}

// Rollback rolls back the active transaction or clears the error state, returning to idle.
func (s *Session) Rollback() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrSessionClosed
	}

	if s.state == SessionError {
		if s.iq != nil {
			_ = s.iq.Rollback()
		}
		s.state = SessionIdle
		return nil
	}
	if s.state != SessionInTransaction {
		return ErrNoActiveTransaction
	}

	if s.iq != nil {
		_ = s.iq.Rollback()
	}
	if err := s.tl.Rollback(s.txID); err != nil {
		return err
	}
	s.state = SessionIdle
	return nil
}

// Close closes the session, performing an atomic implicit commit if a transaction is active (SPEC.md Section 5).
// Subsequent calls to Close are no-ops.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true

	if s.state == SessionInTransaction {
		return s.commitLocked()
	}
	return nil
}
