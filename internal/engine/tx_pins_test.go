package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for transaction durability:
//
// - Uncommitted rows never reach the base file. While a transaction is open,
//   checkpoints are skipped, the transaction's touched pages stay pinned in
//   the buffer pool, and any attempt to flush an undurable page is refused
//   loudly. Only after commit does the page image become persistable.
// - Rollback releases the pins and leaves the base file untouched; a reopen
//   sees neither the rolled-back rows nor any residue.
// - The durable-LSN tripwire is wired: flushing a page mutated inside an open
//   transaction fails with the WAL-durability error until the commit mark is
//   fsynced.

func openPinTestDB(t *testing.T) (*Database, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "txpins.zdb")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	return db, dbPath
}

func rootPageImage(t *testing.T, dbPath string, rootID uint32) []byte {
	t.Helper()
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read base file: %v", err)
	}
	off := int64(rootID) * int64(page.PageSize)
	if int64(len(raw)) < off+int64(page.PageSize) {
		t.Fatalf("base file too small for root page %d: %d bytes", rootID, len(raw))
	}
	img := make([]byte, page.PageSize)
	copy(img, raw[off:off+int64(page.PageSize)])
	return img
}

func sameImage(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTx_UncommittedRowsNeverReachBaseFile(t *testing.T) {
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

	// A forced checkpoint must be skipped while the transaction is open: the
	// base file must not gain the uncommitted row.
	db.maybeCheckpointSweep(true)
	if after := rootPageImage(t, dbPath, rootID); !sameImage(before, after) {
		t.Fatal("uncommitted row reached the base file via a mid-transaction checkpoint")
	}

	// The tripwire: flushing the touched page directly must be refused while
	// the mutation's WAL frames are not yet durable.
	if err := db.pool.FlushPage(page.ID(rootID)); !errors.Is(err, buffer.ErrWALNotDurable) {
		t.Fatalf("FlushPage of tx-dirty page = %v, want ErrWALNotDurable", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// After the commit mark is durable, the checkpoint persists the row.
	db.maybeCheckpointSweep(true)
	if after := rootPageImage(t, dbPath, rootID); sameImage(before, after) {
		t.Fatal("committed row never reached the base file via checkpoint")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	rows, err := db2.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	count := 0
	for {
		if _, err := rows.Next(ctx); err != nil {
			break
		}
		count++
	}
	if count != 1 {
		t.Fatalf("rows after reopen = %d, want 1", count)
	}
}

func TestTx_TouchedPagesPinnedUntilCommit(t *testing.T) {
	db, _ := openPinTestDB(t)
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

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	n, err := db.pool.PinCount(page.ID(rootID))
	if err != nil {
		t.Fatalf("PinCount: %v", err)
	}
	if n < 1 {
		t.Fatalf("tx-touched page pin count = %d, want >= 1 while the transaction is open", n)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	n, err = db.pool.PinCount(page.ID(rootID))
	if err != nil {
		t.Fatalf("PinCount after commit: %v", err)
	}
	if n != 0 {
		t.Fatalf("pin count after commit = %d, want 0", n)
	}
}

func TestTx_RollbackReleasesPinsAndKeepsBaseFileClean(t *testing.T) {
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
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	n, err := db.pool.PinCount(page.ID(rootID))
	if err != nil {
		t.Fatalf("PinCount after rollback: %v", err)
	}
	if n != 0 {
		t.Fatalf("pin count after rollback = %d, want 0", n)
	}
	if after := rootPageImage(t, dbPath, rootID); !sameImage(before, after) {
		t.Fatal("rolled-back row reached the base file")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	rows, err := db2.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	count := 0
	for {
		if _, err := rows.Next(ctx); err != nil {
			break
		}
		count++
	}
	if count != 0 {
		t.Fatalf("rows after reopen = %d, want 0 (rollback must leave no ghosts)", count)
	}
}
