package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// FuzzRecoverDatabase drives the real corruption attack surface end to end:
// Header0.Decode -> LoadCatalog -> WAL replay -> provider table restore ->
// query planning. The input is a database file image plus a WAL stream; both
// are written to a fresh temp path and opened. Contract: Open returns a working
// database or an error, and a query over it yields rows, an error, or EOF —
// never a panic.
//
// The engine registry is a process-global map keyed by absolute path, so each
// exec uses a unique filename and a target-local mutex serializes the
// open/query/remove cycle.
func FuzzRecoverDatabase(f *testing.F) {
	dbImage, walImage := buildRecoverySeed(f)

	// Recovery does not exercise durability, so disable fsync on the database and
	// WAL files: Close otherwise fsyncs on every exec, dominating the run.
	origSync := storage.SyncFile
	storage.SyncFile = func(*os.File) error { return nil }
	f.Cleanup(func() {
		storage.SyncFile = origSync
		if recoverFuzzDir != "" {
			_ = os.RemoveAll(recoverFuzzDir)
		}
	})

	f.Add(dbImage, walImage)
	f.Add(dbImage, []byte(nil))
	f.Add([]byte(nil), walImage)
	f.Add([]byte(nil), []byte(nil))
	// A handful of byte-flipped variants of the image, paired with the valid WAL.
	step := max(len(dbImage)/20, 1)
	for i := 0; i < len(dbImage); i += step {
		corrupt := append([]byte(nil), dbImage...)
		corrupt[i] ^= 0xFF
		f.Add(corrupt, walImage)
	}
	// Truncations of the image at page and header boundaries.
	for _, n := range []int{0, 1, 16, 63, 64, 4096, len(dbImage) / 2} {
		if n <= len(dbImage) {
			f.Add(dbImage[:n], walImage)
		}
	}
	// Valid image with a truncated WAL, and a garbage image with a valid WAL.
	f.Add(dbImage, walImage[:len(walImage)/2])
	f.Add([]byte("not a database file"), walImage)

	f.Fuzz(func(t *testing.T, dbImage, walImage []byte) {
		recoverFuzzMu.Lock()
		defer recoverFuzzMu.Unlock()

		path := recoverFuzzPath()
		defer RemoveForTest(path)

		if err := os.WriteFile(path, dbImage, 0o600); err != nil {
			t.Fatal(err)
		}
		if len(walImage) > 0 {
			if err := os.WriteFile(path+".wal", walImage, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		db, err := Open(path)
		if err != nil {
			return
		}
		defer func() { _ = db.Close() }()

		ctx := context.Background()
		plan, err := db.Query(ctx, "from users | select { id, name }")
		if err != nil {
			return
		}
		// Drain a bounded number of rows; a recovered table is tiny.
		for range 100 {
			if _, err := plan.Next(ctx); err != nil {
				break
			}
		}
		_ = plan.Close()
	})
}

var (
	recoverFuzzMu      sync.Mutex
	recoverFuzzDir     string
	recoverFuzzDirOnce sync.Once
	recoverFuzzCounter atomic.Uint64
)

// recoverFuzzPath returns a unique database path under a process-wide temp
// directory. Unique names keep the global registry from colliding across execs.
func recoverFuzzPath() string {
	recoverFuzzDirOnce.Do(func() {
		dir, err := os.MkdirTemp("", "zenithdb-fuzz-recover-")
		if err != nil {
			panic(err)
		}
		recoverFuzzDir = dir
	})
	return filepath.Join(recoverFuzzDir, fmt.Sprintf("db-%d.zdb", recoverFuzzCounter.Add(1)))
}

// buildRecoverySeed produces a valid database image and a non-empty companion
// WAL by creating a schema, checkpointing, then committing post-checkpoint
// writes and snapshotting while a transaction holds checkpoints off.
func buildRecoverySeed(t testing.TB) (dbImage, walImage []byte) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "seed.zdb")

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityOSCrash})
	if err != nil {
		t.Fatalf("seed open failed: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(
		ctx,
		"create table users { id = int primary_key, name = text }",
	); err != nil {
		t.Fatalf("seed create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, "create index idx_users_name on users { name }"); err != nil {
		t.Fatalf("seed create index failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id = 1, name = "seed" } ]`); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, "checkpoint"); err != nil {
		t.Fatalf("seed checkpoint failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id = 2, name = "wal-only" } ]`); err != nil {
		t.Fatalf("seed post-checkpoint insert failed: %v", err)
	}

	holdTx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("seed hold tx failed: %v", err)
	}

	dbImage, err = os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read seed image failed: %v", err)
	}
	walImage, err = os.ReadFile(dbPath + ".wal")
	if err != nil || len(walImage) == 0 {
		t.Fatalf("read seed WAL failed (len=%d): %v", len(walImage), err)
	}
	_ = holdTx.Rollback()
	if err := db.Close(); err != nil {
		t.Fatalf("seed close failed: %v", err)
	}
	RemoveForTest(dbPath)
	return dbImage, walImage
}
