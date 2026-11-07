package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: a user-defined function declared with `let` is inlined at its call
// site, so a query can use it in a `derive` expression.
func TestUserFunc_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "func.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table nums { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert nums [ { id: 1, v: 10 }, { id: 2, v: 20 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got := letQueryIDs(t, ctx, db, `
let inc = x -> x + 1
from nums | sort { id } | derive { w = (inc v) } | select { w }
`)
	if len(got) != 2 || got[0] != 11 || got[1] != 21 {
		t.Errorf("inc values = %v, want [11 21]", got)
	}
}
