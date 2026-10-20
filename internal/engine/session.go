package engine

import (
	"context"
	"database/sql/driver"
	"sync"

	"github.com/dgathogo/zenithdb/internal/table"
)

// Session represents a connection session bound to a Database instance.
type Session struct {
	mu       sync.Mutex
	db       *Database
	activeTx *Tx
	closed   bool
}

// NewSession creates a new session attached to the database.
func (db *Database) NewSession() *Session {
	db.Acquire()
	return &Session{
		db: db,
	}
}

// IsClosed reports whether the session is closed.
func (s *Session) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.db == nil || s.db.IsClosed()
}

// Close closes the session, rolling back any active transaction and releasing the database reference.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true

	if s.activeTx != nil {
		_ = s.activeTx.Rollback()
		s.activeTx = nil
	}

	if s.db != nil {
		return s.db.Release()
	}
	return nil
}

// Ping verifies the database connection is alive.
func (s *Session) Ping() error {
	if s.IsClosed() {
		return ErrDatabaseClosed
	}
	return nil
}

// BeginTx starts an explicit transaction on this session.
func (s *Session) BeginTx(ctx context.Context) (*Tx, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.db == nil || s.db.IsClosed() {
		return nil, ErrDatabaseClosed
	}

	tx, err := s.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}

	s.activeTx = tx
	return tx, nil
}

// Exec executes one or more statements within this session.
func (s *Session) Exec(ctx context.Context, query string, args []driver.NamedValue) (int64, error) {
	if s.IsClosed() {
		return 0, ErrDatabaseClosed
	}

	params := namedValuesToAny(args)

	s.mu.Lock()
	defer s.mu.Unlock()

	// A transaction that has already ended must not silently execute further
	// statements inside itself: its WAL frames would never be committed. The
	// session heals back to autocommit instead, mirroring database/sql where
	// the connection remains usable after a transaction ends.
	if s.activeTx != nil && s.activeTx.IsClosed() {
		s.activeTx = nil
	}

	affected, err := s.db.ExecStatements(ctx, &s.activeTx, query, params)
	if err != nil {
		return 0, err
	}

	return affected, nil
}

// Query executes a PRQL query pipeline within this session and returns driver.Rows.
// A query inside the session's own write transaction reads through the
// transaction's staged provider (read-your-own-writes) and is bound to the
// transaction: the rows die when the transaction ends or a new statement
// runs. Staging never mutates committed pages, so the query needs no gate.
// Any other query takes the shared read gate for the lifetime of the row
// stream.
func (s *Session) Query(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Rows, error) {
	if s.IsClosed() {
		return nil, ErrDatabaseClosed
	}

	params := namedValuesToAny(args)

	s.mu.Lock()
	if s.activeTx != nil && s.activeTx.IsClosed() {
		s.activeTx = nil
	}
	activeTx := s.activeTx
	s.mu.Unlock()

	var provider table.Provider = s.db.provider
	if activeTx != nil {
		provider = activeTx.stagedProvider()
	}

	plan, err := s.db.query(ctx, query, params, provider, activeTx == nil)
	if err != nil {
		return nil, err
	}

	if activeTx != nil {
		plan = activeTx.bindPlan(plan)
	}

	return NewRowsWithContext(ctx, plan), nil
}

// endTx clears the session's transaction reference once the transaction has
// ended, returning the session to autocommit. Safe to call after every
// Commit/Rollback; it is a no-op when no transaction is active.
func (s *Session) EndTx() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeTx != nil && s.activeTx.IsClosed() {
		s.activeTx = nil
	}
}

func namedValuesToAny(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = arg.Value
	}
	return out
}
