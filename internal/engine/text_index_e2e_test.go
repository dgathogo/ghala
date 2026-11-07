package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Contract: a full-text (trigram) index works end-to-end. `create text index`
// builds a trigram index over one text column; `col ~ "needle"` resolves
// through it (case-insensitively), the index tracks inserts, updates, and
// deletes, survives reopen, and a needle the index cannot serve still matches
// via the scan fallback.

func TestTextIndex_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "textidx.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [
		{ id: 1, name: "Jazz FM London" },
		{ id: 2, name: "Classic Rock Radio" },
		{ id: 3, name: "Smooth Jazz Cafe" },
		{ id: 4, name: "Talk Radio" }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_name on stations { name }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}

	// The planner resolves `~` through the text index.
	plan := explainText(t, ctx, db, `explain from stations | filter name ~ "jazz"`)
	if !strings.Contains(plan, "TextScan") {
		t.Fatalf("explain did not use the text index:\n%s", plan)
	}

	// Case-insensitive substring match.
	assertIDs(t, ctx, db, `from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		[]int64{1, 3})
	// A needle spanning a word boundary still matches (substring, not token).
	assertIDs(t, ctx, db, `from stations | filter name ~ "k radio" | sort { id } | select { id }`,
		[]int64{2, 4})
	// A needle shorter than 3 bytes falls back to the scan and still matches.
	assertIDs(t, ctx, db, `from stations | filter name ~ "fm" | sort { id } | select { id }`,
		[]int64{1})
	// No match.
	assertIDs(t, ctx, db, `from stations | filter name ~ "polka" | sort { id } | select { id }`, nil)

	// An update re-keys the index.
	if _, err := db.Exec(ctx, `from stations | filter id == 2 | update { name = "Jazz Nation" }`); err != nil {
		t.Fatalf("update: %v", err)
	}
	assertIDs(t, ctx, db, `from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		[]int64{1, 2, 3})
	assertIDs(t, ctx, db, `from stations | filter name ~ "classic" | sort { id } | select { id }`, nil)

	// A delete removes the row from the index.
	if _, err := db.Exec(ctx, `from stations | filter id == 3 | delete`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	assertIDs(t, ctx, db, `from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		[]int64{1, 2})

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The index survives reopen and still serves matches.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	assertIDs(t, ctx, db2, `from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		[]int64{1, 2})
}

// Contract: a query inside a transaction sees the transaction's own staged
// writes through the text index (the workspace overlay proposes them).
func TestTextIndex_TransactionOverlay(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "tx.zdb"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [ { id: 1, name: "Jazz FM" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_name on stations { name }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(ctx, `insert stations [ { id: 2, name: "Smooth Jazz" } ]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	op, err := db.query(
		ctx,
		`from stations | filter name ~ "jazz" | sort { id } | select { id }`,
		nil,
		tx.stagedProvider(),
		true,
	)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = op.Close() }()
	var got []int64
	for {
		tup, err := op.Next(ctx)
		if err != nil {
			break
		}
		got = append(got, tup.Values[0].(int64))
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("staged text scan = %v, want [1 2]", got)
	}
}

func TestTextIndex_RejectsInvalid(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "bad.zdb"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int, body = text, n = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_multi on t { body, n }`); err == nil {
		t.Fatal("text index over two columns was accepted")
	}
	if _, err := db.Exec(ctx, `create text index idx_int on t { n }`); err == nil {
		t.Fatal("text index over an int column was accepted")
	}
	if _, err := db.Exec(ctx, `create unique text index idx_u on t { body }`); err == nil {
		t.Fatal("unique text index was accepted")
	}
}

func explainText(t *testing.T, ctx context.Context, db *Database, query string) string {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("explain next: %v", err)
	}
	s, _ := tup.Values[0].(string)
	return s
}

func assertIDs(t *testing.T, ctx context.Context, db *Database, query string, want []int64) {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()
	var got []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		got = append(got, tup.Values[0].(int64))
	}
	if len(got) != len(want) {
		t.Fatalf("query %q = %v, want %v", query, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("query %q = %v, want %v", query, got, want)
		}
	}
}
