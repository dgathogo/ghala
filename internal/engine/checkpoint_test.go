package engine

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/epoch"
)

func newTestReclaimer(t *testing.T) *epoch.Reclaimer {
	t.Helper()
	return epoch.NewReclaimer(8)
}

// Contract tests for the forced-checkpoint entry points:
//
//   - A forced checkpoint (admin `checkpoint` command, shutdown checkpoint)
//     shares one code path with the passive sweep's durability guard: while a
//     write transaction is open it is skipped silently (no error), because a
//     checkpoint copies live pool images and would persist uncommitted rows.
//   - After the transaction's commit mark is durable, a forced checkpoint
//     persists the committed rows to the base file and reclaims orphaned pages.
//   - A database without a checkpointer (:memory:) treats a forced checkpoint
//     as a no-op success.
//
// The reader-retention hook is also pinned here: with no active reader epochs
// the checkpointer is free to checkpoint; with an active reader epoch it must
// defer. (In the current architecture readers read pinned pool pages, so the
// hook is a deferral mechanism, not a correctness requirement.)

func TestForcedCheckpointSkipsWhileTxOpen(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	tbl, err := db.provider.GetPhysical("t")
	if err != nil {
		t.Fatalf("table missing: %v", err)
	}
	rootID := tbl.RootPageID()
	before := rootPageImage(t, dbPath, rootID)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forcedCheckpoint during open tx: %v", err)
	}
	if after := rootPageImage(t, dbPath, rootID); !sameImage(before, after) {
		t.Fatal("uncommitted row reached the base file via a forced checkpoint")
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestForcedCheckpointPersistsAfterCommit(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	tbl, err := db.provider.GetPhysical("t")
	if err != nil {
		t.Fatalf("table missing: %v", err)
	}
	rootID := tbl.RootPageID()
	before := rootPageImage(t, dbPath, rootID)

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forcedCheckpoint: %v", err)
	}
	if after := rootPageImage(t, dbPath, rootID); sameImage(before, after) {
		t.Fatal("committed row never reached the base file via forced checkpoint")
	}
}

func TestForcedCheckpointNoopWithoutCheckpointer(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open :memory: failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	if db.checkpointer != nil {
		t.Fatal(":memory: database unexpectedly has a checkpointer")
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forcedCheckpoint without checkpointer = %v, want nil", err)
	}
}

func TestDirtySourceRetentionFollowsReaderEpochs(t *testing.T) {
	s := &engineDirtySource{cat: nil, reclaimer: nil, provider: nil}
	if s.RequiresWALRetention() {
		t.Fatal("retention required without a reclaimer")
	}

	r := newTestReclaimer(t)
	s.reclaimer = r
	if s.RequiresWALRetention() {
		t.Fatal("retention required with no active reader epochs")
	}

	readerID, _ := r.Enter()
	r.Advance()
	if !s.RequiresWALRetention() {
		t.Fatal("retention not required while a reader epoch is active")
	}

	r.Exit(readerID)
	if s.RequiresWALRetention() {
		t.Fatal("retention still required after the reader epoch exited")
	}
}
