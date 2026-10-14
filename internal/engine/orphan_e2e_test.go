package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the deferred-reclamation registry:
//
// - A dropped table's root page is never handed to a new table (durable
//   monotonic watermark), so reopening after drop+create cannot resurrect the
//   old table's rows under the new schema.
// - A rolled-back create does not reuse the allocated page either: the
//   watermark is monotonic and never rolls back with the catalog snapshot.
// - At checkpoint, orphaned pages are reclaimed: zeroed and stamped with the
//   current WAL LSN so no older committed frame can replay onto them.
// - Rolling back a DROP keeps the page live: the sweep must never zero a page
//   referenced by the catalog.

func TestOrphans_NoResurrectionAfterDropCreate(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "resurrect.zdb")
	ctx := context.Background()

	// Session 1: create table A with a row; close flushes the heap page.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1 failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items_a { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create items_a failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items_a [ { id: 1, name: "ghost" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1 failed: %v", err)
	}

	// Session 2: drop A, create B with the identical schema.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2 failed: %v", err)
	}
	if _, err := db2.Exec(ctx, `drop table items_a`); err != nil {
		t.Fatalf("drop failed: %v", err)
	}
	if _, err := db2.Exec(ctx, `create table items_b { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create items_b failed: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2 failed: %v", err)
	}

	// Session 3: B must start empty — A's rows must not resurrect.
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 3 failed: %v", err)
	}
	defer func() { _ = db3.Close() }()
	bTbl, err := db3.provider.GetTable("items_b")
	if err != nil {
		t.Fatalf("items_b not restored: %v", err)
	}
	if table.RowCount(bTbl) != 0 {
		t.Fatalf("resurrected rows under new table: %d", table.RowCount(bTbl))
	}
}

func TestOrphans_RollbackDoesNotReusePage(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "rollback.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create table t1 { id = int primary_key }`); err != nil {
		t.Fatalf("create t1 failed: %v", err)
	}
	t1, err := db.provider.GetTable("t1")
	if err != nil {
		t.Fatalf("t1 missing before rollback: %v", err)
	}
	t1Page := t1.RootPageID

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t2 { id = int primary_key }`); err != nil {
		t.Fatalf("create t2 failed: %v", err)
	}
	t2, err := db.provider.GetTable("t2")
	if err != nil {
		t.Fatalf("t2 missing: %v", err)
	}

	if t2.RootPageID <= t1Page {
		t.Fatalf("page reused after rollback: t1 page %d, t2 page %d", t1Page, t2.RootPageID)
	}
}

func TestOrphans_SweepZeroesDroppedPage(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sweep.zdb")
	ctx := context.Background()

	// Session 1: table A with a row on disk.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1 failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items_a { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items_a [ { id: 1, name: "ghost" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	aTbl, err := db.provider.GetTable("items_a")
	if err != nil {
		t.Fatalf("items_a missing: %v", err)
	}
	aPage := aTbl.RootPageID
	if err := db.Close(); err != nil {
		t.Fatalf("close 1 failed: %v", err)
	}

	// Session 2: drop A; the close checkpoint must sweep the orphaned page.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2 failed: %v", err)
	}
	if _, err := db2.Exec(ctx, `drop table items_a`); err != nil {
		t.Fatalf("drop failed: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2 failed: %v", err)
	}

	// The dropped table's root page must now be an empty slotted page.
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db file failed: %v", err)
	}
	off := int(aPage) * 8192
	if len(raw) < off+8192 {
		t.Fatalf("file too small for root page %d: %d bytes", aPage, len(raw))
	}
	sp, err := page.WrapSlottedPage(raw[off : off+8192])
	if err != nil {
		t.Fatalf("swept page does not decode as slotted page: %v", err)
	}
	if n := sp.SlotCount(); n != 0 {
		t.Fatalf("swept page still holds %d rows", n)
	}
	if sp.PageLSN() == 0 {
		t.Fatalf("swept page missing replay-barrier PageLSN")
	}
}

func TestOrphans_DropRollbackKeepsPageLive(t *testing.T) {
	// Registry-level guard: a drop that is rolled back must release its page
	// from the orphan registry, and the sweep must skip any page the catalog
	// still references — zeroing a live page would destroy committed data.
	r := newOrphanRegistry()
	r.Orphan(15)
	r.Release(15)
	if got := r.Snapshot(); len(got) != 0 {
		t.Fatalf("released page still orphaned: %v", got)
	}

	referenced := map[uint32]struct{}{15: {}}
	r.Orphan(15)
	sweepable := sweepCandidates(r.Snapshot(), referenced)
	if len(sweepable) != 0 {
		t.Fatalf("referenced page must never be sweepable, got %v", sweepable)
	}
}
