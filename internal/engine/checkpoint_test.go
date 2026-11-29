package engine

import (
	"path/filepath"
	"sync"
	"testing"
)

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

func TestDirtySourceRequiresWALRetention(t *testing.T) {
	s := &engineDirtySource{cat: nil, provider: nil}
	if s.RequiresWALRetention() {
		t.Fatal("retention required unexpectedly")
	}
}

func TestAsyncPassiveCheckpointConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "async_cp.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table items { id = int primary_key, v = int not_null }`); err != nil {
		_ = db.Close()
		t.Fatalf("create table: %v", err)
	}

	const workers = 4
	const perWorker = 400
	var writersWG sync.WaitGroup
	var readerWG sync.WaitGroup

	stopReads := make(chan struct{})
	readerWG.Go(func() {
		for {
			select {
			case <-stopReads:
				return
			default:
				rows, err := db.Query(ctx, `from items | aggregate { n = count }`)
				if err == nil {
					_ = rows.Close()
				}
			}
		}
	})

	writersWG.Add(workers)
	for w := range workers {
		go func(worker int) {
			defer writersWG.Done()
			for i := range perWorker {
				id := int64(worker*perWorker + i + 1)
				if _, err := db.Exec(ctx, `insert items [ { id = $1, v = $2 } ]`, id, id*10); err != nil {
					t.Errorf("insert %d: %v", id, err)
					return
				}
			}
		}(w)
	}
	writersWG.Wait()
	close(stopReads)
	readerWG.Wait()

	if db.checkpointer.CheckpointLSN() == 0 {
		// Wait briefly for the background worker to finish flushing if triggered near end.
		db.stopBackgroundCheckpointer()
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	tbl, err := reopened.provider.GetPhysical("items")
	if err != nil {
		t.Fatalf("GetPhysical: %v", err)
	}
	if got := tbl.RowCount(); got != workers*perWorker {
		t.Fatalf("reopened RowCount = %d, want %d", got, workers*perWorker)
	}
}
