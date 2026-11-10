package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// withoutSync disables file fsync for the duration of a test. Use it only in
// tests that do not exercise durability, so their file I/O is not fsync-bound.
// Durability tests must NOT use it.
func withoutSync(t *testing.T) {
	t.Helper()
	orig := storage.SyncFile
	storage.SyncFile = func(*os.File) error { return nil }
	t.Cleanup(func() { storage.SyncFile = orig })
}

// TestCommitFsyncsWAL pins the durability guarantee for the power-loss mode:
// committing a transaction fsyncs the WAL, so a committed transaction cannot be
// lost on power failure even though its commit mark was written. It counts
// syncs on the WAL file specifically, so a sync of the main database file does
// not satisfy it. The default mode (DurabilityProcessCrash) defers the barrier
// to the checkpoint; TestDurability_CommitBarrier covers that.
func TestCommitFsyncsWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "commit_sync.zdb")

	var walSyncs atomic.Int64
	orig := storage.SyncFile
	storage.SyncFile = func(f *os.File) error {
		if strings.HasSuffix(f.Name(), ".wal") {
			walSyncs.Add(1)
		}
		return f.Sync()
	}
	t.Cleanup(func() { storage.SyncFile = orig })

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	before := walSyncs.Load()
	if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if walSyncs.Load() <= before {
		t.Fatal("committing a transaction did not fsync the WAL")
	}
}
