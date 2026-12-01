package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// openSavepointDB opens a fresh database with a two-column table.
func openSavepointDB(t *testing.T) (*Database, context.Context) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "savepoint.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	return db, ctx
}

func txExecAll(t *testing.T, ctx context.Context, tx *Tx, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
}

// TestSavepoint_E2E confirms `rollback to` unwinds staged changes made after
// the savepoint while keeping earlier work.
func TestSavepoint_E2E(t *testing.T) {
	db, ctx := openSavepointDB(t)
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txExecAll(t, ctx, tx,
		`insert t [ { id: 1, v: 1 } ]`,
		`savepoint s1`,
		`insert t [ { id: 2, v: 2 } ]`,
		`rollback to s1`,
	)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	got := letQueryIDs(t, ctx, db, `from t | sort { id } | select { id }`)
	if len(got) != 1 || got[0] != 1 {
		t.Errorf("ids = %v, want [1] (row 2 rolled back)", got)
	}
}

// TestSavepoint_Nested confirms rolling back to an outer savepoint discards
// inner savepoints, and the outer savepoint stays usable.
func TestSavepoint_Nested(t *testing.T) {
	db, ctx := openSavepointDB(t)
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txExecAll(t, ctx, tx,
		`insert t [ { id: 1, v: 1 } ]`,
		`savepoint s1`,
		`insert t [ { id: 2, v: 2 } ]`,
		`savepoint s2`,
		`insert t [ { id: 3, v: 3 } ]`,
		`rollback to s1`,
	)

	// s2 was created after s1 and is discarded.
	if _, err := tx.Exec(ctx, `rollback to s2`); !errors.Is(err, ErrSavepointNotFound) {
		t.Errorf("rollback to discarded s2: err = %v, want ErrSavepointNotFound", err)
	}
	// s1 remains valid.
	if _, err := tx.Exec(ctx, `rollback to s1`); err != nil {
		t.Errorf("rollback to s1 again: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	got := letQueryIDs(t, ctx, db, `from t | sort { id } | select { id }`)
	if len(got) != 1 || got[0] != 1 {
		t.Errorf("ids = %v, want [1]", got)
	}
}

// TestSavepoint_Errors confirms the sentinel errors for misuse.
func TestSavepoint_Errors(t *testing.T) {
	db, ctx := openSavepointDB(t)

	if _, err := db.Exec(ctx, `savepoint s1`); !errors.Is(err, ErrNoTransaction) {
		t.Errorf("savepoint outside tx: err = %v, want ErrNoTransaction", err)
	}
	if _, err := db.Exec(ctx, `rollback to s1`); !errors.Is(err, ErrNoTransaction) {
		t.Errorf("rollback to outside tx: err = %v, want ErrNoTransaction", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	txExecAll(t, ctx, tx, `savepoint s1`)
	if _, err := tx.Exec(ctx, `savepoint s1`); !errors.Is(err, ErrSavepointExists) {
		t.Errorf("duplicate savepoint: err = %v, want ErrSavepointExists", err)
	}
	if _, err := tx.Exec(ctx, `rollback to missing`); !errors.Is(err, ErrSavepointNotFound) {
		t.Errorf("rollback to missing: err = %v, want ErrSavepointNotFound", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}
