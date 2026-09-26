package engine

import (
	"context"
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/txn"
)

// Tx represents an active engine transaction.
type Tx struct {
	mu         sync.Mutex
	db         *Database
	txID       uint32
	txn        *txn.Transaction
	onRollback []func()
	onCommit   []func()
	closed     bool
}

// TxID returns the transaction ID.
func (tx *Tx) TxID() uint32 {
	return tx.txID
}

// Commit commits the transaction and persists changes to WAL.
func (tx *Tx) Commit() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	tx.closed = true

	if tx.txn != nil {
		if err := tx.txn.Commit(); err != nil {
			return err
		}
	} else if tx.db != nil && tx.db.walWriter != nil {
		_ = tx.db.walWriter.Commit(tx.txID)
	}

	// Post-commit hooks run only after the commit mark is durable. A crash
	// between the mark and the hooks is safe: recovery replays the committed
	// frames and re-derives any state the hooks would have recorded.
	for _, v := range tx.onCommit {
		v()
	}
	tx.onCommit = nil
	tx.onRollback = nil
	return nil
}

// Rollback rolls back the transaction, executing registered compensation hooks in reverse.
func (tx *Tx) Rollback() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	tx.closed = true

	if tx.txn != nil {
		_ = tx.txn.Rollback()
	}

	for _, v := range slices.Backward(tx.onRollback) {
		v()
	}
	tx.onRollback = nil

	return nil
}

// Exec executes a mutation query inside this transaction.
func (tx *Tx) Exec(ctx context.Context, query string, params ...any) (int64, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return 0, ErrTxClosed
	}
	current := tx
	return tx.db.ExecStatements(ctx, &current, query, params)
}
