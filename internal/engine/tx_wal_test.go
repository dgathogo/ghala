package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for transactional DML WAL atomicity and DDL auto-commit:
//
// DML statements inside an explicit transaction never write the WAL terminal
// commit mark; only Tx.Commit (commit mark) or Tx.Rollback (abort mark)
// terminates the transaction's frames. A rolled-back transaction's frames are
// therefore discarded at recovery, and in-place main-file writes are deferred
// so the pre-transaction state survives on disk.
//
// DDL auto-commits instead: a DDL statement inside an open transaction
// implicitly commits it first, so the DDL is durable immediately and a later
// Rollback finds no transaction to unwind (ErrTxClosed).
//
// - A drop inside a transaction commits immediately: the table is gone at
//   reopen and the rollback finds the transaction closed.
// - A create inside a transaction commits immediately: the table survives
//   reopen.
// - An insert rolled back must leave no ghost rows at reopen.
// - After an in-transaction DDL, following statements run as autocommit and
//   are durable without an explicit commit; an explicit Commit then fails
//   with ErrTxClosed.
// - The pure DML commit path is unchanged: committed inserts survive reopen.

func TestTxWAL_DropAutoCommits(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "droprollback.zdb")
	ctx := context.Background()

	// Session 1: table A with a row on disk.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1 failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table items_a { id = int primary_key, name = text }`,
	); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items_a [ { id: 1, name: "kept" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1 failed: %v", err)
	}

	// Session 2: drop inside a transaction — it commits immediately.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2 failed: %v", err)
	}
	tx, err := db2.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `drop table items_a`); err != nil {
		t.Fatalf("drop in tx failed: %v", err)
	}
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("rollback after in-tx drop = %v, want ErrTxClosed", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2 failed: %v", err)
	}

	// Session 3: the drop is durable.
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 3 failed: %v", err)
	}
	defer func() { _ = db3.Close() }()
	if _, err := db3.provider.GetTable("items_a"); err == nil {
		t.Fatal("items_a still served after a committed drop")
	}
}

func TestTxWAL_CreateAutoCommits(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "createrollback.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create table kept_tbl { id = int primary_key }`); err != nil {
		t.Fatalf("create in tx failed: %v", err)
	}
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("rollback after in-tx create = %v, want ErrTxClosed", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.provider.GetTable("kept_tbl"); err != nil {
		t.Fatalf("created table missing at reopen: %v", err)
	}
}

func TestTxWAL_InsertRollbackLeavesNoGhosts(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "insertrollback.zdb")
	ctx := context.Background()

	// Session 1: table with one committed row.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1 failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items { id = int primary_key }`); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1 failed: %v", err)
	}

	// Session 2: insert inside a transaction, then roll back.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2 failed: %v", err)
	}
	tx, err := db2.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert items [ { id: 2 } ]`); err != nil {
		t.Fatalf("insert in tx failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2 failed: %v", err)
	}

	// Session 3: only the committed row survives.
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 3 failed: %v", err)
	}
	defer func() { _ = db3.Close() }()
	tbl, err := db3.provider.GetTable("items")
	if err != nil {
		t.Fatalf("items missing: %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("expected 1 row after insert rollback, got %d", tbl.RowCount())
	}
}

func TestTxWAL_DDLCommitsAndFollowingDMLAutocommits(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mixed.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create table kept { id = int primary_key }`); err != nil {
		t.Fatalf("create in tx failed: %v", err)
	}
	// The DDL committed the transaction; this insert runs as autocommit.
	if _, err := tx.Exec(ctx, `insert kept [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert after in-tx DDL failed: %v", err)
	}
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("rollback after in-tx DDL = %v, want ErrTxClosed", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	tbl, err := db2.provider.GetTable("kept")
	if err != nil {
		t.Fatalf("table missing at reopen: %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("expected the autocommitted row at reopen, got %d rows", tbl.RowCount())
	}
}

func TestTxWAL_CommitPathSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "commitpath.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table kept { id = int primary_key, name = text }`,
	); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert kept [ { id: 1, name: "committed" } ]`); err != nil {
		t.Fatalf("insert in tx failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	tbl, err := db2.provider.GetTable("kept")
	if err != nil {
		t.Fatalf("committed table missing at reopen: %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("expected committed row at reopen, got %d rows", tbl.RowCount())
	}
}

func TestTxWAL_CopyPageImageAndMultiPageFraming(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "walcopy.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table items { id = int primary_key, payload = text }`,
	); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	// Insert enough wide rows in one commit to touch > 16 heap+index pages and
	// exercise the overflow slab allocation alongside pooled slab reuse.
	pad := make([]byte, 1024)
	for i := range pad {
		pad[i] = byte('a' + i%26)
	}
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	for i := range 90 {
		if _, err := tx.Exec(
			ctx,
			`insert items [ { id: $1, payload: $2 } ]`,
			int64(i+1),
			string(pad),
		); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}

	tbl, err := db.provider.GetTable("items")
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	scanned, err := table.ScanAll(tbl.(*table.Table))
	if err != nil || len(scanned) == 0 {
		t.Fatalf("ScanAll: len=%d err=%v", len(scanned), err)
	}
	pid := scanned[0].RowID.PageID()
	img, err := tbl.PageImage(pid)
	if err != nil {
		t.Fatalf("PageImage: %v", err)
	}
	copied, err := table.CopyPageImage(tbl, pid, make([]byte, len(img)))
	if err != nil {
		t.Fatalf("CopyPageImage: %v", err)
	}
	if string(img) != string(copied) {
		t.Fatalf("CopyPageImage bytes differ from PageImage")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	tbl2, err := db2.provider.GetTable("items")
	if err != nil {
		t.Fatalf("table missing at reopen: %v", err)
	}
	if tbl2.RowCount() != 90 {
		t.Fatalf("expected 90 rows at reopen, got %d", tbl2.RowCount())
	}
}
