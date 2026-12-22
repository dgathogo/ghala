package db

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/vfs"
)

func openInternalTestEngine(t *testing.T, opts Options) *Engine {
	t.Helper()
	if opts.FS == nil && opts.EmbedFS == nil {
		opts.FS = vfs.NewMemFS()
	}
	eng, err := Open(t.Context(), "internal.db", opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func countTableRows(t *testing.T, eng *Engine, tbl string) int {
	t.Helper()
	rows, err := eng.Query(t.Context(), "from "+tbl)
	if err != nil {
		t.Fatalf("Query(%s): %v", tbl, err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return n
}

func TestMultiStmt_DoesNotPoisonPlanCache(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{PlanCacheSize: 16})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}

	sess := eng.NewSession()
	defer func() { _ = sess.Close() }()

	// Execute a multi-statement script ending in a pipeline twice.
	// It must NOT cache only the trailing pipeline under the full query string.
	script := `begin; insert t [ { id = 1 } ]; commit; from t`
	r1, _, err := sess.Execute(ctx, script)
	if err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	if r1 != nil {
		_ = r1.Close()
	}
	// Second run must actually attempt the insert again and fail with ErrUniqueViolation
	// instead of hitting a poisoned plan cache that skips begin/insert/commit.
	r2, _, err := sess.Execute(ctx, script)
	if r2 != nil {
		_ = r2.Close()
	}
	if !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("second Execute err = %v, want ErrUniqueViolation (plan cache must not skip DML)", err)
	}
}

func TestParamIndex_MaxBoundRejected(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{
		`from t | filter id == $9223372036854775807`,
		`from t | filter id == $999999999`,
		`from t | filter id == $65536`,
		`backup to $9223372036854775807`,
	} {
		if _, err := eng.Query(ctx, q); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Query(%q) err = %v, want ErrInvalidArgument", q, err)
		}
	}
	// Exact upper bound $65535 parses cleanly (fails only on missing arg count).
	if _, err := prql.ParseStatements(`from t | filter id == $65535`); err != nil {
		t.Fatalf("ParseStatements($65535) failed unexpectedly: %v", err)
	}

	var spec stmtParamSpec
	if err := spec.record(prql.MaxParamIndex+1, ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("spec.record(max+1) err = %v, want ErrInvalidArgument", err)
	}
}

func TestMultiStmt_PrevalidatesNamedParamsBeforeMutation(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}

	script := `insert t [ { id = 1 } ]; from t | filter id == $x`
	badArgs := []any{NamedParam{Name: "x", Value: 1}, NamedParam{Name: "typo", Value: 2}}

	if _, err := eng.Exec(ctx, script, badArgs...); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Engine.Exec err = %v, want ErrInvalidArgument", err)
	}
	if n := countTableRows(t, eng, "t"); n != 0 {
		t.Fatalf("Engine.Exec leaked write before NamedParam check: rows=%d", n)
	}

	sess := eng.NewSession()
	defer func() { _ = sess.Close() }()
	if _, _, err := sess.Execute(ctx, script, badArgs...); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Session.Execute err = %v, want ErrInvalidArgument", err)
	}
	if n := countTableRows(t, eng, "t"); n != 0 {
		t.Fatalf("Session.Execute leaked write before NamedParam check: rows=%d", n)
	}

	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()
	if _, err := wtx.Exec(ctx, script, badArgs...); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WriteTx.Exec err = %v, want ErrInvalidArgument", err)
	}
	r, err := wtx.Query(ctx, `from t`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r.Next() {
		n++
	}
	_ = r.Close()
	if n != 0 {
		t.Fatalf("WriteTx.Exec leaked staged write before NamedParam check: rows=%d", n)
	}
	_ = wtx.Rollback()

	// F-string interpolated named param in multi-statement script must be accepted.
	fScript := `insert t [ { id = 2 } ]; from t | select { s = f"hello {$name}" }`
	fRows, err := eng.Query(ctx, fScript, NamedParam{Name: "name", Value: "world"})
	if err != nil {
		t.Fatalf("f-string multi-stmt NamedParam rejected: %v", err)
	}
	if !fRows.Next() {
		t.Fatal("expected 1 row from f-string multi-stmt script")
	}
	var got string
	if err := fRows.Scan(&got); err != nil {
		_ = fRows.Close()
		t.Fatal(err)
	}
	_ = fRows.Close()
	if got != "hello world" {
		t.Fatalf("got %q, want %q", got, "hello world")
	}

	// Extra typo NamedParam with in-script let must still fail before mutation.
	letScript := `let x = 3; insert t [ { id = x } ]; from t | filter id == x`
	if _, err := eng.Exec(
		ctx, letScript, NamedParam{Name: "typo", Value: 1},
	); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("let+typo err = %v, want ErrInvalidArgument", err)
	}
	if n := countTableRows(t, eng, "t"); n != 1 {
		t.Fatalf("let+typo leaked write: rows=%d, want 1", n)
	}
}

func TestStatelessScript_TrailingBeginRollsBackPrecedingWrites(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, "insert t [ { id = 1 } ];\nbegin"); !errors.Is(err, ErrTxState) {
		t.Fatalf("err = %v, want ErrTxState", err)
	}
	if n := countTableRows(t, eng, "t"); n != 0 {
		t.Fatalf("preceding insert was committed despite trailing begin: rows=%d", n)
	}
}

func TestStatelessScript_PreservesShadowingLetAcrossCheckpoint(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(
		ctx,
		`create table t { id = int primary_key, a = int }; insert t [ { id = 1, a = 1 } ];`,
	); err != nil {
		t.Fatal(err)
	}
	script := `
		let x = 1;
		let x = (from t | select { a });
		alter table t rename column a to b;
		checkpoint;
		from t | filter id == x
	`
	if rows, err := eng.Query(ctx, script); err == nil {
		_ = rows.Close()
		t.Fatal("expected error when shadowing let references renamed column across checkpoint, got nil")
	}
}

func TestSession_ClearsWriteTxOnCommitAndRollbackError(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	sess := eng.NewSession()
	defer func() { _ = sess.Close() }()

	if _, _, err := sess.Execute(ctx, `begin; insert t [ { id = 1 } ];`); err != nil {
		t.Fatal(err)
	}
	parsed, err := prql.ParseStatements(`commit`)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := sess.stepInWriteTx(
		cctx, `commit`, parsed, 0, parsedArgs{}, false, nil,
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("commit with canceled ctx err = %v, want context.Canceled", err)
	}
	if inTx, readOnly := sess.InTx(); inTx || readOnly {
		t.Fatalf("InTx after failed commit = (%v, %v), want (false, false)", inTx, readOnly)
	}
	if n := countTableRows(t, eng, "t"); n != 0 {
		t.Fatalf("expected rolled-back insert, got %d rows", n)
	}

	// Also verify rollback error branch clears s.wtx.
	if _, _, err := sess.Execute(ctx, `begin`); err != nil {
		t.Fatal(err)
	}
	rbParsed, err := prql.ParseStatements(`rollback`)
	if err != nil {
		t.Fatal(err)
	}
	origWtx := sess.wtx
	origWtx.managed = true // force s.wtx.Rollback() to return ErrTxState
	if _, _, _, err := sess.stepInWriteTx(
		ctx, `rollback`, rbParsed, 0, parsedArgs{}, false, nil,
	); !errors.Is(err, ErrTxState) {
		origWtx.managed = false
		_ = origWtx.Rollback()
		t.Fatalf("rollback error = %v, want ErrTxState", err)
	}
	origWtx.managed = false
	_ = origWtx.Rollback()
	if inTx, readOnly := sess.InTx(); inTx || readOnly {
		t.Fatalf("InTx after failed rollback = (%v, %v), want (false, false)", inTx, readOnly)
	}
}

func TestWriteTx_RejectsReservedBatchSavepointAndManagedGuards(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}

	err := eng.Update(ctx, func(wtx *WriteTx) error {
		for _, name := range []string{"__ghala_batch_1", "__GHALA_BATCH_99"} {
			if err := wtx.Savepoint(ctx, name); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Savepoint(%q) err = %v, want ErrInvalidArgument", name, err)
			}
			if err := wtx.RollbackTo(ctx, name); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("RollbackTo(%q) err = %v, want ErrInvalidArgument", name, err)
			}
			if err := wtx.ReleaseSavepoint(name); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("ReleaseSavepoint(%q) err = %v, want ErrInvalidArgument", name, err)
			}
		}
		if err := wtx.Commit(ctx); !errors.Is(err, ErrTxState) {
			t.Fatalf("managed Commit err = %v, want ErrTxState", err)
		}
		if err := wtx.Rollback(); !errors.Is(err, ErrTxState) {
			t.Fatalf("managed Rollback err = %v, want ErrTxState", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Fatal WriteTx.Commit error releases the write gate so subsequent writers succeed.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wtx.Exec(ctx, `insert t [ { id = 10 } ]`); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := wtx.Commit(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("fatal Commit err = %v, want context.Canceled", err)
	}
	if _, err := eng.Exec(ctx, `insert t [ { id = 11 } ]`); err != nil {
		t.Fatalf("subsequent writer blocked after failed Commit: %v", err)
	}
	if n := countTableRows(t, eng, "t"); n != 1 {
		t.Fatalf("row count = %d, want 1", n)
	}
}

func TestTryExecuteCached_ConcurrentWithDDL(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{PlanCacheSize: 32})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key, v = int };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `insert t [ { id = 1, v = 1 } ]`); err != nil {
		t.Fatal(err)
	}
	// Warm plan cache for both query and DML.
	if rows, err := eng.Query(ctx, `from t | filter id == 1`); err != nil {
		t.Fatal(err)
	} else {
		_ = rows.Close()
	}
	if _, err := eng.Exec(ctx, `from t | filter id == 1 | update { v = 2 }`); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if rows, err := eng.Query(ctx, `from t | filter id == 1`); err == nil {
						for rows.Next() {
						}
						_ = rows.Close()
					}
					_, _ = eng.Exec(ctx, `from t | filter id == 1 | update { v = v + 1 }`)
				}
			}
		})
	}

	for i := range 8 {
		col := fmt.Sprintf("c_%d", i)
		if _, err := eng.Exec(ctx, fmt.Sprintf(`alter table t add %s = int default 0`, col)); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("alter table add %s: %v", col, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestSession_ConcurrentExecuteInTxClose(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	sess := eng.NewSession()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				_, _ = sess.InTx()
				if r, _, err := sess.Execute(ctx, `from t`); err == nil && r != nil {
					_ = r.Close()
				}
			}
		})
	}
	wg.Go(func() {
		_ = sess.Close()
	})
	wg.Wait()
}
