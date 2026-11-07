package engine

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

// TestAlterDropColumn_E2E confirms an empty table can drop a column, the live
// schema reflects it, and the change persists across reopen.
func TestAlterDropColumn_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int, b = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column b`); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 2 } ]`); err != nil {
		t.Fatalf("insert after drop: %v", err)
	}
	got := letQueryIDs(t, ctx, db, `from t | select { a }`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("a = %v, want [2]", got)
	}
	if _, err := db.Query(ctx, `from t | select { b }`); err == nil {
		t.Error("select b succeeded after drop, want error")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen: the dropped column must stay gone.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	got = letQueryIDs(t, ctx, db2, `from t | select { a }`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("after reopen a = %v, want [2]", got)
	}
	if _, err := db2.Query(ctx, `from t | select { b }`); err == nil {
		t.Error("select b succeeded after reopen, want error")
	}
}

// TestAlterDropColumn_PopulatedTable confirms dropping a column from a table
// with rows rewrites every row, preserves the remaining values, and persists
// across reopen.
func TestAlterDropColumn_PopulatedTable(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop_populated.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int, b = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 10, b: "x" }, { id: 2, a: 20, b: "y" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column a`); err != nil {
		t.Fatalf("drop: %v", err)
	}

	assertDroppedRows(t, ctx, db)
	if _, err := db.Query(ctx, `from t | select { a }`); err == nil {
		t.Error("select a succeeded after drop, want error")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	assertDroppedRows(t, ctx, db2)
	if _, err := db2.Query(ctx, `from t | select { a }`); err == nil {
		t.Error("select a succeeded after reopen, want error")
	}
}

// assertDroppedRows verifies the two seeded rows survived the drop with their
// id and b values intact.
func assertDroppedRows(t *testing.T, ctx context.Context, db *Database) {
	t.Helper()
	plan, err := db.Query(ctx, `from t | sort { id } | select { id, b }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	want := [][2]any{{int64(1), "x"}, {int64(2), "y"}}
	for i := 0; ; i++ {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			if i != len(want) {
				t.Fatalf("row count = %d, want %d", i, len(want))
			}
			return
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if i >= len(want) {
			t.Fatalf("unexpected extra row: %v", tup.Values)
		}
		if tup.Values[0] != want[i][0] || tup.Values[1] != want[i][1] {
			t.Errorf("row %d = %v, want %v", i, tup.Values, want[i])
		}
	}
}

// TestAlterDropColumn_KeepsSecondaryIndex confirms a secondary index on a
// surviving column still resolves after the rewrite and across reopen.
func TestAlterDropColumn_KeepsSecondaryIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop_index.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int, b = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 10, b: "x" }, { id: 2, a: 20, b: "y" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index t_b on t { b }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column a`); err != nil {
		t.Fatalf("drop: %v", err)
	}

	assertIndexedLookup(t, ctx, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	assertIndexedLookup(t, ctx, db2)
}

func assertIndexedLookup(t *testing.T, ctx context.Context, db *Database) {
	t.Helper()
	got := letQueryIDs(t, ctx, db, `from t | filter b == "y" | select { id }`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("indexed lookup ids = %v, want [2]", got)
	}
}

// TestAlterDropColumn_CommitFailureReverts confirms a failed commit leaves the
// rows and the catalog unchanged, and the engine remains usable.
func TestAlterDropColumn_CommitFailureReverts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop_commit_fail.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int, b = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 10, b: "x" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	orig := commitWAL
	commitWAL = func(*wal.Writer, uint32) error { return errors.New("injected commit failure") }
	_, dropErr := db.Exec(ctx, `alter table t drop column a`)
	commitWAL = orig

	if dropErr == nil {
		t.Fatal("drop succeeded despite a failed commit, want error")
	}

	// The column and its values are still present.
	got := letQueryIDs(t, ctx, db, `from t | select { a }`)
	if len(got) != 1 || got[0] != 10 {
		t.Errorf("a after failed drop = %v, want [10]", got)
	}

	// The engine is usable: a retried drop succeeds.
	if _, err := db.Exec(ctx, `alter table t drop column a`); err != nil {
		t.Fatalf("retried drop: %v", err)
	}
	if _, err := db.Query(ctx, `from t | select { a }`); err == nil {
		t.Error("select a succeeded after retried drop, want error")
	}
}

// TestAlterDropColumn_Rejects confirms a key column is refused.
func TestAlterDropColumn_Rejects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "drop_reject.zdb")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, a = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t drop column id`); err == nil {
		t.Error("dropping the primary key succeeded, want error")
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, a: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// A non-key column on a populated table is now allowed; the key stays refused.
	if _, err := db.Exec(ctx, `alter table t drop column id`); err == nil {
		t.Error("dropping the primary key from a populated table succeeded, want error")
	}
}
