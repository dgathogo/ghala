package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Contract tests for the database concurrency model:
//
// - Single writer: at most one write transaction is active at a time. A second
//   BeginTx waits until the first commits or rolls back.
// - Busy timeout: a writer that cannot take the writer-serialization mutex
//   within the configured timeout fails with ErrDatabaseBusy, never a hang.
// - Autocommit mutations are writers too: an autocommit Exec waits for an open
//   transaction and fails with ErrDatabaseBusy past the timeout.
// - Staged isolation: a reader query started while a write transaction is open
//   completes without waiting and sees exactly the committed state - never the
//   transaction's staged rows. Readers wait only for a commit's apply burst.
// - A read query inside the write transaction itself must not deadlock: it
//   reads through the transaction's staged provider.

func openGateDB(t *testing.T, opts Options) (*Database, *Session, *Session) {
	t.Helper()
	db, err := GetOrCreateWithOptions(":memory:", opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db, db.NewSession(), db.NewSession()
}

func drainRows(t *testing.T, rows driver.Rows, want int) {
	t.Helper()
	count := 0
	var dest [1]driver.Value
	for {
		err := rows.Next(dest[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("rows.Next: %v", err)
		}
		count++
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if count != want {
		t.Fatalf("rows = %d, want %d", count, want)
	}
}

func TestWriteMu_OnlyOneWriteTxAtATime(t *testing.T) {
	db, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}

	// A second writer must wait, not interleave.
	acquired := make(chan error, 1)
	go func() {
		txB, err := db.BeginTx(ctx)
		if err != nil {
			acquired <- err
			return
		}
		acquired <- nil
		_ = txB.Rollback()
	}()

	select {
	case err := <-acquired:
		t.Fatalf("second BeginTx succeeded while the first was open: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit A: %v", err)
	}
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("second BeginTx after commit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second BeginTx never acquired the gate after the first committed")
	}
}

func TestWriteMu_BusyTimeoutReturnsErrDatabaseBusy(t *testing.T) {
	db, sessA, _ := openGateDB(t, Options{BusyTimeout: 50 * time.Millisecond})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	_, err = db.BeginTx(ctx)
	if !errors.Is(err, ErrDatabaseBusy) {
		t.Fatalf("BeginTx past busy timeout = %v, want ErrDatabaseBusy", err)
	}
}

func TestWriteMu_AutocommitWaitsForOpenTx(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{BusyTimeout: 50 * time.Millisecond})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}

	_, err = sessB.Exec(ctx, `insert t [ { id = 1 } ]`, nil)
	if !errors.Is(err, ErrDatabaseBusy) {
		t.Fatalf("autocommit insert during open tx = %v, want ErrDatabaseBusy", err)
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit A: %v", err)
	}
	if _, err := sessB.Exec(ctx, `insert t [ { id = 2 } ]`, nil); err != nil {
		t.Fatalf("autocommit insert after commit: %v", err)
	}
}

func TestGate_ReaderProceedsDuringWriteTx(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	if _, err := txA.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// A concurrent reader completes while the transaction is open and sees
	// exactly the committed state: staging never blocks readers and never
	// leaks staged rows to them.
	type result struct {
		count int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := sessB.Query(ctx, `from t`, nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		count := 0
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				done <- result{err: err}
				return
			}
			count++
		}
		_ = rows.Close()
		done <- result{count: count}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("reader during open write tx: %v", r.err)
		}
		if r.count != 0 {
			t.Fatalf("reader saw %d staged rows during the write tx, want 0", r.count)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader blocked for the whole write transaction")
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	rows, err := sessB.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("reader after commit: %v", err)
	}
	drainRows(t, rows, 1)
}

func TestGate_ReaderSeesNoRolledBackRows(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	if _, err := txA.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		rows, err := sessB.Query(ctx, `from t`, nil)
		if err != nil {
			done <- err
			return
		}
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				done <- err
				return
			}
		}
		_ = rows.Close()
		done <- nil
	}()

	time.Sleep(50 * time.Millisecond)
	if err := txA.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reader after rollback: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader never completed after the transaction rolled back")
	}

	// The rolled-back row must not be visible after the reader proceeds.
	rows, err := sessB.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query after rollback: %v", err)
	}
	drainRows(t, rows, 0)
}

func TestGate_QueryInsideTxDoesNotDeadlock(t *testing.T) {
	_, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	// The transaction holds writerMu; its own read query must stream
	// without blocking.
	finished := make(chan error, 1)
	go func() {
		rows, err := sessA.Query(ctx, `from t`, nil)
		if err != nil {
			finished <- err
			return
		}
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				finished <- err
				return
			}
		}
		_ = rows.Close()
		finished <- nil
	}()

	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("query inside tx: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("query inside the write transaction deadlocked on the read gate")
	}
}

func TestWriteGate_AcquireReadWhileHoldingWriteNeverDeadlocks(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		var busyCount atomic.Int32
		g := &writeGate{
			onBusy: func() { busyCount.Add(1) },
		}

		releaseWrite, err := g.acquireWrite(time.Second)
		if err != nil {
			t.Fatalf("acquireWrite: %v", err)
		}

		_, err = g.acquireReadContext(context.Background(), 25*time.Millisecond)
		if !errors.Is(err, ErrDatabaseBusy) {
			t.Fatalf("acquireReadContext while holding write = %v, want ErrDatabaseBusy", err)
		}
		if busyCount.Load() != 1 {
			t.Fatalf("onBusy count = %d, want 1", busyCount.Load())
		}

		releaseWrite()

		releaseRead, err := g.acquireReadContext(context.Background(), time.Second)
		if err != nil {
			t.Fatalf("acquireReadContext after releaseWrite: %v", err)
		}
		releaseRead()
	})

	t.Run("context cancel", func(t *testing.T) {
		g := &writeGate{}
		releaseWrite, err := g.acquireWrite(time.Second)
		if err != nil {
			t.Fatalf("acquireWrite: %v", err)
		}
		defer releaseWrite()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = g.acquireReadContext(ctx, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("acquireReadContext canceled = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("acquireReadContext took %v, expected prompt ctx cancel", elapsed)
		}

		canceledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		if _, err := g.acquireReadContext(canceledCtx, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("acquireReadContext pre-canceled = %v, want context.Canceled", err)
		}
	})
}

func TestWriteGate_ReentrantReadBehindWaitingWriterNeverDeadlocks(t *testing.T) {
	g := &writeGate{}
	releaseRead1, err := g.acquireReadContext(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("acquireReadContext #1: %v", err)
	}

	writerDone := make(chan error, 1)
	go func() {
		relW, werr := g.acquireWriteContext(context.Background(), 2*time.Second)
		if werr != nil {
			writerDone <- werr
			return
		}
		relW()
		writerDone <- nil
	}()

	deadline := time.Now().Add(time.Second)
	for {
		g.mu.Lock()
		waiting := g.waitingWriters
		g.mu.Unlock()
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			releaseRead1()
			t.Fatal("writer never registered in waitingWriters")
		}
		time.Sleep(time.Millisecond)
	}

	// Re-acquiring read while holding read #1 behind a waiting writer must
	// respect both timeout and context cancellation rather than hanging.
	if _, err := g.acquireReadContext(context.Background(), 20*time.Millisecond); !errors.Is(err, ErrDatabaseBusy) {
		releaseRead1()
		t.Fatalf("reentrant acquireReadContext timeout = %v, want ErrDatabaseBusy", err)
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := g.acquireReadContext(shortCtx, 2*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		releaseRead1()
		t.Fatalf("reentrant acquireReadContext ctx = %v, want context.DeadlineExceeded", err)
	}

	releaseRead1()

	select {
	case werr := <-writerDone:
		if werr != nil {
			t.Fatalf("waiting writer failed: %v", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting writer did not complete after read #1 released")
	}
}

func TestEngine_WriterTxOperationsNeverSelfDeadlock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "writer_ops.db")
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sess := db.NewSession()
	defer func() { _ = sess.Close() }()

	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := sess.Exec(ctx, `insert t [ { id = 1, v = "a" } ]`, nil); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// Query inside open write tx must see staged row without self-deadlock.
	rows, err := sess.Query(ctx, `from t | sort { id } | select { id }`, nil)
	if err != nil {
		t.Fatalf("query in tx: %v", err)
	}
	drainRows(t, rows, 1)

	// INSERT ... RETURNING inside open write tx must work without self-deadlock.
	retRows, err := sess.Query(ctx, `insert t [ { id = 2, v = "b" } ] returning { id }`, nil)
	if err != nil {
		t.Fatalf("insert returning in tx: %v", err)
	}
	drainRows(t, retRows, 1)

	// Admin flush and checkpoint inside open write tx must not deadlock.
	if _, err := sess.Exec(ctx, `flush`, nil); err != nil {
		t.Fatalf("flush in tx: %v", err)
	}
	if _, err := sess.Exec(ctx, `checkpoint`, nil); err != nil {
		t.Fatalf("checkpoint in tx: %v", err)
	}

	// Backup inside an active tx is rejected cleanly before locking.
	snapArg := []driver.NamedValue{{Ordinal: 1, Value: filepath.Join(t.TempDir(), "snap.db")}}
	if _, err := sess.Exec(ctx, `backup to $1`, snapArg); !errors.Is(err, ErrTransactionActive) {
		t.Fatalf("backup in tx = %v, want ErrTransactionActive", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	committed = true

	finalRows, err := sess.Query(ctx, `from t | sort { id } | select { id }`, nil)
	if err != nil {
		t.Fatalf("query after commit: %v", err)
	}
	drainRows(t, finalRows, 2)
}

func TestEngine_AdversarialSameGoroutineReadStreamAndWriteCommit(t *testing.T) {
	t.Run("same_goroutine_times_out_busy", func(t *testing.T) {
		_, sessA, sessB := openGateDB(t, Options{BusyTimeout: 60 * time.Millisecond})

		ctx := context.Background()
		if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Open a read stream on sessA and intentionally keep it open (holding shared writeGate).
		openRows, err := sessA.Query(ctx, `from t`, nil)
		if err != nil {
			t.Fatalf("open read stream: %v", err)
		}
		defer func() { _ = openRows.Close() }()

		// Same-goroutine write commit on sessB must time out with ErrDatabaseBusy instead of hanging.
		if _, err := sessB.Exec(ctx, `insert t [ { id = 2 } ]`, nil); !errors.Is(err, ErrDatabaseBusy) {
			t.Fatalf("write while read stream open = %v, want ErrDatabaseBusy", err)
		}
	})

	t.Run("queued_writer_cancels_new_reader_then_commits_on_close", func(t *testing.T) {
		db, sessA, sessB := openGateDB(t, Options{BusyTimeout: 500 * time.Millisecond})

		ctx := context.Background()
		if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}

		openRows, err := sessA.Query(ctx, `from t`, nil)
		if err != nil {
			t.Fatalf("open read stream: %v", err)
		}

		writerDone := make(chan error, 1)
		go func() {
			_, werr := sessB.Exec(ctx, `insert t [ { id = 3 } ]`, nil)
			writerDone <- werr
		}()

		deadline := time.Now().Add(time.Second)
		for {
			db.gate.mu.Lock()
			waiting := db.gate.waitingWriters
			db.gate.mu.Unlock()
			if waiting > 0 {
				break
			}
			if time.Now().After(deadline) {
				_ = openRows.Close()
				t.Fatal("writer never queued on writeGate")
			}
			time.Sleep(time.Millisecond)
		}

		shortCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if _, err := sessA.Query(shortCtx, `from t`, nil); !errors.Is(err, context.DeadlineExceeded) {
			_ = openRows.Close()
			t.Fatalf("reader behind waiting writer = %v, want context.DeadlineExceeded", err)
		}

		if err := openRows.Close(); err != nil {
			t.Fatalf("close openRows: %v", err)
		}
		if werr := <-writerDone; werr != nil {
			t.Fatalf("queued writer after closing rows: %v", werr)
		}
		if _, err := sessB.Exec(ctx, `insert t [ { id = 4 } ]`, nil); err != nil {
			t.Fatalf("write after rows closed: %v", err)
		}
	})
}

func TestGate_PreCanceledContextUncontendedAndContendedAdminPaths(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gate_paths.db")
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 60 * time.Millisecond})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Pre-canceled contexts must fail fast even when uncontended.
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()

	if _, err := db.writerMu.lock(canceledCtx, time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("uncontended writerLock.lock(canceled) = %v, want context.Canceled", err)
	}
	if _, err := db.gate.acquireWriteContext(canceledCtx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("uncontended acquireWriteContext(canceled) = %v, want context.Canceled", err)
	}
	if err := db.backupToContext(canceledCtx, filepath.Join(dir, "never.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("uncontended backupToContext(canceled) = %v, want context.Canceled", err)
	}

	// Pin shared gate + queue a writer so subsequent acquireReadContext paths contend.
	relR, err := db.gate.acquireReadContext(ctx, time.Second)
	if err != nil {
		t.Fatalf("acquireReadContext: %v", err)
	}
	writerDone := make(chan error, 1)
	go func() {
		relW, werr := db.gate.acquireWriteContext(ctx, 400*time.Millisecond)
		if werr == nil {
			relW()
		}
		writerDone <- werr
	}()
	deadline := time.Now().Add(time.Second)
	for {
		db.gate.mu.Lock()
		waiting := db.gate.waitingWriters
		db.gate.mu.Unlock()
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			relR()
			t.Fatal("writer never queued on writeGate")
		}
		time.Sleep(time.Millisecond)
	}

	// Admin checkpoint honors short ctx and also surfaces ErrDatabaseBusy when busy timeout fires.
	sess := db.NewSession()
	defer func() { _ = sess.Close() }()
	shortCtx, cancelShort := context.WithTimeout(ctx, 15*time.Millisecond)
	defer cancelShort()
	if _, err := sess.Exec(shortCtx, `checkpoint`, nil); !errors.Is(err, context.DeadlineExceeded) {
		relR()
		t.Fatalf("checkpoint(shortCtx) = %v, want context.DeadlineExceeded", err)
	}
	if _, err := sess.Exec(ctx, `checkpoint`, nil); !errors.Is(err, ErrDatabaseBusy) {
		relR()
		t.Fatalf("checkpoint(busyTimeout) = %v, want ErrDatabaseBusy", err)
	}
	if _, err := sess.Exec(canceledCtx, `flush`, nil); !errors.Is(err, context.Canceled) {
		relR()
		t.Fatalf("flush(canceledCtx) = %v, want context.Canceled", err)
	}
	if _, err := sess.Query(canceledCtx, `insert t [ { id = 99 } ]`, nil); !errors.Is(err, context.Canceled) {
		relR()
		t.Fatalf("queryReturning/insert(canceledCtx) = %v, want context.Canceled", err)
	}
	if n, lid, err := db.ExecStatements(shortCtx, nil, `insert t [ { id = 100 } ]`, nil); !errors.Is(
		err, context.DeadlineExceeded,
	) || n != 0 || lid != 0 {
		relR()
		t.Fatalf("ExecStatements(shortCtx) = (%d, %d, %v), want (0, 0, DeadlineExceeded)", n, lid, err)
	}
	if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrDatabaseBusy) {
		relR()
		t.Fatalf("VerifyIntegrity while writer queued = %v, want ErrDatabaseBusy", err)
	}

	relR()
	if werr := <-writerDone; werr != nil {
		t.Fatalf("queued writer: %v", werr)
	}
}

func TestClose_InterruptsBlockedBackgroundCheckpointImmediately(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "close_bg.db")
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 4 * time.Second})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		_ = db.Close()
		t.Fatalf("create: %v", err)
	}

	// Block writeGate so passive checkpoint's acquireCheckpointSnapPassive blocks waiting for reader gate.
	relR, err := db.gate.acquireReadContext(ctx, time.Second)
	if err != nil {
		_ = db.Close()
		t.Fatalf("acquireReadContext: %v", err)
	}
	writerDone := make(chan struct{})
	go func() {
		relW, werr := db.gate.acquireWriteContext(ctx, 300*time.Millisecond)
		if werr == nil {
			relW()
		}
		close(writerDone)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		db.gate.mu.Lock()
		waiting := db.gate.waitingWriters
		db.gate.mu.Unlock()
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			relR()
			t.Fatal("writer never queued")
		}
		time.Sleep(time.Millisecond)
	}

	bgDone := make(chan struct{})
	go func() {
		rel, ok := db.acquireCheckpointSnapPassive()
		if ok {
			rel()
		}
		close(bgDone)
	}()

	time.Sleep(15 * time.Millisecond)
	closeStart := time.Now()
	if err := db.Close(); err != nil {
		relR()
		t.Fatalf("Close: %v", err)
	}
	elapsed := time.Since(closeStart)
	<-bgDone
	relR()
	<-writerDone
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("db.Close took %v, expected immediate cancellation of passive checkpoint wait", elapsed)
	}
}

func TestWriteGate_ConcurrentRaceStress(t *testing.T) {
	var gate writeGate
	const workers = 6
	const iters = 40
	errCh := make(chan error, workers*iters)

	start := make(chan struct{})
	done := make(chan struct{}, workers)
	for g := range workers {
		go func(id int) {
			defer func() { done <- struct{}{} }()
			<-start
			for i := range iters {
				ctx := context.Background()
				var cancel context.CancelFunc
				if (id+i)%5 == 0 {
					ctx, cancel = context.WithTimeout(ctx, 2*time.Millisecond)
				}
				var rel func()
				var err error
				if (id+i)%3 == 0 {
					rel, err = gate.acquireWriteContext(ctx, 10*time.Millisecond)
				} else {
					rel, err = gate.acquireReadContext(ctx, 10*time.Millisecond)
				}
				if cancel != nil {
					cancel()
				}
				if err != nil {
					if !errors.Is(err, ErrDatabaseBusy) &&
						!errors.Is(err, context.DeadlineExceeded) &&
						!errors.Is(err, context.Canceled) {
						errCh <- err
					}
					continue
				}
				rel()
			}
		}(g)
	}
	close(start)
	for range workers {
		<-done
	}
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected writeGate error: %v", err)
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.readers != 0 || gate.writer || gate.waitingWriters != 0 {
		t.Fatalf("gate leaked state: readers=%d writer=%v waitingWriters=%d",
			gate.readers, gate.writer, gate.waitingWriters)
	}
}

func TestBackup_HonorsContextCancelWhileWriterHeld(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "backup_ctx.db")
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sessA := db.NewSession()
	defer func() { _ = sessA.Close() }()
	sessB := db.NewSession()
	defer func() { _ = sessB.Close() }()

	tx, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	backupCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = sessB.Exec(backupCtx, `backup to $1`, []driver.NamedValue{
		{Ordinal: 1, Value: filepath.Join(dir, "snap.db")},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("backup with held writer = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("backup waited %v instead of honoring 30ms context", elapsed)
	}
}
