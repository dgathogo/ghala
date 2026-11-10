package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: `alter table <t> rename to <new>` renames a table end-to-end: the
// new name resolves, the old name does not, and the rename survives reopen.
func TestAlterRenameTable_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rename.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, name: "a" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table users rename to people`); err != nil {
		t.Fatalf("rename: %v", err)
	}

	plan, err := db.Query(ctx, `from people | select { id }`)
	if err != nil {
		t.Fatalf("query new name: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids = %v, want [1]", ids)
	}
	if _, err := db.Query(ctx, `from users | select { id }`); err == nil {
		t.Fatal("old table name still resolves")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	plan, err = db2.Query(ctx, `from people | select { id }`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids after reopen = %v, want [1]", ids)
	}
}
