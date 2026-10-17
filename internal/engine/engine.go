package engine

// maybeCheckpointSweep runs a possibly-forced checkpoint and, when one
// actually executed, reclaims orphaned pages. Sweeping only after a real
// checkpoint keeps the replay barrier (PageLSN stamp) consistent with the
// persisted CheckpointLSN.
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
