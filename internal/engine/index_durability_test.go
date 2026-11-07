package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract: an index tree is durable and consistent across a crash, not only
// across a clean Close. Index pages are framed with the heap at commit and
// written by the checkpoint, so recovery reloads a tree that matches the
// replayed heap. Before this fix the dirty source reported only catalog, heap,
// and overflow pages: a crash after a checkpoint lost the tree, and a crash
// after DML left the base-file tree stale.

// A checkpoint persists the index tree to the base file, so a crash that never
// runs the clean-close flush still finds it.
func TestIndexDurability_CheckpointPersistsIndexTree(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_durable.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 }, { id: 2, v: 20 }, { id: 3, v: 30 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	idx, ok := db.cat.GetIndexByName("idx_v")
	if !ok {
		t.Fatal("index not in catalog")
	}

	// Read the base file directly — bypassing the live pool and the in-memory
	// tree — and load the index from exactly what a crash would leave behind.
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read base file: %v", err)
	}
	readFn := func(pageID uint32, buf []byte) error {
		off := int64(pageID) * int64(page.PageSize)
		if int64(len(raw)) < off+int64(page.PageSize) {
			return fmt.Errorf("page %d not in base file (%d bytes)", pageID, len(raw))
		}
		copy(buf, raw[off:off+int64(page.PageSize)])
		return nil
	}
	tree, err := index.LoadTree(idx.RootPageID, readFn, nil)
	if err != nil {
		t.Fatalf("index tree not durable in base file after checkpoint: %v", err)
	}
	if tree.Count() != 3 {
		t.Fatalf("reloaded index has %d entries, want 3", tree.Count())
	}
}

// An index survives a crash (reopen without a clean Close) once a checkpoint
// has run: the recovered index is registered and serves lookups.
func TestIndexDurability_SurvivesCrashAfterCheckpoint(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_crash.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 }, { id: 2, v: 20 }, { id: 3, v: 30 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	hardClose(t, db)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = db2.Close() }()

	phys, err := db2.provider.GetPhysical("t")
	if err != nil {
		t.Fatalf("table missing after recovery: %v", err)
	}
	if phys.IndexTree("idx_v") == nil {
		t.Fatal("index tree lost across crash: not registered after recovery")
	}
	assertIDs(t, ctx, db2, `from t | filter v == 20 | select { id }`, []int64{2})
}

// A freshly created index is durable across a crash with no checkpoint: the
// DDL frames the tree pages before its commit mark, so replay rebuilds the
// tree even though the base file never saw it.
func TestIndexDurability_SurvivesCrashAfterCreateIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_ddl.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	hardClose(t, db)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = db2.Close() }()

	phys, err := db2.provider.GetPhysical("t")
	if err != nil {
		t.Fatalf("table missing after recovery: %v", err)
	}
	if phys.IndexTree("idx_v") == nil {
		t.Fatal("index tree lost across crash after create index (no checkpoint)")
	}
	assertIDs(t, ctx, db2, `from t | filter v == 10 | select { id }`, []int64{1})
}

// DML after the last checkpoint is framed with the heap, so a crash replays it
// into the tree too: the recovered index is not stale. This is the case a
// clean-close-then-DML-then-crash sequence exposed before the fix.
func TestIndexDurability_SurvivesCrashAfterDML(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_dml.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// DML after the checkpoint: the tree changes in memory only until the next
	// checkpoint, so only the commit-time frame makes it durable.
	if _, err := db.Exec(ctx, `insert t [ { id: 2, v: 20 } ]`); err != nil {
		t.Fatalf("post-checkpoint insert: %v", err)
	}
	if _, err := db.Exec(ctx, `from t | filter id == 1 | update { v = 11 }`); err != nil {
		t.Fatalf("post-checkpoint update: %v", err)
	}

	hardClose(t, db)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = db2.Close() }()

	phys, err := db2.provider.GetPhysical("t")
	if err != nil {
		t.Fatalf("table missing after recovery: %v", err)
	}
	if phys.IndexTree("idx_v") == nil {
		t.Fatal("index tree lost across crash: not registered after recovery")
	}
	// The post-checkpoint insert must be visible through the index, and the
	// update must have re-keyed it.
	assertIDs(t, ctx, db2, `from t | filter v == 20 | select { id }`, []int64{2})
	assertIDs(t, ctx, db2, `from t | filter v == 11 | select { id }`, []int64{1})
	assertIDs(t, ctx, db2, `from t | filter v == 10 | select { id }`, nil)
	assertIDs(t, ctx, db2, `from t | sort { id } | select { id }`, []int64{1, 2})
}

// A multi-page index (interior levels) survives a crash after post-checkpoint
// DML: the framed pages include the interior entry point the head leaf names.
func TestIndexDurability_MultiPageSurvivesCrash(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_multi.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table big { id = int primary_key, tag = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	const n = 500
	for i := 1; i <= n; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "tag-%04d" } ]`, i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if _, err := db.Exec(ctx, `create unique index idx_tag on big { tag }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// Post-checkpoint inserts grow the tree past its checkpointed shape.
	for i := 1; i <= 5; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "post-%d" } ]`, n+i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("post-checkpoint insert %d: %v", i, err)
		}
	}

	hardClose(t, db)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = db2.Close() }()

	phys, err := db2.provider.GetPhysical("big")
	if err != nil {
		t.Fatalf("table missing after recovery: %v", err)
	}
	if phys.IndexTree("idx_tag") == nil {
		t.Fatal("multi-page index tree lost across crash")
	}
	// A tree-backed lookup finds a post-checkpoint row, and uniqueness still
	// holds across the reloaded pages.
	assertIDs(t, ctx, db2, `from big | filter tag == "post-3" | select { id }`, []int64{n + 3})
	if _, err := db2.Exec(ctx, `insert big [ { id: 10000, tag: "tag-0001" } ]`); err == nil {
		t.Fatal("unique violation not enforced after crash recovery")
	}
}

// A text index survives a crash after post-checkpoint DML: its trigram keys are
// framed with the heap like any other index tree, so the recovered index serves
// substring matches over rows inserted after the checkpoint.
func TestIndexDurability_TextIndexSurvivesCrash(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_text.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [ { id: 1, name: "Jazz FM" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_name on stations { name }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [ { id: 2, name: "Smooth Jazz" } ]`); err != nil {
		t.Fatalf("post-checkpoint insert: %v", err)
	}

	hardClose(t, db)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = db2.Close() }()

	phys, err := db2.provider.GetPhysical("stations")
	if err != nil {
		t.Fatalf("table missing after recovery: %v", err)
	}
	if phys.IndexTree("idx_name") == nil {
		t.Fatal("text index tree lost across crash")
	}
	assertIDs(t, ctx, db2, `from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		[]int64{1, 2})
}

// hardClose simulates a process crash: it releases the file handles without the
// clean-close index flush and drops the instance from the registry, so a later
// Open reopens from what the base file and WAL actually hold.
func hardClose(t *testing.T, db *Database) {
	t.Helper()
	db.mu.Lock()
	if db.walWriter != nil {
		_ = db.walWriter.Close()
	}
	if db.fm != nil {
		_ = db.fm.Close()
	}
	db.closed = true
	db.mu.Unlock()
	registryMu.Lock()
	delete(registry, db.path)
	registryMu.Unlock()
}
