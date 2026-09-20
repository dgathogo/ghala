package driver

import (
	"zenithdb/internal/engine"
)

// Tx implements driver.Tx.
type Tx struct {
	conn     *Conn
	engineTx *engine.Tx
}

// Commit commits the transaction.
func (tx *Tx) Commit() error {
	if tx.conn != nil {
		tx.conn.activeTx = nil
	}
	if tx.engineTx == nil {
		return ErrTxClosed
	}
	return tx.engineTx.Commit()
}

// Rollback rolls back the transaction and reverts in-memory mutations.
func (tx *Tx) Rollback() error {
	if tx.conn != nil {
		tx.conn.activeTx = nil
	}
	if tx.engineTx == nil {
		return ErrTxClosed
	}
	return tx.engineTx.Rollback()
}
