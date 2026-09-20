package driver

import (
	"slices"
	"sync"

	"zenithdb/internal/txn"
)

// Tx implements driver.Tx.
type Tx struct {
	conn       *Conn
	txID       uint32
	session    *txn.Session
	mu         sync.Mutex
	closed     bool
	onRollback []func()
}

// Commit commits the transaction.
func (tx *Tx) Commit() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	tx.closed = true

	if tx.session != nil {
		_ = tx.session.Commit()
	} else if tx.conn != nil && tx.conn.db != nil && tx.conn.db.walWriter != nil {
		_ = tx.conn.db.walWriter.Commit(tx.txID)
	}

	if tx.conn != nil {
		tx.conn.activeTx = nil
	}
	return nil
}

// Rollback rolls back the transaction and reverts in-memory mutations.
func (tx *Tx) Rollback() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	tx.closed = true

	if tx.session != nil {
		_ = tx.session.Rollback()
	}

	for _, v := range slices.Backward(tx.onRollback) {
		v()
	}

	if tx.conn != nil {
		tx.conn.activeTx = nil
	}
	return nil
}
