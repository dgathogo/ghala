package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// TestCommitGroup_BatchesBarrier pins the group-commit contract: many waiters
// for the same LSN share one barrier, because a barrier flushes the whole file
// and so covers every earlier mark.
func TestCommitGroup_BatchesBarrier(t *testing.T) {
	w, err := wal.OpenWriter(filepath.Join(t.TempDir(), "group.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	entered := make(chan struct{})
	release := make(chan struct{})
	var syncs atomic.Int64
	w.SetCommitSync(func(*os.File) error {
		if syncs.Add(1) == 1 {
			close(entered)
		}
		<-release
		return nil
	})

	if _, err := w.AppendPageWrite(1, 7, make([]byte, 16)); err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}
	lsn := w.LSN()

	g := newCommitGroup()
	var wg sync.WaitGroup
	wg.Go(func() { _ = g.waitDurable(w, lsn) })
	<-entered

	for range 19 {
		wg.Go(func() { _ = g.waitDurable(w, lsn) })
	}
	// Let the followers block on the group's condition variable before the
	// leader's barrier completes.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := syncs.Load(); got != 1 {
		t.Errorf("barrier applied %d times for 20 waiters, want 1", got)
	}
}

// TestCommitGroup_PropagatesBarrierError verifies a failing barrier surfaces to
// the waiter.
func TestCommitGroup_PropagatesBarrierError(t *testing.T) {
	w, err := wal.OpenWriter(filepath.Join(t.TempDir(), "group_err.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	sentinel := errors.New("barrier failed")
	w.SetCommitSync(func(*os.File) error { return sentinel })

	if _, err := w.AppendPageWrite(1, 7, make([]byte, 16)); err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}
	g := newCommitGroup()
	if err := g.waitDurable(w, w.LSN()); err == nil {
		t.Fatal("waitDurable returned nil for a failing barrier")
	}
}

// TestGroupCommit_BatchesConcurrentCommits verifies the end-to-end effect:
// concurrent autocommit statements under a synced durability mode share commit
// barriers, so N commits pay fewer than N barriers.
func TestGroupCommit_BatchesConcurrentCommits(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "group_commits.zdb")

	var walSyncs atomic.Int64
	orig := storage.SyncFile
	storage.SyncFile = func(f *os.File) error {
		if strings.HasSuffix(f.Name(), ".wal") {
			walSyncs.Add(1)
			// Widen the batching window so concurrent commits pile up behind
			// one barrier.
			time.Sleep(2 * time.Millisecond)
		}
		return f.Sync()
	}
	t.Cleanup(func() { storage.SyncFile = orig })

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	const n = 50
	before := walSyncs.Load()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if _, err := db.Exec(ctx, fmt.Sprintf(`insert t [ { id = %d } ]`, i)); err != nil {
				t.Errorf("insert: %v", err)
			}
		})
	}
	wg.Wait()

	if got := walSyncs.Load() - before; got >= n {
		t.Errorf("WAL barriers = %d for %d concurrent commits, want fewer (batching)", got, n)
	}
}
