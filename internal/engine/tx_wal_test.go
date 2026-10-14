package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for transactional DDL/DML WAL atomicity:
//
// Statements inside an explicit transaction never write the WAL terminal
// commit mark; only Tx.Commit (commit mark) or Tx.Rollback (abort mark)
// terminates the transaction's frames. A rolled-back transaction's frames are
// therefore discarded at recovery, and in-place main-file writes are deferred
// so the pre-transaction state survives on disk.
//
// - A drop rolled back must leave the table and its rows intact at reopen.
// - A create rolled back must leave no table at reopen.
// - An insert rolled back must leave no ghost rows at reopen.
// - A mixed transaction (create + insert) rolled back must leave neither —
//   one statement's commit mark must not commit the whole transaction.
// - The commit path itself is unchanged: committed DDL + DML survive reopen.

func TestTxWAL_DropRollbackSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "droprollback.zdb")
	ctx := context.Background()

	// Session 1: table A with a row on disk.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1 failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items_a { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items_a [ { id: 1, name: "kept" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1 failed: %v", err)
	}

	// Session 2: drop inside a transaction, then roll back.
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
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2 failed: %v", err)
	}

	// Session 3: the drop must not have survived.
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 3 failed: %v", err)
	}
	defer func() { _ = db3.Close() }()
	aTbl, err := db3.provider.GetTable("items_a")
	if err != nil {
		t.Fatalf("items_a missing after drop rollback: %v", err)
	}
	if table.RowCount(aTbl) != 1 {
		t.Fatalf("expected A's row to survive, got %d rows", table.RowCount(aTbl))
	}
}

func TestTxWAL_CreateRollbackStaysAbsent(t *testing.T) {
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
	if _, err := tx.Exec(ctx, `create table ghost_tbl { id = int primary_key }`); err != nil {
		t.Fatalf("create in tx failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.provider.GetTable("ghost_tbl"); err == nil {
		t.Fatal("rolled-back create resurrected at reopen")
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
	if table.RowCount(tbl) != 1 {
		t.Fatalf("expected 1 row after insert rollback, got %d", table.RowCount(tbl))
	}
}

func TestTxWAL_MixedRollbackCommitsNothing(t *testing.T) {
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
	if _, err := tx.Exec(ctx, `create table ghost { id = int primary_key }`); err != nil {
		t.Fatalf("create in tx failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert ghost [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert in tx failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.provider.GetTable("ghost"); err == nil {
		t.Fatal("mixed rolled-back transaction resurrected its table at reopen")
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
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create table kept { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create in tx failed: %v", err)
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
	if table.RowCount(tbl) != 1 {
		t.Fatalf("expected committed row at reopen, got %d rows", table.RowCount(tbl))
	}
}
