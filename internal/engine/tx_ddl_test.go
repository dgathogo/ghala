package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// DDL auto-commits: a DDL statement inside an open transaction implicitly
// commits the transaction first, so the DDL's effects (and the transaction's
// earlier work) are durable and a later Rollback finds no transaction to
// unwind. This test pins that contract end to end.
func TestEngine_DDLAutoCommit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tx_ddl.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	ctx := context.Background()

	// 1. Begin explicit transaction
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}

	// 2. Execute DDL in transaction: create type, create table. Each DDL
	//    statement implicitly commits the transaction.
	_, err = tx.Exec(ctx, "create type Coordinates { lat = float, lon = float }")
	if err != nil {
		t.Fatalf("create type in tx failed: %v", err)
	}
	_, err = tx.Exec(ctx, "create table places { id = int, pos = Coordinates }")
	if err != nil {
		t.Fatalf("create table in tx failed: %v", err)
	}

	// 3. The transaction ended at the first DDL: Rollback finds it closed.
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after in-tx DDL = %v, want ErrTxClosed", err)
	}

	// 4. The type and table survive: DDL is never rolled back.
	if _, ok := db.cat.GetTableByName("places"); !ok {
		t.Fatal("expected table 'places' to survive the DDL auto-commit")
	}
	if _, ok := db.cat.GetCompositeTypeByName("coordinates"); !ok {
		t.Fatal("expected composite type 'coordinates' to survive the DDL auto-commit")
	}
	if _, err := db.provider.GetTable("places"); err != nil {
		t.Fatalf("expected provider to serve 'places': %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// 5. The effects are durable across reopen.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, ok := db2.cat.GetTableByName("places"); !ok {
		t.Fatal("expected table 'places' to persist across reopen")
	}
	if _, ok := db2.cat.GetCompositeTypeByName("coordinates"); !ok {
		t.Fatal("expected composite type 'coordinates' to persist across reopen")
	}
}
