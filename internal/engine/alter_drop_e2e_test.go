package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// TestAlterDropColumn_E2E confirms an empty table can drop a column, the live
// schema reflects it, and the change persists across reopen.
func TestAlterDropColumn_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int, b = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column b`); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 2 } ]`); err != nil {
		t.Fatalf("insert after drop: %v", err)
	}
	got := letQueryIDs(t, ctx, db, `from t | select { a }`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("a = %v, want [2]", got)
	}
	if _, err := db.Query(ctx, `from t | select { b }`); err == nil {
		t.Error("select b succeeded after drop, want error")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen: the dropped column must stay gone.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	got = letQueryIDs(t, ctx, db2, `from t | select { a }`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("after reopen a = %v, want [2]", got)
	}
	if _, err := db2.Query(ctx, `from t | select { b }`); err == nil {
		t.Error("select b succeeded after reopen, want error")
	}
}

// TestAlterDropColumn_Rejects confirms a non-empty table and a key column are
// refused.
func TestAlterDropColumn_Rejects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop_reject.zdb")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column id`); err == nil {
		t.Error("dropping the primary key succeeded, want error")
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column a`); err == nil {
		t.Error("dropping a column from a non-empty table succeeded, want error")
	}
}
