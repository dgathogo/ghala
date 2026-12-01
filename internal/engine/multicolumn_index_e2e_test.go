package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// Contract: a multi-column index works end-to-end. `create index … { a, b }`
// builds a composite key per row, a unique multi-column index enforces the
// tuple, the index survives reopen, and a query over the table still resolves.

func TestMultiColumnIndex_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multicolumn.ghala")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table playlist_items { playlist_id = int, position = int }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert playlist_items [
		{ playlist_id: 1, position: 0 },
		{ playlist_id: 1, position: 1 },
		{ playlist_id: 2, position: 0 }
	]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create unique index idx_pl_pos on playlist_items { playlist_id, position }`,
	); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}

	items, err := db.provider.GetTable("playlist_items")
	if err != nil {
		t.Fatalf("playlist_items missing: %v", err)
	}
	tree := items.IndexTree("idx_pl_pos")
	if tree == nil {
		t.Fatal("index tree not registered at runtime")
	}
	if got := tree.Count(); got != 3 {
		t.Fatalf("index holds %d entries, want 3", got)
	}

	// A duplicate tuple violates the unique constraint.
	if _, err := db.Exec(
		ctx,
		`insert playlist_items [ { playlist_id: 1, position: 0 } ]`,
	); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected unique violation for duplicate tuple, got %v", err)
	}
	// A distinct tuple inserts.
	if _, err := db.Exec(
		ctx,
		`insert playlist_items [ { playlist_id: 2, position: 1 } ]`,
	); err != nil {
		t.Fatalf("insert of distinct tuple failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// The index survives reopen and still enforces the tuple.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(
		ctx,
		`insert playlist_items [ { playlist_id: 1, position: 1 } ]`,
	); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected unique violation after reopen, got %v", err)
	}

	// A query over the table still resolves (full scan; the planner does not
	// yet use multi-column indexes).
	plan, err := db2.Query(
		ctx,
		`from playlist_items | filter playlist_id == 2 | select { position }`,
	)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = plan.Close() }()
	var positions []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		positions = append(positions, tup.Values[0].(int64))
	}
	if len(positions) != 2 {
		t.Fatalf("positions = %v, want two rows for playlist 2", positions)
	}
}
