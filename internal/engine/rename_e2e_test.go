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
	dbPath := filepath.Join(t.TempDir(), "rename.ghala")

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

// Contract: `alter table <t> rename column <c> to <new>` renames a column
// end-to-end: the new name resolves, the old name does not, an index on the
// column still serves lookups, a CHECK on the column still applies, and the
// rename survives reopen.
func TestAlterRenameColumn_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "renamecol.ghala")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table users { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_age on users { age }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table users rename column age to years`); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// The new name resolves and the index still serves the lookup.
	plan, err := db.Query(ctx, `from users | filter years == 30 | select { id }`)
	if err != nil {
		t.Fatalf("query new name: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids = %v, want [1]", ids)
	}
	// The old name does not resolve.
	if _, err := db.Query(ctx, `from users | select { age }`); err == nil {
		t.Fatal("old column name still resolves")
	}
	// The CHECK still applies under the new name.
	if _, err := db.Exec(ctx, `insert users [ { id: 2, years: -1 } ]`); err == nil {
		t.Fatal("check constraint not enforced after rename")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	plan, err = db2.Query(ctx, `from users | filter years == 30 | select { id }`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("ids after reopen = %v, want [1]", ids)
	}
}
