package db_test

import (
	"errors"
	"testing"

	"ghala.dev/internal/db"
)

func TestAutocommitRollbackAndExplicitTxPartialRollback(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{})

	if _, err := eng.Exec(
		ctx,
		`create table items { id = int primary_key, code = text unique }`,
	); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := eng.Exec(ctx, `insert items [{ id = 1, code = "seed" }]`); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	// Single-statement autocommit multi-row insert failing on row 2 must roll back row 1.
	if _, err := eng.Exec(
		ctx,
		`insert items [{ id = 2, code = "ok" }, { id = 3, code = "seed" }]`,
	); !errors.Is(err, db.ErrUniqueViolation) {
		t.Fatalf("autocommit multi-row insert err = %v, want ErrUniqueViolation", err)
	}
	count := func() int64 {
		t.Helper()
		rows, err := eng.Query(ctx, `from items | aggregate { c = count this }`)
		if err != nil {
			t.Fatalf("count query: %v", err)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			t.Fatalf("count query returned no rows: %v", rows.Err())
		}
		var n int64
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan count: %v", err)
		}
		return n
	}
	if got := count(); got != 1 {
		t.Fatalf("count after failed autocommit insert = %d, want 1", got)
	}

	// Prepared autocommit insert failing on duplicate key leaves table unchanged.
	ps, err := eng.Prepare(ctx, `insert items [{ id = $1, code = $2 }]`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = ps.Close() }()
	if _, err := ps.Exec(ctx, int64(4), "seed"); !errors.Is(err, db.ErrUniqueViolation) {
		t.Fatalf("prepared autocommit insert err = %v, want ErrUniqueViolation", err)
	}
	if got := count(); got != 1 {
		t.Fatalf("count after failed prepared insert = %d, want 1", got)
	}

	// Inside an explicit WriteTx, a failing multi-row insert must roll back only itself
	// via its statement savepoint, keeping earlier statements intact.
	if err := eng.Update(ctx, func(wtx *db.WriteTx) error {
		if _, err := wtx.Exec(ctx, `insert items [{ id = 10, code = "keep" }]`); err != nil {
			return err
		}
		if _, err := wtx.Exec(
			ctx,
			`insert items [{ id = 11, code = "partial" }, { id = 12, code = "keep" }]`,
		); !errors.Is(err, db.ErrUniqueViolation) {
			t.Fatalf("tx failing insert err = %v, want ErrUniqueViolation", err)
		}
		if _, err := wtx.Exec(ctx, `insert items [{ id = 13, code = "after" }]`); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := count(); got != 3 {
		t.Fatalf("count after explicit tx partial rollback = %d, want 3 (rows 1, 10, 13)", got)
	}
}
