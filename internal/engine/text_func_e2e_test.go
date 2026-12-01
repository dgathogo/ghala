package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: the text.* scalar functions work end-to-end through the driver —
// as a filter predicate and inside a derive.

func TestTextFunctions_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "textfunc.ghala")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [
		{ id: 1, name: "Alice" },
		{ id: 2, name: "Bob" },
		{ id: 3, name: "ALICIA" }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// A bare call predicate: text.starts_with("Al", name) matches Alice only.
	plan, err := db.Query(ctx, `from users | filter (text.starts_with "Al" name) | select { id }`)
	if err != nil {
		t.Fatalf("starts_with query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("starts_with ids = %v, want [1]", ids)
	}

	// text.lower inside a derive, then filtered.
	plan, err = db.Query(ctx,
		`from users | derive { lname = text.lower name } | filter lname == "alicia" | select { id }`)
	if err != nil {
		t.Fatalf("lower query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("lower ids = %v, want [3]", ids)
	}

	// text.length inside a derive.
	plan, err = db.Query(ctx,
		`from users | derive { n = text.length name } | filter n == 3 | select { id }`)
	if err != nil {
		t.Fatalf("length query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("length ids = %v, want [2]", ids)
	}

	// text.contains as a predicate (case-sensitive: only "Alice" has "lic").
	plan, err = db.Query(ctx, `from users | filter (text.contains "lic" name) | select { id }`)
	if err != nil {
		t.Fatalf("contains query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("contains ids = %v, want [1]", ids)
	}

	// The piped form appends the column last, so it reads naturally.
	plan, err = db.Query(ctx, `from users | filter (name | text.starts_with "Al") | select { id }`)
	if err != nil {
		t.Fatalf("piped starts_with query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("piped starts_with ids = %v, want [1]", ids)
	}
}

// Contract: a text.starts_with predicate resolves through a single-column text
// index by a prefix range scan, and the index survives reopen.
func TestTextPrefixIndex_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "textprefix.ghala")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [
		{ id: 1, name: "jazz fm" },
		{ id: 2, name: "jazz" },
		{ id: 3, name: "blues" }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index stations_name on stations { name }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	plan, err := db.Query(ctx, `from stations | filter (text.starts_with "jazz" name) | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 2 {
		t.Fatalf("ids = %v, want two jazz stations", ids)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The index survives reopen and still serves the prefix scan.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	plan, err = db2.Query(ctx, `from stations | filter (text.starts_with "blues" name) | select { id }`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("ids after reopen = %v, want [3]", ids)
	}
}
