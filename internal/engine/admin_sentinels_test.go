package engine

// Contract tests for admin/transaction-state sentinels.
//
// Semantics under test:
//   - The admin statement state errors are sentinels: callers classify them
//     with errors.Is instead of matching message text.
//   - `begin` while a transaction is open reports ErrTransactionActive.
//   - `commit`/`rollback` without an open transaction report ErrNoTransaction.
//   - An unrecognized admin statement kind reports ErrUnsupportedAdminStmt.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

func TestAdminSentinels_BeginWhileTransactionActive(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_begin.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The statement flows through with the transaction pointer set, so the
	// coordinator sees the open transaction and must refuse the nested begin.
	if _, err := tx.Exec(ctx, "begin"); !errors.Is(err, ErrTransactionActive) {
		t.Fatalf("begin inside open transaction = %v, want ErrTransactionActive", err)
	}
}

func TestAdminSentinels_CommitAndRollbackWithoutTransaction(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_notx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "commit"); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("commit without transaction = %v, want ErrNoTransaction", err)
	}
	if _, err := db.Exec(ctx, "rollback"); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("rollback without transaction = %v, want ErrNoTransaction", err)
	}
}

func TestAdminSentinels_UnsupportedAdminStatement(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_bogus.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// The parser only emits the five known kinds; the coordinator's default
	// case is defensive. Drive it directly with a hand-built statement.
	bogus := &prql.AdminStmt{Kind: "bogus"}
	_, err = db.executeSingleStmt(context.Background(), nil, bogus, nil, nil, nil)
	if !errors.Is(err, ErrUnsupportedAdminStmt) {
		t.Fatalf("unsupported admin kind = %v, want ErrUnsupportedAdminStmt", err)
	}
}
