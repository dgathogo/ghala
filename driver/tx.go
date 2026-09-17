package driver

import (
	"sync"
)

// Tx implements driver.Tx.
type Tx struct {
	conn       *Conn
	txID       uint32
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

	if tx.conn != nil {
		tx.conn.activeTx = nil
		if tx.conn.db != nil && tx.conn.db.walWriter != nil {
			return tx.conn.db.walWriter.Commit(tx.txID)
		}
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

	for i := len(tx.onRollback) - 1; i >= 0; i-- {
		tx.onRollback[i]()
	}

	if tx.conn != nil {
		tx.conn.activeTx = nil
	}
	return nil
}
