package driver_test

import (
	"database/sql"
	"testing"
)

func TestDriverPreparedStmtReuseAcrossTxAndDDL(t *testing.T) {
	ctx := t.Context()
	sqlDB, err := sql.Open("ghala", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.ExecContext(ctx, `create table items { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	stmtIns, err := sqlDB.PrepareContext(ctx, `insert items [{id = $1, v = $2}]`)
	if err != nil {
		t.Fatalf("PrepareContext insert: %v", err)
	}
	defer func() { _ = stmtIns.Close() }()

	stmtSel, err := sqlDB.PrepareContext(ctx, `from items | filter id == $1 | select { v }`)
	if err != nil {
		t.Fatalf("PrepareContext select: %v", err)
	}
	defer func() { _ = stmtSel.Close() }()

	// Autocommit reuse.
	for i := 1; i <= 5; i++ {
		if _, err := stmtIns.ExecContext(ctx, i, i*10); err != nil {
			t.Fatalf("autocommit ExecContext %d: %v", i, err)
		}
	}

	// Reuse inside an explicit sql.Tx.
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txIns := tx.StmtContext(ctx, stmtIns)
	for i := 6; i <= 10; i++ {
		if _, err := txIns.ExecContext(ctx, i, i*10); err != nil {
			_ = tx.Rollback()
			t.Fatalf("tx ExecContext %d: %v", i, err)
		}
	}
	_ = txIns.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	var v int
	if err := stmtSel.QueryRowContext(ctx, 8).Scan(&v); err != nil || v != 80 {
		t.Fatalf("QueryRowContext(8) = (%d, %v), want 80", v, err)
	}

	// Schema bump via DDL still works transparently on already-prepared statements.
	if _, err := sqlDB.ExecContext(ctx, `alter table items add tag = text default "d"`); err != nil {
		t.Fatalf("alter table: %v", err)
	}
	if _, err := stmtIns.ExecContext(ctx, 11, 110); err != nil {
		t.Fatalf("post-DDL ExecContext: %v", err)
	}
	if err := stmtSel.QueryRowContext(ctx, 11).Scan(&v); err != nil || v != 110 {
		t.Fatalf("post-DDL QueryRowContext(11) = (%d, %v), want 110", v, err)
	}
}
