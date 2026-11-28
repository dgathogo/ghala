package engine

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
		db.sweepOrphans()
		if db.walWriter != nil && db.checkpointer.CheckpointLSN() == db.walWriter.LSN() {
			_ = db.walWriter.Clear()
		}
	}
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
