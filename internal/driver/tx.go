package driver

import (
	"github.com/dgathogo/zenithdb/internal/engine"
)

// Tx implements driver.Tx.
type Tx struct {
	engineTx *engine.Tx
}

// Commit commits the transaction.
func (tx *Tx) Commit() error {
	if tx.engineTx == nil {
		return engine.ErrTxClosed
	}
	return tx.engineTx.Commit()
}

// Rollback rolls back the transaction and reverts in-memory mutations.
func (tx *Tx) Rollback() error {
	if tx.engineTx == nil {
		return engine.ErrTxClosed
	}
	return tx.engineTx.Rollback()
}
