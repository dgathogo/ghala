package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract: if WAL replay fails at open (e.g. storage write errors mid-replay),
// Open must refuse to start the database instead of continuing from a
// partially recovered main file.

func TestOpen_FailsLoudWhenWALReplayFails(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "replayfail.zdb")

	// Build a database with committed DDL so the WAL file has frames to replay.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(context.Background(), `create table t1 { id = int primary_key }`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// Route the open-time replay through storage whose writes all fail.
	orig := replayWAL
	replayWAL = func(data []byte, io storage.IO) (int, error) {
		fio := iotest.NewFaultIO()
		fio.FailAllWrites = true
		return wal.Replay(data, fio)
	}
	defer func() { replayWAL = orig }()

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("expected Open to fail loud on replay error, got nil")
	}
	if !errors.Is(err, iotest.ErrInjected) {
		t.Fatalf("expected injected replay error to propagate, got %v", err)
	}
}

// Contract: a table created but never written to must still reopen. Its root
// heap page is materialized at create time, so the page the catalog
// references exists on disk even before the first insert — restore walks the
// chain from the root and must find it.
func TestOpen_TableCreatedEmptyReopens(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "emptytable.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t1 { id = int primary_key }`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	tbl, err := db.provider.GetTable("t1")
	if err != nil {
		t.Fatalf("t1 missing: %v", err)
	}
	rootID := tbl.RootPageID
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	tbl2, err := db2.provider.GetTable("t1")
	if err != nil {
		t.Fatalf("t1 not restored: %v", err)
	}
	if table.RowCount(tbl2) != 0 {
		t.Fatalf("empty table gained rows: %v", table.RowCount(tbl2))
	}
	if tbl2.RootPageID != rootID {
		t.Fatalf("root page changed across reopen: %d -> %d", rootID, tbl2.RootPageID)
	}
	if tbl2.HeapPageCount() != 1 {
		t.Fatalf("restored chain has %d pages, want 1", tbl2.HeapPageCount())
	}
	rootImg, err := tbl2.PageImage(page.ID(rootID))
	if err != nil {
		t.Fatalf("page image: %v", err)
	}
	rootSp, err := page.WrapSlottedPage(rootImg)
	if err != nil {
		t.Fatalf("wrap root page: %v", err)
	}
	if got := rootSp.SlotCount(); got != 0 {
		t.Fatalf("restored root holds %d slots, want 0", got)
	}

	// The root page image is on disk as an empty heap page.
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db file failed: %v", err)
	}
	off := int(rootID) * 8192
	if len(raw) < off+8192 {
		t.Fatalf("file too small for root page %d: %d bytes", rootID, len(raw))
	}
	sp, err := page.WrapSlottedPage(raw[off : off+8192])
	if err != nil {
		t.Fatalf("root page does not decode as slotted page: %v", err)
	}
	if sp.PageType() != page.PageTypeHeap {
		t.Fatalf("root page type %d, want heap", sp.PageType())
	}
	if n := sp.SlotCount(); n != 0 {
		t.Fatalf("root page holds %d slots, want 0", n)
	}
}
