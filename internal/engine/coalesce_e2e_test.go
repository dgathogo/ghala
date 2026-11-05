package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: the coalesce() function form works end-to-end, matching the `??`
// operator's null-fallback semantics.

func TestCoalesceFunction_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "coalesce.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, name: "Alice" }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	plan, err := db.Query(ctx,
		`from users | derive { n = coalesce name "anon" } | select { id, n }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	got := map[int64]string{}
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		got[tup.Values[0].(int64)] = tup.Values[1].(string)
	}
	if got[1] != "Alice" {
		t.Errorf("id 1 name = %q, want Alice", got[1])
	}
	if got[2] != "anon" {
		t.Errorf("id 2 name = %q, want anon (the NULL fallback)", got[2])
	}
}
