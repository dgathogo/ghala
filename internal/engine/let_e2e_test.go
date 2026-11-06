package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: a `let` binding declared by one statement resolves in the statements
// that follow it in the same script, for both scalar and relational bindings.

func TestLetBinding_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "let.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	insert := `insert users [ { id: 1, name: "a" }, { id: 2, name: "b" }, { id: 3, name: "c" } ]`
	if _, err := db.Exec(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// A scalar binding referenced by a later query's filter.
	got := letQueryIDs(t, ctx, db, `
let min_id = 2
from users | filter id >= min_id | sort { id } | select { id }
`)
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("scalar let ids = %v, want [2 3]", got)
	}

	// A relation binding inlined by a later `from`.
	got = letQueryIDs(t, ctx, db, `
let keep = (from users | filter id >= 2)
from keep | filter id < 3 | sort { id } | select { id }
`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("relation let ids = %v, want [2]", got)
	}
}

// letQueryIDs runs a query script and returns its first column as int64 ids.
func letQueryIDs(t *testing.T, ctx context.Context, db *Database, query string) []int64 {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()

	var ids []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	return ids
}
