package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Tests that DDL executed inside an active transaction is rolled back completely
// on Rollback(), restoring previous catalog and provider state.
func TestEngine_TransactionalDDL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tx_ddl.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// 1. Begin explicit transaction
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}

	// 2. Execute DDL in transaction: create type, create table
	_, err = tx.Exec(ctx, "create type Coordinates { lat = float, lon = float }")
	if err != nil {
		t.Fatalf("create type in tx failed: %v", err)
	}

	_, err = tx.Exec(ctx, "create table places { id = int, pos = Coordinates }")
	if err != nil {
		t.Fatalf("create table in tx failed: %v", err)
	}

	// Table exists inside tx
	if _, ok := db.cat.GetTableByName("places"); !ok {
		t.Fatal("expected table 'places' in catalog before rollback")
	}

	// 3. Roll back transaction
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	// 4. Verify table and type are gone
	if _, ok := db.cat.GetTableByName("places"); ok {
		t.Fatal("expected table 'places' to be rolled back")
	}
	if _, ok := db.cat.GetCompositeTypeByName("coordinates"); ok {
		t.Fatal("expected composite type 'coordinates' to be rolled back")
	}
	if _, err := db.provider.GetTable("places"); err == nil {
		t.Fatal("expected provider to have removed 'places'")
	}
}
