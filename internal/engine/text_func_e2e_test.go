package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: the text.* scalar functions work end-to-end through the driver —
// as a filter predicate and inside a derive.

func TestTextFunctions_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "textfunc.zdb")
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

	// A bare call predicate: text.starts_with(name, "Al") matches Alice only.
	plan, err := db.Query(ctx, `from users | filter (text.starts_with name "Al") | select { id }`)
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
	plan, err = db.Query(ctx, `from users | filter (text.contains name "lic") | select { id }`)
	if err != nil {
		t.Fatalf("contains query: %v", err)
	}
	if ids := collectIDs(t, plan); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("contains ids = %v, want [1]", ids)
	}
}
