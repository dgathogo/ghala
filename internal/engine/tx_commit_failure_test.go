package engine

// Contract tests for transaction commit failure.
//
// Semantics under test:
//   - A commit whose commit mark cannot be made durable ends the transaction
//     as a rollback. The caller receives the commit error; the write gate is
//     released, transaction accounting returns to zero, and the transaction's
//     in-memory mutations are undone. No commit outcome may leave the
//     database wedged with an unclosable transaction.
//   - The engine is fully usable afterwards: new transactions begin, mutate,
//     and commit, and a session heals when an implicitly-committing DDL's
//     commit fails.
//   - Characterization (recovery ambiguity): when the commit mark reaches the
//     log despite the reported failure, the recovery pipeline decides the
//     frames' fate — the test pins the observed outcome so the ambiguity is
//     explicit rather than silent.

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/wal"
)

var errInjectedCommitFailure = errors.New("injected commit failure")

// countQueryRows drains a query plan and returns the number of rows streamed.
func countQueryRows(t *testing.T, db *Database, ctx context.Context, query string) int {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()

	rows := 0
	for {
		if _, err := plan.Next(ctx); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("next: %v", err)
		}
		rows++
	}
	return rows
}

func TestTx_CommitFailure_EndsTransactionRolledBack(t *testing.T) {
	dir := t.TempDir()
	db, err := GetOrCreateWithOptions(filepath.Join(dir, "commit_fail.db"), Options{BusyTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, "insert t [ { id: 1 } ]"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	orig := writeCommitMark
	writeCommitMark = func(*wal.Writer, uint32) (uint64, error) { return 0, errInjectedCommitFailure }
	commitErr := tx.Commit()
	writeCommitMark = orig

	if !errors.Is(commitErr, errInjectedCommitFailure) {
		t.Fatalf("Commit error = %v, want the injected commit failure", commitErr)
	}
	if !tx.IsClosed() {
		t.Fatal("transaction still open after failed commit; there must be no unclosable state")
	}

	// Transaction accounting returns to zero, and the rollback is counted.
	if got := metricValue(t, db.Metrics(), "tx_active"); got != 0 {
		t.Fatalf("tx_active = %d after failed commit, want 0", got)
	}
	if got := metricValue(t, db.Metrics(), "tx_aborted_total"); got != 1 {
		t.Fatalf("tx_aborted_total = %d after failed commit, want 1 (the transaction ended rolled back)", got)
	}

	// The failed transaction's mutations are undone.
	if got := countQueryRows(t, db, ctx, "from t | select { id }"); got != 0 {
		t.Fatalf("rows visible after failed commit = %d, want 0 (mutations must be undone)", got)
	}

	// The write gate is released: a new transaction begins immediately (a
	// leaked gate would fail here with ErrDatabaseBusy after the timeout).
	tx2, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx after failed commit: %v", err)
	}
	if _, err := tx2.Exec(ctx, "insert t [ { id: 2 } ]"); err != nil {
		t.Fatalf("insert in new tx: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit new tx: %v", err)
	}
	if got := countQueryRows(t, db, ctx, "from t | select { id }"); got != 1 {
		t.Fatalf("rows after new tx commit = %d, want 1", got)
	}
}

func TestTx_CommitFailure_DDLImplicitCommitHeals(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "ddl_heal.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table a { id = int }"); err != nil {
		t.Fatalf("create table a: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, "insert a [ { id: 1 } ]"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// DDL auto-commits the open transaction first; that commit fails, so the
	// DDL never runs and the error propagates.
	orig := writeCommitMark
	writeCommitMark = func(*wal.Writer, uint32) (uint64, error) { return 0, errInjectedCommitFailure }
	_, ddlErr := tx.Exec(ctx, "create table b { id = int }")
	writeCommitMark = orig

	if !errors.Is(ddlErr, errInjectedCommitFailure) {
		t.Fatalf("DDL with failing implicit commit = %v, want the injected commit failure", ddlErr)
	}
	if !tx.IsClosed() {
		t.Fatal("transaction still open after failed implicit commit")
	}

	// The session heals to autocommit: plain statements work again.
	if _, err := db.Exec(ctx, "insert a [ { id: 2 } ]"); err != nil {
		t.Fatalf("autocommit insert after failed implicit commit: %v", err)
	}
	// The DDL never ran, so its table does not exist.
	if _, err := db.Exec(ctx, "insert b [ { id: 1 } ]"); err == nil {
		t.Fatal("insert into DDL's table succeeded; the failed DDL must not have created it")
	}
}

func TestTx_CommitMarkPersistedDespiteError_Characterization(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mark_persisted.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, "insert t [ { id: 1 } ]"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	orig := writeCommitMark
	writeCommitMark = func(w *wal.Writer, txID uint32) (uint64, error) {
		// The commit mark reaches the log (its own fsync succeeds here) while
		// the caller is still told the commit failed, as with an fsync fault.
		lsn, _ := w.WriteCommitMark(txID)
		return lsn, errInjectedCommitFailure
	}
	_ = tx.Commit()
	writeCommitMark = orig
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	got := countQueryRows(t, db2, ctx, "from t | select { id }")
	// Pinned outcome: the rollback wins. The undo stamps the reverted pages
	// newer than the failed transaction's frames, so the checkpoint images
	// written at close supersede the persisted commit mark at replay — memory
	// and disk agree that the transaction rolled back. Bounded caveat: a crash
	// after the failed commit but before the reverted images are captured
	// could still replay the frames; that ambiguity is inherent to a commit
	// whose fsync failed and is not resolvable here.
	if got != 0 {
		t.Fatalf("rows after reopen = %d, want 0 (pinned: rollback stamps supersede the commit mark)", got)
	}
}
