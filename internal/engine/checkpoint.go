package engine

// Checkpoint entry points. All three (passive sweep, admin forced checkpoint,
// shutdown checkpoint) share one durability guard: while a write transaction
// is open, checkpoints are skipped, because a checkpoint copies live pool
// images and would persist the transaction's uncommitted rows. The
// transaction's touched pages also stay pinned in the buffer pool until its
// commit mark is durable, so neither eviction nor flushing can leak them.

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
	if db.activeTxs.Load() > 0 {
		// An open transaction's pages hold uncommitted rows; a checkpoint
		// copies live pool images and would persist them. Skip; the next
		// sweep after the transaction closes runs instead.
		return
	}
	if ran, _ := db.checkpointer.MaybeCheckpoint(force); ran {
		db.sweepOrphans()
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
		// An open transaction's pages hold uncommitted rows; a checkpoint
		// would persist them. Skip; a later checkpoint after the transaction
		// closes covers the durable state.
		return nil
	}
	if _, err := db.checkpointer.MaybeCheckpoint(true); err != nil {
		return err
	}
	db.sweepOrphans()
	return nil
}
