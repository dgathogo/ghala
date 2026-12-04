package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/table"
	"ghala.dev/internal/wal"
)

// writeCommitMark writes a transaction's commit mark and returns its LSN. It is
// a package-level variable so tests can inject mark-write failures. The barrier
// that makes the mark durable is applied separately, so concurrent commits can
// batch it (see commitGroup).
var writeCommitMark = func(w *wal.Writer, txID uint32) (uint64, error) {
	return w.WriteCommitMark(txID)
}

// commitWAL writes a commit mark and applies the configured barrier in one step.
// It is the DDL commit entry point: DDL is rare and not batched, so it commits
// synchronously rather than through the commit group. A package-level variable
// so tests can inject DDL commit failures.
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

	// holdsWriter records that this transaction owns the database's
	// writer-serialization mutex, acquired at BeginTx and released at
	// Commit/Rollback. The mutex preserves single-writer staging: while it is
	// held, committed state is frozen, so the workspace's constraint checks
	// remain valid until the commit apply.
	holdsWriter bool

	// ws stages the transaction's uncommitted row changes. Statements stage
	// into it; Commit applies it to the committed tables under the reader
	// gate, and Rollback discards it.
	ws         *table.Workspace
	stagedProv table.Provider

	onRollback      []func()
	onCommit        []func()
	closed          bool
	autoCommitted   bool
	readOnly        bool
	apiOpened       bool
	releaseReadGate func()

	// savepoints is the stack of named savepoints created by `savepoint <name>`
	// in this transaction. Each captures the workspace's staged state so
	// `rollback to <name>` can unwind to it. Guarded by mu.
	savepoints []namedSavepoint
}

// namedSavepoint is a named snapshot of the transaction's staged workspace.
type namedSavepoint struct {
	name string
	sp   table.WorkspaceSavepoint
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

// Savepoint records a named savepoint capturing the transaction's staged state.
// Reusing an active name is rejected.
func (tx *Tx) Savepoint(name string) error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.closed {
		return ErrTxClosed
	}
	if tx.readOnly {
		return ErrReadOnly
	}
	for _, s := range tx.savepoints {
		if s.name == name {
			return ErrSavepointExists
		}
	}
	tx.savepoints = append(tx.savepoints, namedSavepoint{name: name, sp: tx.ws.Savepoint()})
	return nil
}

// RollbackTo unwinds the transaction's staged changes to a named savepoint and
// discards every savepoint created after it. The named savepoint itself stays
// valid, so it can be rolled back to again.
func (tx *Tx) RollbackTo(name string) error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.closed {
		return ErrTxClosed
	}
	if tx.readOnly {
		return ErrReadOnly
	}
	idx := -1
	for i, v := range slices.Backward(tx.savepoints) {
		if v.name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrSavepointNotFound
	}
	tx.ws.RollbackTo(tx.savepoints[idx].sp)
	tx.savepoints = tx.savepoints[:idx+1]
	return nil
}

// stagedProvider returns the table provider whose views overlay this
// transaction's staged state: the writer's statements and queries read and
// write through it, while every other reader sees committed state only.
func (tx *Tx) stagedProvider() table.Provider {
	if tx.readOnly {
		return tx.db.provider
	}
	if tx.stagedProv != nil {
		return tx.stagedProv
	}
	return table.StagedProvider(tx.db.provider, tx.ws)
}

// commitApply applies the staged workspace, frames the touched pages, and
// writes the commit mark. It returns the mark's LSN and whether any page was
// framed; the caller applies the durability barrier after releasing the writer
// lock. The reader gate is held for the apply burst only; the
// writer-serialization mutex is already held for the transaction's duration.
//
// If any step fails, the already-applied pages are reverted from the undo
// entries the apply produced, and the error is returned: the caller ends the
// transaction as a rollback. A crash mid-apply loses nothing — the framed
// pages carry no commit mark, so recovery ignores them, and the durable-LSN
// tripwire keeps them out of the base file.
func (tx *Tx) commitApply() (uint64, bool, error) {
	if tx.ws.Empty() {
		return 0, false, nil
	}
	release, err := tx.db.gate.acquireWrite(tx.db.busyTimeout)
	if err != nil {
		return 0, false, err
	}
	defer release()

	db := tx.db
	var (
		applied []table.AppliedTable
		framed  bool
		lsn     uint64
	)
	db.mu.Lock()
	applied, err = tx.ws.Apply()
	if err != nil {
		rerr := revertApplied(db, applied)
		db.mu.Unlock()
		return 0, false, errors.Join(err, rerr)
	}
	if db.walWriter != nil {
		framed, err = frameApplied(db.walWriter, tx.txID, applied)
		if err != nil {
			rerr := revertApplied(db, applied)
			db.mu.Unlock()
			return 0, false, errors.Join(err, rerr)
		}
		if framed {
			// A mark-write failure reverts the applied pages: the workspace is being
			// discarded either way, and the pages must match the committed state the
			// surviving transaction history describes.
			lsn, err = writeCommitMark(db.walWriter, tx.txID)
			if err != nil {
				rerr := revertApplied(db, applied)
				db.mu.Unlock()
				return 0, false, errors.Join(err, rerr)
			}
		}
	}
	reclaimCommittedOverflow(db, applied)
	db.mu.Unlock()
	// A transaction that framed no page changed nothing (an empty workspace, or
	// an apply whose mutations were all no-ops): there is no page image for a
	// commit mark to make durable, so skip the mark and its barrier. This
	// matches SQLite's no-op detection and keeps an idempotent upsert from
	// paying a write.
	if db.walWriter == nil || !framed {
		return 0, false, nil
	}
	return lsn, true, nil
}

func reclaimCommittedOverflow(db *Database, applied []table.AppliedTable) {
	for _, at := range applied {
		if len(at.OrphanedOverflow) == 0 {
			continue
		}
		if tbl, ok := at.View.(*table.Table); ok {
			tbl.RemoveOverflowPageIDs(at.OrphanedOverflow)
		} else if tbl, err := db.provider.GetPhysical(at.Name); err == nil {
			tbl.RemoveOverflowPageIDs(at.OrphanedOverflow)
		}
		db.orphans.Orphan(at.OrphanedOverflow...)
	}
}

// revertApplied replays the undo entries a failed apply produced, in reverse,
// and rebuilds the affected tables' index trees: restoring payloads in place
// is not enough, because deletes and updates moved tree keys while applying.
// Any failure during revert is returned so it is not swallowed silently.
//
// Note on page LSNs: pages framed before a failure retain their stamped frame
// LSNs while their payloads are restored by UndoRows. In the single-writer
// model, any frames written for this uncommitted tx have LSNs strictly greater
// than the last durable commit mark; on recovery or restart, uncommitted
// frames are dropped, and subsequent transactions will overwrite and restamp
// the pages before any checkpoint flushes them.
func revertApplied(db *Database, applied []table.AppliedTable) error {
	var errs []error
	for _, at := range slices.Backward(applied) {
		if len(at.Undo) == 0 {
			continue
		}
		if err := at.View.UndoRows(at.Undo); err != nil {
			db.metrics.RecordError()
			errs = append(errs, fmt.Errorf("revert table %q undo: %w", at.Name, err))
		}
		phys, err := db.provider.GetPhysical(at.Name)
		if err != nil {
			db.metrics.RecordError()
			errs = append(errs, fmt.Errorf("revert table %q physical: %w", at.Name, err))
			continue
		}
		if err := phys.RebuildIndexes(db.cat); err != nil {
			db.metrics.RecordError()
			errs = append(errs, fmt.Errorf("revert table %q rebuild indexes: %w", at.Name, err))
		}
	}
	return errors.Join(errs...)
}

const (
	stackWALPages       = 16
	defaultWALSlabPages = 16
	maxPooledWALSlab    = 64 * page.PageSize
)

var walSlabPool = sync.Pool{
	New: func() any {
		b := make([]byte, defaultWALSlabPages*page.PageSize)
		return &b
	},
}

func acquireWALSlab(need int) ([]byte, *[]byte) {
	slabPtr := walSlabPool.Get().(*[]byte)
	if cap(*slabPtr) >= need {
		return (*slabPtr)[:need], slabPtr
	}
	walSlabPool.Put(slabPtr)
	big := make([]byte, need)
	if cap(big) <= maxPooledWALSlab {
		return big, &big
	}
	return big, nil
}

func releaseWALSlab(slabPtr *[]byte) {
	if slabPtr != nil {
		walSlabPool.Put(slabPtr)
	}
}

// frameApplied collects all dirty heap and index pages touched by applied,
// writes them to the WAL in one batched append, and stamps every page header
// with its assigned frame LSN. Returning false means no page changed.
func frameApplied(w *wal.Writer, txID uint32, applied []table.AppliedTable) (bool, error) {
	type walTarget struct {
		view   table.View
		tree   *index.Tree
		pageID page.ID
	}

	totalHeap := 0
	totalIdx := 0
	for _, at := range applied {
		totalHeap += len(at.Touched)
		for _, idx := range at.View.Indexes() {
			if tree := at.View.IndexTree(idx.Name); tree != nil {
				totalIdx += len(tree.DirtyPageIDs())
			}
		}
	}
	if totalHeap == 0 && totalIdx == 0 {
		return false, nil
	}

	totalPages := totalHeap + totalIdx
	var (
		stackEntries [stackWALPages]wal.PageWriteEntry
		stackTargets [stackWALPages]walTarget
		stackTrees   [stackWALPages]*index.Tree
	)
	entries := stackEntries[:0]
	targets := stackTargets[:0]
	dirtyTrees := stackTrees[:0]
	if totalPages > stackWALPages {
		entries = make([]wal.PageWriteEntry, 0, totalPages)
		targets = make([]walTarget, 0, totalPages)
	}

	slab, pooledSlab := acquireWALSlab(totalPages * page.PageSize)
	defer releaseWALSlab(pooledSlab)
	slabOff := 0

	for _, at := range applied {
		for _, id := range at.Touched {
			buf := slab[slabOff : slabOff+page.PageSize : slabOff+page.PageSize]
			slabOff += page.PageSize
			img, err := table.CopyPageImage(at.View, id, buf)
			if err != nil {
				return false, err
			}
			entries = append(entries, wal.PageWriteEntry{PageID: id, Image: img})
			targets = append(targets, walTarget{view: at.View, pageID: id})
		}
		for _, idx := range at.View.Indexes() {
			tree := at.View.IndexTree(idx.Name)
			if tree == nil {
				continue
			}
			dirty := tree.DirtyPageIDs()
			if len(dirty) == 0 {
				continue
			}
			anyTreePage := false
			for _, pid := range dirty {
				buf := slab[slabOff : slabOff+page.PageSize : slabOff+page.PageSize]
				slabOff += page.PageSize
				if !tree.PageImage(pid, buf) {
					continue
				}
				entries = append(entries, wal.PageWriteEntry{PageID: page.ID(pid), Image: buf})
				targets = append(targets, walTarget{tree: tree, pageID: page.ID(pid)})
				anyTreePage = true
			}
			if anyTreePage {
				dirtyTrees = append(dirtyTrees, tree)
			}
		}
	}
	if len(entries) == 0 {
		return false, nil
	}

	firstLSN, err := w.AppendPageWriteBatch(txID, entries)
	if err != nil {
		return false, err
	}
	for i, tgt := range targets {
		lsn := firstLSN + uint64(i)
		if tgt.tree != nil {
			tgt.tree.SetPageLSN(uint32(tgt.pageID), lsn)
		} else if err := tgt.view.SetPageLSN(tgt.pageID, lsn); err != nil {
			return true, err
		}
	}
	for _, tree := range dirtyTrees {
		tree.ClearDirty()
	}
	return true, nil
}

// Commit commits the transaction: the staged workspace is applied to the
// committed tables under the reader gate, the touched pages are framed, and the
// commit mark is written. The writer lock is then released and the durability
// barrier applied, batched with concurrent commits. A failure before the mark
// is written ends the transaction as a rollback — the applied pages are
// reverted, the staged work is discarded, the writer slot is released, and
// further use reports ErrTxClosed. A barrier failure is reported after the lock
// is released, so the transaction stays applied: its mark is written, so
// recovery would replay it. If the commit mark reached the log, recovery
// replays the transaction's frames — the commit mark, not the abort mark,
// decides durability.
func (tx *Tx) Commit() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	if tx.readOnly {
		return tx.finishReadOnlyLocked()
	}

	// The transaction's open read streams die here, BEFORE the apply burst:
	// their cursors hold table read locks for their scan lifetime, and the
	// apply takes table write locks, so an open stream would deadlock the
	// commit against itself. The done channel stays open until the outcome is
	// decided — rollbackLocked closes it on the failure path.
	tx.invalidatePlans()

	markLSN, framed, err := tx.commitApply()
	if err != nil {
		// The commit did not complete, so the transaction cannot survive:
		// end it as a rollback rather than leaving the writer slot held and
		// the transaction unclosable. When Commit returns, the transaction is
		// always ended.
		tx.rollbackLocked()
		return err
	}
	tx.closed = true
	close(tx.done)

	tx.db.activeTxs.Add(-1)
	tx.db.metrics.DecActiveTx()

	// Release the writer lock before notifying the background checkpointer or
	// waiting on the WAL barrier so commits never stall on checkpoint I/O.
	tx.releaseWriterLocked()
	tx.db.triggerPassiveCheckpoint()

	if framed && tx.db.commitBarrierEnabled() {
		if err := tx.db.commitGroup.waitDurable(tx.db.walWriter, markLSN); err != nil {
			tx.onCommit = nil
			tx.onRollback = nil
			return err
		}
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

// commitForDDL implicitly commits the transaction before a DDL statement and
// marks it auto-committed so subsequent Exec calls on the handle heal to
// autocommit (matching session semantics), whereas explicit Commit/Rollback
// returns ErrTxClosed on further Exec calls.
func (tx *Tx) commitForDDL() error {
	if err := tx.Commit(); err != nil {
		return err
	}
	tx.mu.Lock()
	tx.autoCommitted = true
	tx.mu.Unlock()
	return nil
}

// Rollback rolls back the transaction, discarding the staged workspace and
// executing registered compensation hooks in reverse.
func (tx *Tx) Rollback() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()

	if tx.closed {
		return ErrTxClosed
	}
	if tx.readOnly {
		return tx.finishReadOnlyLocked()
	}
	tx.rollbackLocked()
	return nil
}

// finishReadOnlyLocked ends a read-only transaction, invalidating open read
// streams before releasing the shared read gate. The caller holds tx.mu.
func (tx *Tx) finishReadOnlyLocked() error {
	tx.closed = true
	close(tx.done)
	tx.invalidatePlans()
	tx.db.metrics.DecActiveTx()
	if tx.releaseReadGate != nil {
		tx.releaseReadGate()
		tx.releaseReadGate = nil
	}
	return nil
}

// rollbackLocked finalizes the transaction as a rollback: abort mark,
// workspace discard, compensation hooks in reverse, transaction accounting,
// and writer-slot release. The caller holds tx.mu.
func (tx *Tx) rollbackLocked() {
	tx.closed = true

	if tx.db.walWriter != nil {
		_ = tx.db.walWriter.Abort(tx.txID)
	}

	// The hooks may take table write locks; the open read streams' locks must
	// be released before they run, or the rollback deadlocks against itself.
	close(tx.done)
	tx.invalidatePlans()

	for _, v := range slices.Backward(tx.onRollback) {
		v()
	}
	tx.onRollback = nil

	// Discard the staged workspace: uncommitted changes never touched
	// committed pages, so there is nothing to undo.
	tx.ws.Reset()
	tx.savepoints = nil

	tx.db.activeTxs.Add(-1)
	tx.db.metrics.DecActiveTx()
	tx.releaseWriterLocked()
}

// releaseWriterLocked releases the writer-serialization mutex if this
// transaction holds it. The caller holds tx.mu.
func (tx *Tx) releaseWriterLocked() {
	if tx.holdsWriter {
		tx.db.writerMu.unlock()
		tx.holdsWriter = false
	}
}

// BeginTx creates a new transaction session in the engine. The transaction
// holds the database's writer-serialization mutex until Commit or Rollback,
// so at most one write transaction is active at a time and committed state is
// frozen while it stages; a caller whose wait exceeds the busy timeout
// receives ErrDatabaseBusy. Readers are not blocked by the transaction — they
// wait only for a commit's apply burst.
func (db *Database) BeginTx(ctx context.Context) (*Tx, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if db.readOnly {
		return nil, ErrReadOnly
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}

	release, err := db.acquireWriterContext(ctx)
	if err != nil {
		return nil, err
	}
	_ = release // writer-slot ownership transfers to the new transaction

	txID := db.nextTxID.Add(1)
	tx := db.beginTxWithID(txID)
	tx.apiOpened = true
	return tx, nil
}

// BeginReadOnlyTx starts a read-only transaction holding the shared read gate
// for its lifetime (no writer mutex). Concurrent read-only transactions run in
// parallel and see a consistent serializable snapshot; writers may continue to
// stage concurrently and wait only at commit apply.
func (db *Database) BeginReadOnlyTx(ctx context.Context) (*Tx, error) {
	return db.beginReadOnlyTx(ctx, true)
}

func (db *Database) beginReadOnlyTx(ctx context.Context, apiOpened bool) (*Tx, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}

	releaseGate, err := db.gate.acquireReadContext(ctx, db.busyTimeout)
	if err != nil {
		return nil, err
	}
	if db.IsClosed() {
		releaseGate()
		return nil, ErrDatabaseClosed
	}

	tx := &Tx{
		db:              db,
		txID:            db.nextTxID.Add(1),
		readOnly:        true,
		apiOpened:       apiOpened,
		releaseReadGate: releaseGate,
		done:            make(chan struct{}),
	}
	db.metrics.IncActiveTx()
	return tx, nil
}

// beginTxWithID constructs a transaction. The caller must already hold the
// writer-serialization mutex (BeginTx and the admin begin statement acquire
// it); the transaction records ownership and releases it at Commit/Rollback.
func (db *Database) beginTxWithID(txID uint32) *Tx {
	ws := table.NewWorkspaceWithLimit(db.cat, db.stagedRowLimit)
	tx := &Tx{
		db:          db,
		txID:        txID,
		holdsWriter: true,
		done:        make(chan struct{}),
		ws:          ws,
		stagedProv:  table.StagedProvider(db.provider, ws),
	}
	db.activeTxs.Add(1)
	db.metrics.IncActiveTx()
	return tx
}

// Exec executes a mutation query inside this transaction. tx.mu is not held
// across statement execution: the writer-serialization mutex and db.mu
// serialize the statements physically, and the transaction's ended state is
// observable lock-free through done. A transaction is used by one goroutine
// at a time, as in database/sql.
func (tx *Tx) Exec(ctx context.Context, query string, params ...any) (int64, error) {
	if tx.IsClosed() {
		tx.mu.Lock()
		autoCommitted := tx.autoCommitted
		tx.mu.Unlock()
		if !autoCommitted {
			return 0, ErrTxClosed
		}
		var nilTx *Tx
		affected, _, err := tx.db.ExecStatements(ctx, &nilTx, query, params)
		return affected, err
	}
	current := tx
	affected, _, err := tx.db.execStatements(ctx, &current, query, params, tx.readOnly || tx.db.readOnly)
	return affected, err
}
