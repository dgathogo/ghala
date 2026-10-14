package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
)

// Contract: a row that fails decode during heap restore is skipped, not fatal —
// one corrupt slot must not prevent the database from opening — but the skip is
// counted so corruption is observable rather than silent.

func TestRestore_SkipsCorruptRowAndCountsError(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "corrupt_row.zdb")

	// 1. Create a table (no rows) so the catalog knows its root page.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table plain { id = int primary_key }`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	tbl, ok := db.cat.GetTableByName("plain")
	if !ok {
		t.Fatal("table missing from catalog")
	}
	rootPage := tbl.RootPageID
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// 2. Plant a valid slotted page holding one garbage row payload at the
	// table's root page. The page structure is valid; the row is not.
	f, err := os.OpenFile(dbPath, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open db file failed: %v", err)
	}
	sp := page.NewSlottedPage(page.PageTypeHeap)
	if _, err := sp.Insert([]byte{0x01}); err != nil {
		t.Fatalf("insert bogus row failed: %v", err)
	}
	if _, err := f.WriteAt(sp.Data(), int64(rootPage)*8192); err != nil {
		t.Fatalf("write corrupt page failed: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close db file failed: %v", err)
	}

	// 3. Reopen: the corrupt row is skipped and the skip is counted. The WAL
	// companion is removed so replay cannot restore the empty root page image
	// over the planted corruption — this contract is about the restore path
	// reading the main file.
	if err := os.Remove(dbPath + ".wal"); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove wal failed: %v", err)
	}
	telemetry.Default.Reset()
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen with corrupt row failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	plain, err := db2.provider.GetTable("plain")
	if err != nil {
		t.Fatalf("table not restored: %v", err)
	}
	if table.RowCount(plain) != 0 {
		t.Fatalf("expected corrupt row to be skipped, got %d rows", table.RowCount(plain))
	}
	if snap := telemetry.Default.Snapshot(); snap.ErrorsTotal < 1 {
		t.Fatalf("expected corrupt-row skip to be counted, ErrorsTotal=%d", snap.ErrorsTotal)
	}
}
