package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Contract: `text.search "needle"` matches a row when any text column contains
// the needle, resolved through a multi-column text index, tracks DML, and
// evaluates correctly when the planner does not push it.
func TestTextSearch_E2E(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "textsearch.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text, genre = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [
		{ id: 1, name: "Jazz FM", genre: "news" },
		{ id: 2, name: "Rock Radio", genre: "smooth jazz" },
		{ id: 3, name: "Talk Radio", genre: "jazz and blues" }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_text on stations { name, genre }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}

	// The planner resolves text.search through the covering index.
	plan := explainText(t, ctx, db, `explain from stations | filter (text.search "jazz")`)
	if !strings.Contains(plan, "TextSearch") {
		t.Fatalf("explain did not use the text index:\n%s", plan)
	}

	// Any column: name of 1, genre of 2 and 3.
	assertIDs(t, ctx, db, `from stations | filter (text.search "jazz") | sort { id } | select { id }`,
		[]int64{1, 2, 3})
	assertIDs(t, ctx, db, `from stations | filter (text.search "radio") | sort { id } | select { id }`,
		[]int64{2, 3})
	assertIDs(t, ctx, db, `from stations | filter (text.search "smooth") | sort { id } | select { id }`,
		[]int64{2})
	assertIDs(t, ctx, db, `from stations | filter (text.search "polka") | sort { id } | select { id }`, nil)

	// Combining with other predicates needs parens around the call: PRQL
	// function application binds loosest, so `text.search "x" && p` would parse
	// as `text.search ("x" && p)`.
	assertIDs(t, ctx, db,
		`from stations | filter ((text.search "jazz") && id > 1) | sort { id } | select { id }`,
		[]int64{2, 3})

	// A disjunction is atomic to the planner, so text.search is evaluated per row
	// (the eval fallback), yielding the same rows.
	assertIDs(t, ctx, db,
		`from stations | filter ((text.search "smooth") || id == 1) | sort { id } | select { id }`,
		[]int64{1, 2})

	// An update re-keys the index.
	if _, err := db.Exec(ctx, `from stations | filter id == 2 | update { genre = "classic rock" }`); err != nil {
		t.Fatalf("update: %v", err)
	}
	assertIDs(t, ctx, db, `from stations | filter (text.search "jazz") | sort { id } | select { id }`,
		[]int64{1, 3})
	assertIDs(t, ctx, db, `from stations | filter (text.search "classic") | sort { id } | select { id }`,
		[]int64{2})

	// A delete removes the row from the index.
	if _, err := db.Exec(ctx, `from stations | filter id == 3 | delete`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	assertIDs(t, ctx, db, `from stations | filter (text.search "jazz") | sort { id } | select { id }`,
		[]int64{1})
}

// Contract: a hand-written `a ~ x or b ~ x` disjunction collapses into one
// cross-column text search.
func TestTextSearch_DisjunctionCollapse_E2E(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "orcollapse.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text, genre = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [
		{ id: 1, name: "Jazz FM", genre: "news" },
		{ id: 2, name: "Rock Radio", genre: "smooth jazz" },
		{ id: 3, name: "Talk Radio", genre: "jazz and blues" }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_text on stations { name, genre }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}

	plan := explainText(t, ctx, db, `explain from stations | filter (name ~ "jazz" || genre ~ "jazz")`)
	if !strings.Contains(plan, "TextSearch") {
		t.Fatalf("explain did not collapse the disjunction:\n%s", plan)
	}
	assertIDs(t, ctx, db,
		`from stations | filter (name ~ "jazz" || genre ~ "jazz") | sort { id } | select { id }`,
		[]int64{1, 2, 3})
}

// Contract: a query inside a transaction sees the transaction's own staged
// writes through text.search (the workspace overlay proposes them).
func TestTextSearch_TransactionOverlay(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "txsearch.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table stations { id = int primary_key, name = text, genre = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert stations [ { id: 1, name: "Jazz FM", genre: "news" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index idx_text on stations { name, genre }`); err != nil {
		t.Fatalf("create text index: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(ctx, `insert stations [ { id: 2, name: "Smooth Jazz", genre: "lounge" } ]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	op, err := db.query(
		ctx,
		`from stations | filter (text.search "jazz") | sort { id } | select { id }`,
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
		t.Fatalf("staged text search = %v, want [1 2]", got)
	}
}
