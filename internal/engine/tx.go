package engine

import (
	"context"
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// commitWAL is the transaction commit entry point. A package-level variable
// so tests can inject commit failures.
var commitWAL = func(w *wal.Writer, txID uint32) error {
	return w.Commit(txID)
}

// Tx represents an active engine transaction.
type Tx struct {
	mu   sync.Mutex
	db   *Database
	txID uint32

	// done is closed exactly once when the transaction ends (commit or
	// rollback). Read streams bound to the transaction watch it to fail fast
	// instead of streaming past the transaction's end.
	done chan struct{}

	// plansMu guards openPlans. It is a leaf lock: never held while acquiring
	// another lock.
	plansMu   sync.Mutex
	openPlans map[*txBoundPlan]struct{}

	// holdsGate records that this transaction owns the database's exclusive
	// write gate, acquired at BeginTx and released at Commit/Rollback.
	holdsGate bool

	// pinned counts the pins this transaction holds on buffer-pool frames for
	// pages its statements touched. Pinned frames cannot be evicted, so
	// uncommitted rows cannot reach the base file before the commit mark is
	// durable. Guarded by mu: every accessor runs inside Exec, Commit, or
	// Rollback, which hold it.
	pinned map[page.ID]int

	onRollback []func()
	onCommit   []func()
	closed     bool
}

// TxID returns the transaction ID.
func (tx *Tx) TxID() uint32 {
	return tx.txID
}

// IsClosed reports whether the transaction has ended (committed or rolled
// back). It is safe to call from any goroutine.
func (tx *Tx) IsClosed() bool {
	if tx == nil {
		return true
	}
	select {
	case <-tx.done:
		return true
	default:
		return false
	}
}

// pinPages pins every named page in the buffer pool for the remainder of the
// transaction. A failed pin means the page is not resident; a non-resident
// page cannot be evicted or written back, so skipping it keeps the invariant
// (uncommitted data never reaches storage) while avoiding a spurious error.
// The caller must hold tx.mu.
func (tx *Tx) pinPages(ids []page.ID) {
	if tx.db.pool == nil {
		return
	}
	if tx.pinned == nil {
		tx.pinned = make(map[page.ID]int)
	}
	for _, id := range ids {
		if tx.pinned[id] > 0 {
			continue // one pin per page keeps it resident for the transaction
		}
		if _, err := tx.db.pool.FetchPage(id); err != nil {
			continue
		}
		tx.pinned[id] = 1
	}
}

// unpinPages releases every pin the transaction holds. The caller must hold
// tx.mu.
func (tx *Tx) unpinPages() {
	if tx.db.pool == nil || len(tx.pinned) == 0 {
		tx.pinned = nil
		return
	}
	for id := range tx.pinned {
		_ = tx.db.pool.UnpinPage(id, false)
	}
	tx.pinned = nil
}

// Commit commits the transaction and persists changes to WAL. If the commit
// mark cannot be made durable, the transaction ends as a rollback: the error
// is returned, the write gate and page pins are released, the transaction's
// in-memory mutations are undone, and further use reports ErrTxClosed. If the
// commit mark nonetheless reached the log, recovery replays the transaction's
// frames — the commit mark, not the abort mark, decides durability.
func (tx *Tx) Commit() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}

	if tx.db.walWriter != nil {
		if err := commitWAL(tx.db.walWriter, tx.txID); err != nil {
			// The commit mark is not durably written, so the transaction cannot
			// complete. End it as a rollback rather than leaving the gate held
			// and the transaction unclosable: when Commit returns, the
			// transaction is always ended.
			tx.rollbackLocked()
			return err
		}
	}
	tx.closed = true

	// The transaction has ended: its open read streams die here, before any
	// hook runs, so their table read locks cannot deadlock the hooks.
	close(tx.done)
	tx.invalidatePlans()

	// Post-commit hooks run only after the commit mark is durable. A crash
	// between the mark and the hooks is safe: recovery replays the committed
	// frames and re-derives any state the hooks would have recorded.
	for _, v := range tx.onCommit {
		v()
	}
	tx.onCommit = nil
	tx.onRollback = nil

	// The commit mark is durable, so the touched pages' WAL frames are covered
	// and the pool may flush or evict them again.
	tx.unpinPages()
	tx.db.activeTxs.Add(-1)
	tx.db.metrics.DecActiveTx()
	if tx.holdsGate {
		tx.db.gate.mu.Unlock()
		tx.holdsGate = false
	}
	return nil
}

// Rollback rolls back the transaction, executing registered compensation hooks in reverse.
func (tx *Tx) Rollback() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	tx.rollbackLocked()
	return nil
}

// rollbackLocked finalizes the transaction as a rollback: abort mark, undo
// hooks in reverse, pin release, transaction accounting, and gate release.
// The caller holds tx.mu.
func (tx *Tx) rollbackLocked() {
	tx.closed = true

	if tx.db.walWriter != nil {
		_ = tx.db.walWriter.Abort(tx.txID)
	}

	// The undo hooks take table write locks; the open read streams' locks must
	// be released before they run, or the rollback deadlocks against itself.
	close(tx.done)
	tx.invalidatePlans()

	for _, v := range slices.Backward(tx.onRollback) {
		v()
	}
	tx.onRollback = nil

	tx.unpinPages()
	tx.db.activeTxs.Add(-1)
	tx.db.metrics.DecActiveTx()
	if tx.holdsGate {
		tx.db.gate.mu.Unlock()
		tx.holdsGate = false
	}
}

// BeginTx creates a new transaction session in the engine. The transaction
// holds the database's exclusive write gate until Commit or Rollback, so at
// most one write transaction is active at a time; a caller whose wait exceeds
// the busy timeout receives ErrDatabaseBusy.
func (db *Database) BeginTx(ctx context.Context) (*Tx, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}

	release, err := db.gate.acquireWrite(db.busyTimeout)
	if err != nil {
		return nil, err
	}
	_ = release // gate ownership transfers to the new transaction

	txID := db.nextTxID.Add(1)
	return db.beginTxWithID(txID), nil
}

// beginTxWithID constructs a transaction. The caller must already hold the
// exclusive write gate (BeginTx and the admin begin statement acquire it);
// the transaction records gate ownership and releases it at Commit/Rollback.
func (db *Database) beginTxWithID(txID uint32) *Tx {
	tx := &Tx{
		db:        db,
		txID:      txID,
		holdsGate: true,
		done:      make(chan struct{}),
	}
	db.activeTxs.Add(1)
	db.metrics.IncActiveTx()
	return tx
}

// Exec executes a mutation query inside this transaction. tx.mu is not held
// across statement execution: the database gate and db.mu serialize the
// statements physically, and the transaction's ended state is observable
// lock-free through done. A transaction is used by one goroutine at a time,
// as in database/sql.
func (tx *Tx) Exec(ctx context.Context, query string, params ...any) (int64, error) {
	if tx.IsClosed() {
		// The transaction ended (its own DDL's implicit commit, or an explicit
		// Commit/Rollback): heal to autocommit rather than fail, matching the
		// session behavior. Statements must never run inside a dead
		// transaction, whose frames would never be committed.
		var nilTx *Tx
		return tx.db.ExecStatements(ctx, &nilTx, query, params)
	}
	current := tx
	return tx.db.ExecStatements(ctx, &current, query, params)
}
