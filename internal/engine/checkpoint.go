package engine

import (
	"context"

	"ghala.dev/internal/exec"
)

// Checkpoint entry points. All three (passive sweep, admin forced checkpoint,
// shutdown checkpoint) share one guard: while a write transaction is open,
// checkpoints are skipped. With staged writes the open transaction's changes
// live in its workspace rather than in pool pages, so the skip is
// conservative rather than load-bearing — but it also keeps a checkpoint from
// racing the commit's apply burst, which mutates pages under the reader gate
// on the writer's own path.

// maybeCheckpointSweep runs a possibly-forced checkpoint and, when one
// actually executed, reclaims orphaned pages. Sweeping only after a real
// checkpoint keeps the replay barrier (PageLSN stamp) consistent with the
// persisted CheckpointLSN. The passive path is threshold-gated by the
// checkpointer; force=true bypasses the threshold but not the open-transaction
// guard.
func (db *Database) maybeCheckpointSweep(force bool) {
	if db.checkpointer == nil {
		return
	}
	if db.activeTxs.Load() > 0 || db.activeBackups.Load() > 0 {
		// An open transaction's changes are staged in its workspace, and an
		// active online backup requires the base file to stay frozen at the
		// backup snapshot LSN. Skip; the next sweep after they close runs.
		return
	}
	if ran, _ := db.checkpointer.MaybeCheckpoint(force); ran {
		snapLSN := db.checkpointer.CheckpointLSN()
		db.sweepOrphans()
		if db.walWriter != nil && db.activeTxs.Load() == 0 && db.activeBackups.Load() == 0 {
			_, _ = db.walWriter.ClearIfAt(snapLSN)
		}
	}
}

// triggerPassiveCheckpoint signals the background checkpoint worker when the
// WAL exceeds the passive flush threshold, returning immediately without blocking
// the writer or performing disk I/O.
func (db *Database) triggerPassiveCheckpoint() {
	if db.checkpointer == nil || db.bgCheckpointCh == nil || db.closing.Load() {
		return
	}
	if db.activeTxs.Load() > 0 || db.activeBackups.Load() > 0 {
		return
	}
	if !db.checkpointer.ShouldCheckpoint() {
		return
	}
	if db.pool != nil && db.pool.Capacity() > db.basePoolFrames {
		// An oversized working set grew the pool past its base frame budget;
		// checkpoint synchronously so excess frames shrink back before returning.
		db.runAsyncPassiveCheckpoint()
		return
	}
	select {
	case db.bgCheckpointCh <- struct{}{}:
	default:
	}
}

func (db *Database) stopBackgroundCheckpointer() {
	db.closing.Store(true)
	if db.bgCheckpointCancel != nil {
		db.bgCheckpointCancel()
	}
	if db.bgCheckpointStop == nil {
		return
	}
	db.bgCheckpointOnce.Do(func() {
		close(db.bgCheckpointStop)
	})
	<-db.bgCheckpointDone
}

func (db *Database) backgroundCheckpointLoop() {
	defer close(db.bgCheckpointDone)
	for {
		select {
		case <-db.bgCheckpointStop:
			return
		case <-db.bgCheckpointCh:
			if db.closing.Load() {
				return
			}
			db.runAsyncPassiveCheckpoint()
		}
	}
}

func (db *Database) acquireCheckpointSnapContext(ctx context.Context) (func(), bool, error) {
	if db.closing.Load() || db.activeTxs.Load() > 0 || db.activeBackups.Load() > 0 {
		return nil, false, nil
	}
	release, err := db.gate.acquireReadContext(ctx, db.busyTimeout)
	if err != nil {
		return nil, false, err
	}
	if db.closing.Load() || db.activeTxs.Load() > 0 || db.activeBackups.Load() > 0 {
		release()
		return nil, false, nil
	}
	return release, true, nil
}

func (db *Database) acquireCheckpointSnapPassive() (func(), bool) {
	ctx := db.bgCheckpointCtx
	if ctx == nil {
		ctx = context.Background()
	}
	rel, ok, _ := db.acquireCheckpointSnapContext(ctx)
	return rel, ok
}

func (db *Database) runAsyncPassiveCheckpoint() {
	if db.checkpointer == nil || db.closing.Load() {
		return
	}
	ran, snapLSN, _ := db.checkpointer.SnapshotAndFlush(false, db.acquireCheckpointSnapPassive)
	if !ran {
		return
	}
	if db.activeBackups.Load() == 0 && !db.closing.Load() {
		db.sweepOrphans()
	}
	if db.walWriter != nil && db.activeTxs.Load() == 0 && db.activeBackups.Load() == 0 && !db.closing.Load() {
		_, _ = db.walWriter.ClearIfAt(snapLSN)
	}
}

func (db *Database) runForcedCheckpoint() error {
	return db.runForcedCheckpointContext(context.Background())
}

func (db *Database) runForcedCheckpointContext(ctx context.Context) error {
	if err := exec.CheckContext(ctx); err != nil {
		return err
	}
	if db.IsClosed() {
		return ErrDatabaseClosed
	}
	if db.checkpointer == nil {
		return db.forcedCheckpoint()
	}
	var snapErr error
	ran, _, err := db.checkpointer.SnapshotAndFlush(true, func() (func(), bool) {
		rel, ok, serr := db.acquireCheckpointSnapContext(ctx)
		snapErr = serr
		return rel, ok
	})
	if err != nil {
		return err
	}
	if snapErr != nil {
		return snapErr
	}
	if ran && db.activeBackups.Load() == 0 && !db.closing.Load() {
		db.sweepOrphans()
	}
	return nil
}

// forcedCheckpoint runs a threshold-bypassing checkpoint with orphan
// reclamation, skipping silently while a write transaction is open. It backs
// the admin `checkpoint` command and the shutdown checkpoint; the returned
// error is the checkpoint's own failure (I/O, header persistence), not the
// skip. A database without a checkpointer falls back to syncing the WAL when
// one exists, and is otherwise a no-op.
func (db *Database) forcedCheckpoint() error {
	if db.checkpointer == nil {
		if db.walWriter != nil {
			return db.walWriter.Sync()
		}
		return nil
	}
	if db.activeTxs.Load() > 0 {
		// An open transaction's changes are staged in its workspace; the skip
		// also keeps a checkpoint from racing the commit's apply burst. Skip;
		// a later checkpoint after the transaction closes covers the durable
		// state.
		return nil
	}
	if _, err := db.checkpointer.MaybeCheckpoint(true); err != nil {
		return err
	}
	db.sweepOrphans()
	return nil
}
