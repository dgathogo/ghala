package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract tests for staged-write transactions:
//
// - A write transaction no longer blocks readers: a query from another
//   session completes while the transaction is open, and sees only committed
//   rows. Readers wait only for a commit's apply burst.
// - The writer's own session reads its staged rows (read-your-own-writes):
//   queries inside the transaction see staged inserts, updates, and deletes.
// - Rollback discards the staged workspace: no residue in the committed
//   table, and the writer slot is free immediately.
// - Commit applies the staged operations and makes them durable across
//   reopen; a failed commit ends the transaction as a rollback with the
//   staged work discarded, releases the writer slot, and leaves the engine
//   usable.
// - The staged-row limit is a hard error: a transaction whose staged rows
//   exceed the configured limit fails the statement instead of growing
//   without bound.
// - An autocommit statement is atomic: a multi-row insert whose later row
//   violates a constraint applies nothing.

func stagedTxOpen(t *testing.T) (*Database, context.Context) {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "staged_tx.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, context.Background()
}

func stagedTxSeed(t *testing.T, db *Database, ctx context.Context) {
	t.Helper()
	if _, err := db.Exec(ctx, "create table t { id = int, s = text }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert t [{ id = 1, s = "one" }, { id = 2, s = "two" }]`,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func queryIDText(t *testing.T, db *Database, ctx context.Context, query string) [][2]any {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()
	var rows [][2]any
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		rows = append(rows, [2]any{tup.Values[0], tup.Values[1]})
	}
	return rows
}

func TestStagedTx_ReaderProceedsDuringWriteTx(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [{ id = 3, s = "staged" }]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	// A reader from another session must complete while the transaction is
	// still open, and must not observe the staged row.
	type readResult struct {
		ids []int64
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		plan, err := db.Query(ctx, "from t")
		if err != nil {
			done <- readResult{err: err}
			return
		}
		var ids []int64
		for {
			tup, err := plan.Next(ctx)
			if err != nil {
				break
			}
			ids = append(ids, tup.Values[0].(int64))
		}
		_ = plan.Close()
		done <- readResult{ids: ids}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("concurrent reader: %v", r.err)
		}
		if len(r.ids) != 2 {
			t.Fatalf("concurrent reader saw %v, want only the committed rows", r.ids)
		}
	case <-time.After(2 * time.Second):
		t.Fatal(
			"reader blocked for the whole write transaction; staged writes must not block readers",
		)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if rows := queryIDText(t, db, ctx, "from t"); len(rows) != 3 {
		t.Fatalf("post-commit rows = %v, want the staged row applied", rows)
	}
}

func TestStagedTx_ReadYourOwnWrites(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	sess := db.NewSession()
	defer func() { _ = sess.Close() }()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}

	if _, err := sess.Exec(ctx, `insert t [{ id = 3, s = "staged" }]`, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if _, err := sess.Exec(
		ctx,
		`from t | filter id == 2 | update { s = "renamed" }`,
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, err := sess.Exec(ctx, `from t | filter id == 1 | delete`, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}

	// The transaction's own queries see the staged state.
	rows, err := sess.Query(ctx, "from t", nil)
	if err != nil {
		t.Fatalf("tx query: %v", err)
	}
	dest := make([]driver.Value, 2)
	var got [][2]any
	for {
		if err := rows.Next(dest); err != nil {
			break
		}
		got = append(got, [2]any{dest[0], dest[1]})
	}
	_ = rows.Close()
	if len(got) != 2 ||
		got[0][0] != int64(2) || got[0][1] != "renamed" ||
		got[1][0] != int64(3) || got[1][1] != "staged" {
		t.Fatalf("tx query rows = %v, want the staged state", got)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	committed := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(committed) != 2 || committed[0][0] != int64(2) || committed[0][1] != "renamed" ||
		committed[1][0] != int64(3) {
		t.Fatalf("post-commit rows = %v, want the staged state applied", committed)
	}
}

func TestStagedTx_RollbackDiscards(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [{ id = 3, s = "staged" }]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if _, err := tx.Exec(ctx, `from t | filter id == 1 | update { s = "renamed" }`); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, err := tx.Exec(ctx, `from t | filter id == 2 | delete`); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	got := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(got) != 2 || got[0][0] != int64(1) || got[1][0] != int64(2) {
		t.Fatalf("post-rollback rows = %v, want the untouched committed state", got)
	}

	// The writer slot is free immediately.
	if _, err := db.BeginTx(ctx); err != nil {
		t.Fatalf("begin after rollback: %v", err)
	}
}

func TestStagedTx_CommitDurability(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [{ id = 3, s = "three" }]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if _, err := tx.Exec(ctx, `from t | filter id == 1 | update { s = "renamed" }`); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, err := tx.Exec(ctx, `from t | filter id == 2 | delete`); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Reopen: the applied state is durable.
	path := db.path
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	got := queryIDText(t, db2, ctx, "from t | sort { id }")
	if len(got) != 2 ||
		got[0][0] != int64(1) || got[0][1] != "renamed" ||
		got[1][0] != int64(3) || got[1][1] != "three" {
		t.Fatalf("reopened rows = %v, want the committed state", got)
	}
}

func TestStagedTx_CommitFailureRevertsAndReleases(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [{ id = 3, s = "staged" }]`); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	commitErr := errors.New("injected commit failure")
	origCommit := writeCommitMark
	writeCommitMark = func(*wal.Writer, uint32) (uint64, error) { return 0, commitErr }
	defer func() { writeCommitMark = origCommit }()

	if err := tx.Commit(); !errors.Is(err, commitErr) {
		t.Fatalf("commit err = %v, want the injected failure", err)
	}

	// The transaction ended as a rollback: the staged work is discarded, the
	// writer slot is free, and the engine is usable.
	got := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(got) != 2 || got[0][0] != int64(1) || got[1][0] != int64(2) {
		t.Fatalf("rows after failed commit = %v, want the committed state", got)
	}
	tx2, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin after failed commit: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}

func TestStagedTx_WorkspaceLimit(t *testing.T) {
	dir := t.TempDir()
	db, err := GetOrCreateWithOptions(filepath.Join(dir, "limit.db"), Options{
		StagedRowLimit: 2,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	stagedTxSeed(t, db, ctx)

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for i := 3; i <= 4; i++ {
		if _, err := tx.Exec(ctx, `insert t [{ id = `+strconv.Itoa(i)+`, s = "x" }]`); err != nil {
			t.Fatalf("staged insert %d: %v", i, err)
		}
	}
	_, err = tx.Exec(ctx, `insert t [{ id = 5, s = "x" }]`)
	if !errors.Is(err, table.ErrWorkspaceFull) {
		t.Fatalf("err = %v, want table.ErrWorkspaceFull", err)
	}
	// The transaction is still usable and the rejected statement staged
	// nothing.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rows := queryIDText(t, db, ctx, "from t | sort { id }"); len(rows) != 2 {
		t.Fatalf("rows = %v, want the committed state", rows)
	}
}

func TestStagedTx_CommitWithOpenStreamDoesNotDeadlock(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	stagedTxSeed(t, db, ctx)

	sess := db.NewSession()
	defer func() { _ = sess.Close() }()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := sess.Exec(ctx, `insert t [{ id = 3, s = "staged" }]`, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	// Open a read stream and read only part of it, leaving its cursor holding
	// the table read lock. The commit's apply burst takes table write locks,
	// so the stream must be invalidated before the apply — a commit that
	// applied first would deadlock against its own open cursor.
	rows, err := sess.Query(ctx, "from t", nil)
	if err != nil {
		t.Fatalf("tx query: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("first row: %v", err)
	}

	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	select {
	case err := <-committed:
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("commit deadlocked against the transaction's own open read stream")
	}
	// The invalidated stream fails on its next read instead of streaming past
	// the transaction's end.
	if err := rows.Next(dest); !errors.Is(err, ErrRowsInvalidated) {
		t.Fatalf("next after commit = %v, want ErrRowsInvalidated", err)
	}
	_ = rows.Close()
}

func TestStagedTx_AutocommitStatementAtomicity(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	if _, err := db.Exec(ctx, "create table t { id = int primary_key, s = text }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [{ id = 1, s = "one" }]`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The third row duplicates a committed primary key, which the statement
	// layer checks per row: the whole statement must apply nothing.
	_, err := db.Exec(
		ctx,
		`insert t [{ id = 3, s = "a" }, { id = 4, s = "b" }, { id = 1, s = "dup" }]`,
	)
	if err == nil {
		t.Fatal("expected the duplicate primary key to fail the statement")
	}
	if rows := queryIDText(t, db, ctx, "from t | sort { id }"); len(rows) != 1 {
		t.Fatalf("rows after failed statement = %v, want nothing applied", rows)
	}
}

func TestStagedTx_StatementAtomicity_MidBatchInsertUniqueFailure(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	if _, err := db.Exec(ctx, "create table t { id = int, s = text }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, "create unique index idx_s on t { s }"); err != nil {
		t.Fatalf("create index: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = tx.Exec(ctx, `insert t [{ id = 1, s = "a" }, { id = 2, s = "b" }, { id = 3, s = "a" }]`)
	if err == nil {
		t.Fatal("expected unique violation on third row")
	}
	if !tx.ws.Empty() {
		t.Fatalf("failed statement left staged state in workspace: Empty()=false")
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rows := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(rows) != 0 {
		t.Fatalf("commit persisted rows from failed statement: %v", rows)
	}
}

func TestStagedTx_StatementAtomicity_MidBatchUpdateUniqueFailure(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	if _, err := db.Exec(ctx, "create table t { id = int, s = text }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [{ id = 1, s = "a" }, { id = 2, s = "b" }]`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := db.Exec(ctx, "create unique index idx_s on t { s }"); err != nil {
		t.Fatalf("create index: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = tx.Exec(ctx, `from t | update { s = "x" }`)
	if err == nil {
		t.Fatal("expected unique violation on second updated row")
	}
	if !tx.ws.Empty() {
		t.Fatalf("failed update left staged patches in workspace: Empty()=false")
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rows := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(rows) != 2 {
		t.Fatalf("row count changed: %v", rows)
	}
	for _, r := range rows {
		if r[1] == "x" {
			t.Fatalf("commit persisted patch from failed statement: %v", rows)
		}
	}
}

func TestStagedTx_MultiRowUniqueUpdate_Shift(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	if _, err := db.Exec(ctx, "create table t { id = int, s = int }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, "create unique index idx_s on t { s }"); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [{ id = 1, s = 1 }, { id = 2, s = 2 }]`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Shift s by 1: final state {2, 3} is unique.
	if _, err := tx.Exec(ctx, `from t | update { s = s + 1 }`); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rows := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(rows) != 2 || rows[0][1] != int64(2) || rows[1][1] != int64(3) {
		t.Fatalf("unexpected rows: %v", rows)
	}
}

func TestStagedTx_MultiRowUniqueUpdate_Swap(t *testing.T) {
	db, ctx := stagedTxOpen(t)
	if _, err := db.Exec(ctx, "create table t { id = int, s = int }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, "create unique index idx_s on t { s }"); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [{ id = 1, s = 1 }, { id = 2, s = 2 }]`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Swap s: row 1 gets 2, row 2 gets 1.
	if _, err := tx.Exec(ctx, `from t | update { s = 3 - s }`); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rows := queryIDText(t, db, ctx, "from t | sort { id }")
	if len(rows) != 2 || rows[0][1] != int64(2) || rows[1][1] != int64(1) {
		t.Fatalf("unexpected rows: %v", rows)
	}
}
