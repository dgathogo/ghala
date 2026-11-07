package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Contract: a row larger than a heap slot is stored across overflow pages,
// reads back intact, survives reopen (recovery + the orphan sweep), and the
// overflow pages are not reclaimed as orphans.

func TestOverflow_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "overflow.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, body = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	big := strings.Repeat("abc", 10000) // 30 000 bytes, several overflow pages
	if _, err := db.Exec(ctx, `insert docs [ { id: 1, body: $1 } ]`, big); err != nil {
		t.Fatalf("insert: %v", err)
	}
	assertBody(t, ctx, db, big)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen runs recovery and the orphan sweep; the overflow chain must survive.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	assertBody(t, ctx, db2, big)
}

func assertBody(t *testing.T, ctx context.Context, db *Database, want string) {
	t.Helper()
	plan, err := db.Query(ctx, `from docs | filter id == 1 | select { body }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := tup.Values[0].(string)
	if !ok {
		t.Fatalf("body type = %T, want string", tup.Values[0])
	}
	if got != want {
		t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(want))
	}
}
