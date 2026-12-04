package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBulkInsertSorted_WALDurabilityAndVerifyIntegrity ensures that a
// multi-page bottom-up index build during Workspace.Apply frames every newly
// allocated page in the WAL, survives reopen, and passes VerifyIntegrity with
// zero unaccounted pages.
func TestBulkInsertSorted_WALDurabilityAndVerifyIntegrity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bulk_sorted.ghala")
	ctx := context.Background()

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `
		create table items {
			id = int primary_key,
			code = text,
			title = text
		}
		create unique index uq_items_code on items { code }
		create text index fts_items on items { title }
	`); err != nil {
		_ = db.Close()
		t.Fatalf("ddl: %v", err)
	}

	// Insert 300 rows in one transaction so fresh-empty trees use BuildTreeSorted
	// and produce multi-page secondary + text indexes framed into the WAL.
	var sb strings.Builder
	sb.WriteString("insert items [\n")
	for i := range 300 {
		fmt.Fprintf(&sb, "  { id = %d, code = \"K%04d\", title = \"Smooth Jazz Track %03d\" },\n", 300-i, 300-i, i)
	}
	sb.WriteString("]")
	if _, err := db.Exec(ctx, sb.String()); err != nil {
		_ = db.Close()
		t.Fatalf("bulk insert: %v", err)
	}

	rep1, err := db.VerifyIntegrity()
	if err != nil {
		_ = db.Close()
		t.Fatalf("VerifyIntegrity before close: %v", err)
	}
	if rep1.UnaccountedPages != 0 || rep1.IndexesChecked != 3 {
		_ = db.Close()
		t.Fatalf("unexpected report before close: %+v", rep1)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	rep2, err := reopened.VerifyIntegrity()
	if err != nil {
		t.Fatalf("VerifyIntegrity after reopen: %v", err)
	}
	if rep2.UnaccountedPages != 0 || rep2.IndexesChecked != 3 {
		t.Fatalf("unexpected report after reopen: %+v", rep2)
	}
}

func TestBulkIndex_CrashRecoveryReplayUpdateDeleteAndOversizedRollback(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash_bulk.ghala")
	ctx := context.Background()

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `
		create table items {
			id = int primary_key,
			code = text
		}
		create unique index uq_code on items { code }
	`); err != nil {
		_ = db.Close()
		t.Fatalf("ddl: %v", err)
	}

	// 1. Failed batch insert carrying an oversized indexed key must roll back cleanly
	// without leaking freelist/allocated index pages.
	bigCode := strings.Repeat("x", 9000)
	var badSB strings.Builder
	badSB.WriteString("insert items [\n")
	for i := range 20 {
		code := fmt.Sprintf("OK%03d", i)
		if i == 19 {
			code = bigCode
		}
		fmt.Fprintf(&badSB, "  { id = %d, code = %q },\n", i+1, code)
	}
	badSB.WriteString("]")
	if _, err := db.Exec(ctx, badSB.String()); err == nil {
		_ = db.Close()
		t.Fatal("expected oversized key error on batch insert")
	}
	repBad, err := db.VerifyIntegrity()
	if err != nil {
		_ = db.Close()
		t.Fatalf("VerifyIntegrity after oversized rollback: %v", err)
	}
	if repBad.UnaccountedPages != 0 {
		_ = db.Close()
		t.Fatalf("unaccounted pages after rollback = %d, want 0", repBad.UnaccountedPages)
	}

	// 2. Batch insert (>=16) -> batch update (>=16) -> batch delete (>=16), then
	// snapshot base+WAL BEFORE Close() so WAL RedoFile replays all uncheckpointed frames.
	var okSB strings.Builder
	okSB.WriteString("insert items [\n")
	for i := range 120 {
		fmt.Fprintf(&okSB, "  { id = %d, code = \"C%04d\" },\n", 120-i, 120-i)
	}
	okSB.WriteString("]")
	if _, err := db.Exec(ctx, okSB.String()); err != nil {
		_ = db.Close()
		t.Fatalf("batch insert: %v", err)
	}
	if _, err := db.Exec(ctx, `from items | filter id <= 40 | update { code = f"U{id}" }`); err != nil {
		_ = db.Close()
		t.Fatalf("batch update: %v", err)
	}
	if _, err := db.Exec(ctx, `from items | filter id > 90 | delete`); err != nil {
		_ = db.Close()
		t.Fatalf("batch delete: %v", err)
	}
	if err := db.walWriter.Sync(); err != nil {
		_ = db.Close()
		t.Fatalf("wal sync: %v", err)
	}

	crashBase := filepath.Join(dir, "crash_snap.ghala")
	crashWAL := crashBase + ".wal"
	baseBytes, _ := os.ReadFile(dbPath)
	walBytes, _ := os.ReadFile(dbPath + ".wal")
	if len(walBytes) == 0 {
		_ = db.Close()
		t.Fatal("expected non-empty uncheckpointed WAL before Close")
	}
	_ = db.Close()

	if err := os.WriteFile(crashBase, baseBytes, 0o600); err != nil {
		t.Fatalf("write crashBase: %v", err)
	}
	if err := os.WriteFile(crashWAL, walBytes, 0o600); err != nil {
		t.Fatalf("write crashWAL: %v", err)
	}
	recovered, err := Open(crashBase)
	if err != nil {
		t.Fatalf("Open crash snapshot: %v", err)
	}
	defer func() { _ = recovered.Close() }()

	repCrash, err := recovered.VerifyIntegrity()
	if err != nil {
		t.Fatalf("VerifyIntegrity after WAL crash recovery: %v", err)
	}
	if repCrash.UnaccountedPages != 0 {
		t.Fatalf("UnaccountedPages after crash recovery = %d, want 0", repCrash.UnaccountedPages)
	}
}
