package driver

import (
	"github.com/dgathogo/zenithdb/internal/engine"
)

// Tx implements driver.Tx.
type Tx struct {
	engineTx *engine.Tx
	session  *engine.Session
}

// Commit commits the transaction.
func (tx *Tx) Commit() error {
	if tx.engineTx == nil {
		return engine.ErrTxClosed
	}
	err := tx.engineTx.Commit()
	tx.session.EndTx()
	return err
}

// Rollback rolls back the transaction and reverts in-memory mutations.
func (tx *Tx) Rollback() error {
	if tx.engineTx == nil {
		return engine.ErrTxClosed
	}
	err := tx.engineTx.Rollback()
	tx.session.EndTx()
	return err
}
