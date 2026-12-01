package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// Contract: foreign keys are enforced on INSERT, UPDATE, parent PK UPDATE, and
// ON DELETE SET NULL validates NOT NULL constraints.
func TestFK_InsertUpdateAndSetNullConstraints(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "fk.ghala"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table parents { id = int primary_key }`); err != nil {
		t.Fatalf("create parents: %v", err)
	}
	if _, err := db.Exec(ctx, `create table children {
		id = int primary_key,
		parent_id = int references parents (id)
	}`); err != nil {
		t.Fatalf("create children: %v", err)
	}
	if _, err := db.Exec(ctx, `insert parents [ { id: 1 }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert parents: %v", err)
	}

	// Child insert referencing nonexistent parent must fail.
	_, err = db.Exec(ctx, `insert children [ { id: 10, parent_id: 999 } ]`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("orphan child insert err = %v, want ErrConstraintViolation", err)
	}

	// Valid child insert succeeds.
	if _, err := db.Exec(ctx, `insert children [ { id: 10, parent_id: 1 } ]`); err != nil {
		t.Fatalf("valid child insert: %v", err)
	}

	// Child update to nonexistent parent must fail.
	_, err = db.Exec(ctx, `from children | filter id == 10 | update { parent_id = 999 }`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("orphan child update err = %v, want ErrConstraintViolation", err)
	}

	// Parent PK update while referenced by child must fail.
	_, err = db.Exec(ctx, `from parents | filter id == 1 | update { id = 100 }`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("parent PK update while referenced err = %v, want ErrConstraintViolation", err)
	}

	// ON DELETE SET NULL on a NOT NULL child column must fail.
	if _, err := db.Exec(ctx, `create table strict_children {
		id = int primary_key,
		parent_id = int not_null references parents(id) on delete set null
	}`); err != nil {
		t.Fatalf("create strict_children: %v", err)
	}
	if _, err := db.Exec(ctx, `insert strict_children [ { id: 1, parent_id: 2 } ]`); err != nil {
		t.Fatalf("insert strict_children: %v", err)
	}
	_, err = db.Exec(ctx, `from parents | filter id == 2 | delete`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("ON DELETE SET NULL on NOT NULL column err = %v, want ErrConstraintViolation", err)
	}
}

// Contract: two rows in a single ON CONFLICT DO UPDATE statement that collide
// with the same committed row see the first update when evaluating the second.
func TestOnConflict_SameCommittedRowTwiceInOneBatch(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "upsert.ghala"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table counters { id = int primary_key, n = int }`); err != nil {
		t.Fatalf("create counters: %v", err)
	}
	if _, err := db.Exec(ctx, `insert counters [ { id: 1, n: 10 } ]`); err != nil {
		t.Fatalf("seed counters: %v", err)
	}
	upsertQ := `insert counters [ { id = 1, n = 1 }, { id = 1, n = 1 } ] ` +
		`on conflict id do update { n = n + excluded.n }`
	if _, err := db.Exec(ctx, upsertQ); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	rows, err := db.Query(ctx, `from counters | select { n }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	tup, err := rows.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if got, ok := tup.Values[0].(int64); !ok || got != 12 {
		t.Fatalf("counter n = %v, want 12", tup.Values[0])
	}
}
