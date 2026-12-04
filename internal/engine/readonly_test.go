package engine

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
)

func seedReadOnlyTestDB(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()
	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items { id = int primary_key, name = text }`); err != nil {
		_ = db.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `create index items_name on items { name }`); err != nil {
		_ = db.Close()
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items [ { id = 1, name = "alpha" } ]`); err != nil {
		_ = db.Close()
		t.Fatalf("insert seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}
}

func TestReadOnlyOpen_MissingAndChmod0444WithUncheckpointedWAL(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.ghala")
	if _, err := GetOrCreateWithOptions(missing, Options{ReadOnly: true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing RO open = %v, want os.ErrNotExist", err)
	}

	dbPath := filepath.Join(dir, "ro_wal.ghala")
	seedReadOnlyTestDB(t, dbPath)

	// Re-open RW, commit a row via WAL, then deliberately close WITHOUT
	// checkpointing (simulating crash / uncheckpointed WAL) by holding activeTxs
	// or reopening after writing WAL frames directly via a copied WAL.
	ctx := context.Background()
	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items [ { id = 2, name = "beta" } ]`); err != nil {
		_ = db.Close()
		t.Fatalf("insert beta: %v", err)
	}
	// Copy base + WAL right before Close so WAL holds uncheckpointed committed frames.
	snapBase := filepath.Join(dir, "snap.ghala")
	snapWAL := snapBase + ".wal"
	baseBytes, err := os.ReadFile(dbPath)
	if err != nil {
		_ = db.Close()
		t.Fatalf("read base: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		_ = db.Close()
		t.Fatalf("read wal: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}
	if len(walBytes) == 0 {
		t.Fatal("expected non-empty WAL before close")
	}

	if err := os.WriteFile(snapBase, baseBytes, 0o444); err != nil {
		t.Fatalf("write snapBase: %v", err)
	}
	if err := os.WriteFile(snapWAL, walBytes, 0o444); err != nil {
		t.Fatalf("write snapWAL: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(snapBase, 0o600)
		_ = os.Chmod(snapWAL, 0o600)
	})

	ro, err := GetOrCreateWithOptions(snapBase, Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open RO on 0444+WAL: %v", err)
	}

	roSess := ro.NewSession()
	rows, err := roSess.Query(ctx, `from items | sort { id } | select { id, name }`, nil)
	if err != nil {
		_ = roSess.Close()
		_ = ro.Close()
		t.Fatalf("query RO: %v", err)
	}
	var got []int64
	for {
		var dest [2]driver.Value
		rerr := rows.Next(dest[:])
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = rows.Close()
			_ = roSess.Close()
			_ = ro.Close()
			t.Fatalf("rows.Next: %v", rerr)
		}
		got = append(got, dest[0].(int64))
	}
	_ = rows.Close()
	_ = roSess.Close()
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		_ = ro.Close()
		t.Fatalf("RO WAL overlay rows = %v, want [1 2]", got)
	}

	// All write/DDL/admin mutating ops fail with ErrReadOnly.
	for _, stmt := range []string{
		`insert items [ { id = 3, name = "gamma" } ]`,
		`from items | filter id == 1 | update { name = "x" }`,
		`from items | filter id == 1 | delete`,
		`create table other { id = int primary_key }`,
		`checkpoint`,
		`flush`,
		`backup to "` + filepath.Join(dir, "bkp.ghala") + `"`,
	} {
		if _, err := ro.Exec(ctx, stmt); !errors.Is(err, ErrReadOnly) {
			_ = ro.Close()
			t.Fatalf("Exec(%q) = %v, want ErrReadOnly", stmt, err)
		}
	}

	if err := ro.Close(); err != nil {
		t.Fatalf("close RO: %v", err)
	}

	afterBase, _ := os.ReadFile(snapBase)
	afterWAL, _ := os.ReadFile(snapWAL)
	if !bytes.Equal(baseBytes, afterBase) || !bytes.Equal(walBytes, afterWAL) {
		t.Fatal("read-only open/close modified base or WAL bytes on disk")
	}
}

func TestReadOnly_SameProcessMixedRWAndRO(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mixed.ghala")
	seedReadOnlyTestDB(t, dbPath)

	ctx := context.Background()

	// Case 1: RO opened first -> subsequent RW open fails with ErrDatabaseLocked.
	roFirst, err := GetOrCreateWithOptions(dbPath, Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open RO first: %v", err)
	}
	if rwAfter, werr := GetOrCreateWithOptions(dbPath, Options{}); !errors.Is(werr, ErrDatabaseLocked) {
		if rwAfter != nil {
			_ = rwAfter.Close()
		}
		_ = roFirst.Close()
		t.Fatalf("RW open while RO open = %v, want ErrDatabaseLocked", werr)
	}
	if err := roFirst.Close(); err != nil {
		t.Fatalf("close roFirst: %v", err)
	}

	// Case 2: RW opened first -> GetOrCreateWithOptions(ReadOnly:true) fails with
	// ErrDatabaseLocked (never hands back a writable *Database), while
	// NewReadOnlySession shares the live DB cleanly.
	rw, err := GetOrCreateWithOptions(dbPath, Options{})
	if err != nil {
		t.Fatalf("open RW: %v", err)
	}
	defer func() { _ = rw.Close() }()

	if leakedRW, rerr := GetOrCreateWithOptions(dbPath, Options{ReadOnly: true}); !errors.Is(rerr, ErrDatabaseLocked) {
		if leakedRW != nil {
			_ = leakedRW.Release()
		}
		t.Fatalf("GetOrCreateWithOptions(ReadOnly:true) while RW open = %v, want ErrDatabaseLocked", rerr)
	}

	roSess := rw.NewReadOnlySession()
	defer func() { _ = roSess.Close() }()

	if _, err := rw.Exec(ctx, `insert items [ { id = 2, name = "live" } ]`); err != nil {
		t.Fatalf("rw insert: %v", err)
	}

	rows, err := roSess.Query(ctx, `from items | sort { id } | select { id }`, nil)
	if err != nil {
		t.Fatalf("roSess query: %v", err)
	}
	drainRows(t, rows, 2)

	for _, bad := range []string{
		`insert items [ { id = 3, name = "nope" } ]`,
		`create table extra { id = int primary_key }`,
		`checkpoint`,
		`flush`,
	} {
		if _, err := roSess.Exec(ctx, bad, nil); !errors.Is(err, ErrReadOnly) {
			t.Fatalf("roSess.Exec(%q) = %v, want ErrReadOnly", bad, err)
		}
	}
	retQ := `insert items [ { id = 3, name = "nope" } ] returning { id }`
	if _, err := roSess.Query(ctx, retQ, nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("roSess.Query(returning) = %v, want ErrReadOnly", err)
	}
}

func TestReadOnlyTx_ConcurrencyGuardsAndNoSelfDeadlock(t *testing.T) {
	db, sessA, sessB := openGateDB(t, Options{BusyTimeout: 100 * time.Millisecond})
	ctx := context.Background()

	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Multiple concurrent RO transactions run in parallel under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			s := db.NewSession()
			defer func() { _ = s.Close() }()
			tx, err := s.BeginTxWithOptions(ctx, true)
			if err != nil {
				t.Errorf("BeginTxWithOptions RO: %v", err)
				return
			}
			rows, err := s.Query(ctx, `from t | select { id }`, nil)
			if err != nil {
				_ = tx.Rollback()
				t.Errorf("query in RO tx: %v", err)
				return
			}
			var dest [1]driver.Value
			for {
				if err := rows.Next(dest[:]); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					_ = rows.Close()
					_ = tx.Rollback()
					t.Errorf("rows.Next in RO tx: %v", err)
					return
				}
			}
			_ = rows.Close()
			if err := tx.Commit(); err != nil {
				t.Errorf("RO tx commit: %v", err)
			}
		})
	}
	wg.Wait()

	// Deadlock-prevention test: open RO tx on sessA, run query 1, start a writer
	// that blocks at Commit() (setting waitingWriters > 0), then run query 2
	// inside the SAME RO tx -> must reuse its held gate instead of deadlocking.
	roTx, err := sessA.BeginTxWithOptions(ctx, true)
	if err != nil {
		t.Fatalf("BeginTxWithOptions RO: %v", err)
	}

	r1, err := sessA.Query(ctx, `from t | select { id }`, nil)
	if err != nil {
		_ = roTx.Rollback()
		t.Fatalf("query 1 in RO tx: %v", err)
	}
	drainRows(t, r1, 1)

	// Writer starts and stages concurrently while RO tx is open, then waits in Commit().
	wTx, err := sessB.BeginTx(ctx)
	if err != nil {
		_ = roTx.Rollback()
		t.Fatalf("writer BeginTx while RO tx open: %v", err)
	}
	if _, err := sessB.Exec(ctx, `insert t [ { id = 2 } ]`, nil); err != nil {
		_ = wTx.Rollback()
		_ = roTx.Rollback()
		t.Fatalf("writer stage while RO tx open: %v", err)
	}

	commitErrCh := make(chan error, 1)
	go func() {
		// Wait briefly? No, Commit starts immediately and blocks on acquireWrite.
		// Bump busyTimeout temporarily? No, 100ms is plenty for query 2 below, or
		// better yet let's use a 500ms DB busyTimeout if needed; 100ms is fine
		// because query 2 finishes in <5ms.
		commitErrCh <- wTx.Commit()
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
			_ = roTx.Rollback()
			t.Fatal("writer never queued on writeGate")
		}
		time.Sleep(time.Millisecond)
	}

	// Query 2 inside the open RO tx MUST NOT block behind waitingWriters.
	r2, err := sessA.Query(ctx, `from t | select { id }`, nil)
	if err != nil {
		_ = roTx.Rollback()
		t.Fatalf("query 2 in RO tx behind waiting writer: %v", err)
	}
	drainRows(t, r2, 1) // serializable snapshot: does not see staged id=2

	// Rejects all mutating operations inside RO tx.
	for _, stmt := range []string{
		`insert t [ { id = 99 } ]`,
		`create table nope { id = int primary_key }`,
		`savepoint sp1`,
		`rollback to sp1`,
		`flush`,
		`checkpoint`,
	} {
		if _, err := sessA.Exec(ctx, stmt, nil); !errors.Is(err, ErrReadOnly) {
			_ = roTx.Rollback()
			t.Fatalf("Exec(%q) in RO tx = %v, want ErrReadOnly", stmt, err)
		}
	}
	if err := roTx.Savepoint("s"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("roTx.Savepoint = %v, want ErrReadOnly", err)
	}
	if err := roTx.RollbackTo("s"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("roTx.RollbackTo = %v, want ErrReadOnly", err)
	}

	// Open a stream and verify Commit invalidates it before releasing gate.
	r3, err := sessA.Query(ctx, `from t | select { id }`, nil)
	if err != nil {
		_ = roTx.Rollback()
		t.Fatalf("query 3 in RO tx: %v", err)
	}
	if err := roTx.Commit(); err != nil {
		_ = r3.Close()
		t.Fatalf("roTx.Commit: %v", err)
	}
	sessA.EndTx()
	var dest [1]driver.Value
	if err := r3.Next(dest[:]); !errors.Is(err, ErrRowsInvalidated) {
		_ = r3.Close()
		t.Fatalf("rows.Next after roTx.Commit = %v, want ErrRowsInvalidated", err)
	}
	_ = r3.Close()

	// Queued writer now finishes committing id=2.
	if cerr := <-commitErrCh; cerr != nil {
		t.Fatalf("writer Commit after RO tx closed: %v", cerr)
	}
	sessB.EndTx()

	r4, err := sessA.Query(ctx, `from t | sort { id } | select { id }`, nil)
	if err != nil {
		t.Fatalf("query after writer commit: %v", err)
	}
	drainRows(t, r4, 2)
}

func TestReadOnlyTx_AdversarialSameGoroutineAndImplicitBegin(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ro_adv.ghala")
	seedReadOnlyTestDB(t, dbPath)

	ctx := context.Background()

	// Adversarial same-goroutine RO Tx + RW commit fails with ErrDatabaseBusy.
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	sA := db.NewSession()
	sB := db.NewSession()

	roTx, err := sA.BeginTxWithOptions(ctx, true)
	if err != nil {
		t.Fatalf("BeginTxWithOptions RO: %v", err)
	}
	if _, err := sB.Exec(ctx, `insert items [ { id = 9, name = "blocked" } ]`, nil); !errors.Is(err, ErrDatabaseBusy) {
		_ = roTx.Rollback()
		_ = sA.Close()
		_ = sB.Close()
		_ = db.Close()
		t.Fatalf("same-goroutine write while RO tx open = %v, want ErrDatabaseBusy", err)
	}
	if err := roTx.Rollback(); err != nil {
		t.Fatalf("roTx.Rollback: %v", err)
	}
	_ = sA.Close()
	_ = sB.Close()
	_ = db.Close()

	// Re-open in pure RO mode and verify implicit RO tx via BeginTx and admin begin/commit/rollback.
	roDB, err := GetOrCreateWithOptions(dbPath, Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open RO: %v", err)
	}
	defer func() { _ = roDB.Close() }()

	if _, err := roDB.BeginTx(ctx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("roDB.BeginTx = %v, want ErrReadOnly", err)
	}

	roSess := roDB.NewSession()
	defer func() { _ = roSess.Close() }()

	implicitTx, err := roSess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("roSess.BeginTx implicit RO: %v", err)
	}
	if _, err := roSess.Exec(ctx, `insert items [ { id = 10, name = "x" } ]`, nil); !errors.Is(err, ErrReadOnly) {
		_ = implicitTx.Rollback()
		t.Fatalf("write in implicit RO tx = %v, want ErrReadOnly", err)
	}
	if err := implicitTx.Rollback(); err != nil {
		t.Fatalf("implicit RO tx rollback: %v", err)
	}
	roSess.EndTx()

	// Admin begin / commit / rollback on RO session.
	if _, err := roSess.Exec(ctx, `begin`, nil); err != nil {
		t.Fatalf("admin begin on RO session: %v", err)
	}
	if _, err := roSess.Exec(ctx, `insert items [ { id = 11, name = "y" } ]`, nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("insert after admin begin on RO = %v, want ErrReadOnly", err)
	}
	if _, err := roSess.Exec(ctx, `commit`, nil); err != nil {
		t.Fatalf("admin commit on RO session: %v", err)
	}

	// Single-call multi-statement bypass attempt after admin begin on RO session.
	if _, err := roSess.Exec(ctx, `begin`, nil); err != nil {
		t.Fatalf("admin begin 2 on RO session: %v", err)
	}
	if _, err := roSess.Exec(
		ctx,
		"commit\ninsert items [ { id = 12, name = \"bypass\" } ]",
		nil,
	); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("multi-stmt commit;insert on RO = %v, want ErrReadOnly", err)
	}
}

func TestReadOnlyTx_BlocksAdminCommitBypassAndUnblocksOnSessionCloseReset(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ro_bypass.ghala")
	seedReadOnlyTestDB(t, dbPath)

	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: 400 * time.Millisecond})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	// 1. API-opened RO Tx rejects admin commit/rollback and single/two-call bypasses.
	roTx, err := db.BeginReadOnlyTx(ctx)
	if err != nil {
		t.Fatalf("BeginReadOnlyTx: %v", err)
	}
	if _, err := roTx.Exec(ctx, "commit\ninsert items [ { id = 91, name = \"x\" } ]"); !errors.Is(err, ErrReadOnly) {
		_ = roTx.Rollback()
		t.Fatalf("single-call commit;insert on BeginReadOnlyTx = %v, want ErrReadOnly", err)
	}
	if _, err := roTx.Exec(ctx, "rollback\ndrop table items"); !errors.Is(err, ErrReadOnly) {
		_ = roTx.Rollback()
		t.Fatalf("single-call rollback;drop on BeginReadOnlyTx = %v, want ErrReadOnly", err)
	}
	if _, err := roTx.Exec(ctx, `commit`); !errors.Is(err, ErrReadOnly) {
		_ = roTx.Rollback()
		t.Fatalf("two-call commit on BeginReadOnlyTx = %v, want ErrReadOnly", err)
	}
	if _, err := roTx.Exec(ctx, `insert items [ { id = 92, name = "x" } ]`); !errors.Is(err, ErrReadOnly) {
		_ = roTx.Rollback()
		t.Fatalf("follow-up insert on BeginReadOnlyTx = %v, want ErrReadOnly", err)
	}
	if err := roTx.Rollback(); err != nil {
		t.Fatalf("roTx.Rollback: %v", err)
	}

	// 2. Session.Reset and Session.Close release unclosed RO Tx gate and unblock queued writers.
	sA := db.NewSession()
	sB := db.NewSession()
	defer func() { _ = sB.Close() }()

	if _, err := sA.BeginTxWithOptions(ctx, true); err != nil {
		_ = sA.Close()
		t.Fatalf("BeginTxWithOptions RO: %v", err)
	}
	writerDone := make(chan error, 1)
	go func() {
		_, werr := sB.Exec(ctx, `insert items [ { id = 101, name = "unblocked" } ]`, nil)
		writerDone <- werr
	}()
	time.Sleep(15 * time.Millisecond)
	if err := sA.Reset(); err != nil {
		_ = sA.Close()
		t.Fatalf("sA.Reset: %v", err)
	}
	if werr := <-writerDone; werr != nil {
		_ = sA.Close()
		t.Fatalf("writer blocked after Session.Reset: %v", werr)
	}

	if _, err := sA.BeginTxWithOptions(ctx, true); err != nil {
		_ = sA.Close()
		t.Fatalf("BeginTxWithOptions RO 2: %v", err)
	}
	writerDone2 := make(chan error, 1)
	go func() {
		_, werr := sB.Exec(ctx, `insert items [ { id = 102, name = "unblocked2" } ]`, nil)
		writerDone2 <- werr
	}()
	time.Sleep(15 * time.Millisecond)
	if err := sA.Close(); err != nil {
		t.Fatalf("sA.Close: %v", err)
	}
	if werr := <-writerDone2; werr != nil {
		t.Fatalf("writer blocked after Session.Close: %v", werr)
	}
}

func TestReadOnlyOpen_VerifyIntegrityConcurrentAndCorruptSlotZeroDiskWrite(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ro_wal_verify.ghala")
	ctx := context.Background()

	// Create multi-page DB, leave committed WAL uncheckpointed, and inject a corrupt slot.
	rw, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	if _, err := rw.Exec(ctx, `create table items { id = int primary_key, payload = text }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create: %v", err)
	}
	if _, err := rw.Exec(ctx, `create index items_id_payload on items { payload }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create index: %v", err)
	}
	pad := string(bytes.Repeat([]byte{'a'}, 1500))
	for i := 1; i <= 25; i++ {
		if _, err := rw.Exec(ctx, `insert items [ { id = $1, payload = $2 } ]`, i, pad); err != nil {
			_ = rw.Close()
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := rw.runForcedCheckpoint(); err != nil {
		_ = rw.Close()
		t.Fatalf("checkpoint: %v", err)
	}
	// Uncheckpointed WAL frame: insert row 26 + snapshot base/WAL before Close().
	if _, err := rw.Exec(ctx, `insert items [ { id = 26, payload = "wal_indexed_value" } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert 26: %v", err)
	}
	_ = rw.walWriter.Sync()

	snapBase := filepath.Join(dir, "snap.ghala")
	snapWAL := snapBase + ".wal"
	baseBytes, _ := os.ReadFile(dbPath)
	walBytes, _ := os.ReadFile(dbPath + ".wal")
	_ = rw.Close()

	// 1. VerifyIntegrity + concurrent index/scan queries under -race with tiny BufferPoolFrames=2.
	if err := os.WriteFile(snapBase, baseBytes, 0o444); err != nil {
		t.Fatalf("write snapBase: %v", err)
	}
	if err := os.WriteFile(snapWAL, walBytes, 0o444); err != nil {
		t.Fatalf("write snapWAL: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(snapBase, 0o600)
		_ = os.Chmod(snapWAL, 0o600)
	})

	ro, err := GetOrCreateWithOptions(snapBase, Options{ReadOnly: true, BufferPoolFrames: 2})
	if err != nil {
		t.Fatalf("open RO: %v", err)
	}
	rep, err := ro.VerifyIntegrity()
	if err != nil {
		_ = ro.Close()
		t.Fatalf("ro.VerifyIntegrity with uncheckpointed WAL: %v", err)
	}
	if rep.TablesChecked == 0 || rep.UnaccountedPages != 0 {
		_ = ro.Close()
		t.Fatalf("unexpected report: %+v", rep)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			s := ro.NewSession()
			defer func() { _ = s.Close() }()
			q := `from items | filter id == 26 | select { id, payload }`
			if g%2 == 1 {
				q = `from items | filter payload == "wal_indexed_value" | select { id }`
			}
			rows, qerr := s.Query(ctx, q, nil)
			if qerr != nil {
				t.Errorf("concurrent RO query %d: %v", g, qerr)
				return
			}
			defer func() { _ = rows.Close() }()
			var dest [2]driver.Value
			n := 0
			for {
				if rerr := rows.Next(dest[:]); errors.Is(rerr, io.EOF) {
					break
				} else if rerr != nil {
					t.Errorf("rows.Next: %v", rerr)
					return
				}
				n++
			}
			if n != 1 {
				t.Errorf("worker %d rows = %d, want 1", g, n)
			}
		})
	}
	wg.Wait()
	_ = ro.Close()

	// 2. Inject a corrupt slot on a heap page of a multi-page DB and verify RO scan forces eviction with 0 ErrReadOnly.
	corruptPath := filepath.Join(dir, "corrupt_slot.ghala")
	if err := os.WriteFile(corruptPath, baseBytes, 0o600); err != nil {
		t.Fatalf("write corruptPath: %v", err)
	}
	// Corrupt one record slot inside first user heap page (page 7+): pick first user page with valid slotted header & items.
	cData, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatalf("read corruptPath: %v", err)
	}
	mutated := false
	for pg := 7; (pg+1)*page.PageSize <= len(cData); pg++ {
		pgSlice := cData[pg*page.PageSize : (pg+1)*page.PageSize]
		sp, perr := page.WrapSlottedPageValue(pgSlice)
		if perr == nil && sp.PageType() == page.PageTypeHeap && sp.SlotCount() > 0 {
			rec, gerr := sp.Get(0)
			if gerr == nil && len(rec) > 2 {
				rec[0] = 0xFF
				rec[1] = 0xFF
				sp.StampChecksum()
				mutated = true
				break
			}
		}
	}
	if !mutated {
		t.Fatal("failed to locate heap slot to corrupt in fixture")
	}
	if err := os.WriteFile(corruptPath, cData, 0o444); err != nil {
		t.Fatalf("write corrupt 0444: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(corruptPath, 0o600) })

	roCorrupt, err := GetOrCreateWithOptions(corruptPath, Options{ReadOnly: true, BufferPoolFrames: 2})
	if err != nil {
		t.Fatalf("open RO on corrupt slot DB (BufferPoolFrames=2): %v", err)
	}
	defer func() { _ = roCorrupt.Close() }()
	cs := roCorrupt.NewSession()
	defer func() { _ = cs.Close() }()
	cRows, err := cs.Query(ctx, `from items | select { id }`, nil)
	if err != nil {
		t.Fatalf("scan RO corrupt slot DB: %v", err)
	}
	defer func() { _ = cRows.Close() }()
	var gotAny int
	for {
		var dst [1]driver.Value
		if rerr := cRows.Next(dst[:]); errors.Is(rerr, io.EOF) {
			break
		} else if rerr != nil {
			t.Fatalf("cRows.Next after corrupt slot: %v", rerr)
		}
		gotAny++
	}
	if gotAny == 0 {
		t.Fatal("expected surviving rows from corrupt-slot RO DB")
	}
	afterCorruptBytes, _ := os.ReadFile(corruptPath)
	if !bytes.Equal(cData, afterCorruptBytes) {
		t.Fatal("RO corrupt-slot scan modified disk bytes")
	}
}

func TestReadOnly_VerifyIntegrityReconcilesRecycledFreeList(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "recycled_freelist.ghala")
	ctx := context.Background()

	rw, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	if _, err := rw.Exec(ctx, `create table t1 { id = int primary_key, payload = text }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create t1: %v", err)
	}
	if _, err := rw.Exec(ctx, `insert t1 [ { id = 1, payload = "free-me" } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert t1: %v", err)
	}
	if _, err := rw.Exec(ctx, `drop table t1`); err != nil {
		_ = rw.Close()
		t.Fatalf("drop t1: %v", err)
	}
	if err := rw.runForcedCheckpoint(); err != nil {
		_ = rw.Close()
		t.Fatalf("checkpoint after drop: %v", err)
	}
	if rw.header.FreeListHead == 0 {
		_ = rw.Close()
		t.Fatal("expected non-zero FreeListHead after dropping table and checkpointing")
	}

	// Allocate from the persisted freelist inside an uncheckpointed WAL transaction.
	if _, err := rw.Exec(ctx, `create table t2 { id = int primary_key, note = text }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create t2: %v", err)
	}
	if _, err := rw.Exec(ctx, `insert t2 [ { id = 7, note = "reused-page" } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert t2: %v", err)
	}
	if err := rw.walWriter.Sync(); err != nil {
		_ = rw.Close()
		t.Fatalf("sync wal: %v", err)
	}

	baseBytes, err := os.ReadFile(dbPath)
	if err != nil {
		_ = rw.Close()
		t.Fatalf("read base: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		_ = rw.Close()
		t.Fatalf("read wal: %v", err)
	}
	if len(walBytes) == 0 {
		_ = rw.Close()
		t.Fatal("expected non-empty WAL for uncheckpointed recycled table")
	}
	_ = rw.Close()

	snapPath := filepath.Join(dir, "snap_freelist.ghala")
	if err := os.WriteFile(snapPath, baseBytes, 0o444); err != nil {
		t.Fatalf("write snap base: %v", err)
	}
	if err := os.WriteFile(snapPath+".wal", walBytes, 0o444); err != nil {
		t.Fatalf("write snap wal: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(snapPath, 0o600)
		_ = os.Chmod(snapPath+".wal", 0o600)
	})

	ro, err := GetOrCreateWithOptions(snapPath, Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer func() { _ = ro.Close() }()

	rep, err := ro.VerifyIntegrity()
	if err != nil {
		t.Fatalf("ro.VerifyIntegrity with recycled freelist page: %v", err)
	}
	if rep.UnaccountedPages != 0 {
		t.Fatalf("UnaccountedPages = %d, want 0", rep.UnaccountedPages)
	}

	s := ro.NewSession()
	defer func() { _ = s.Close() }()
	rows, err := s.Query(ctx, `from t2 | select { id, note }`, nil)
	if err != nil {
		t.Fatalf("query t2: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var dst [2]driver.Value
	if err := rows.Next(dst[:]); err != nil {
		t.Fatalf("rows.Next: %v", err)
	}
	if dst[0] != int64(7) || dst[1] != "reused-page" {
		t.Fatalf("got (%v, %v), want (7, reused-page)", dst[0], dst[1])
	}
}

func TestReadOnly_OverlayReadPageZeroFillsSparseGap(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sparse_gap.ghala")
	ctx := context.Background()

	rw, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	if _, err := rw.Exec(ctx, `create table items { id = int primary_key, name = text }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create items: %v", err)
	}
	if _, err := rw.Exec(ctx, `insert items [ { id = 1, name = "seed" } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert seed: %v", err)
	}
	if err := rw.runForcedCheckpoint(); err != nil {
		_ = rw.Close()
		t.Fatalf("checkpoint: %v", err)
	}

	// Unit check against readOnlyOverlayIO directly: leave unwritten gaps [baseCnt, baseCnt+2).
	baseCnt := page.ID(rw.nextUserPageID)
	// Advance allocation once to produce a real unwritten gap page before a committed table.
	_ = rw.allocateUserPage()
	if _, err := rw.Exec(ctx, `create table t_after { id = int primary_key }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create t_after: %v", err)
	}
	if _, err := rw.Exec(ctx, `insert t_after [ { id = 42 } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert t_after: %v", err)
	}
	if err := rw.walWriter.Sync(); err != nil {
		_ = rw.Close()
		t.Fatalf("sync wal: %v", err)
	}

	baseBytes, err := os.ReadFile(dbPath)
	if err != nil {
		_ = rw.Close()
		t.Fatalf("read base: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		_ = rw.Close()
		t.Fatalf("read wal: %v", err)
	}
	_ = rw.Close()

	// Part 1: Direct unit test on readOnlyOverlayIO.ReadPage for sparse gap & EOF past maxPage.
	fm, err := storage.OpenFileManagerReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenFileManagerReadOnly: %v", err)
	}
	ov := newReadOnlyOverlayIO(fm, baseCnt)
	nonEmpty := make([]byte, page.PageSize)
	nonEmpty[0] = 0xAA
	if err := ov.WritePage(baseCnt+2, nonEmpty); err != nil {
		_ = fm.Close()
		t.Fatalf("ov.WritePage: %v", err)
	}
	ov.seal()
	buf := bytes.Repeat([]byte{0xFF}, page.PageSize)
	for _, gapID := range []page.ID{baseCnt, baseCnt + 1} {
		for i := range buf {
			buf[i] = 0xFF
		}
		if err := ov.ReadPage(gapID, buf); err != nil {
			_ = fm.Close()
			t.Fatalf("ReadPage sparse gap %d: %v", gapID, err)
		}
		for i, b := range buf {
			if b != 0 {
				_ = fm.Close()
				t.Fatalf("sparse gap %d byte[%d] = %d, want 0", gapID, i, b)
			}
		}
	}
	if err := ov.ReadPage(baseCnt+3, buf); err == nil {
		_ = fm.Close()
		t.Fatal("expected error reading past overlay maxPage")
	}
	_ = fm.Close()

	// Part 2: End-to-end RO VerifyIntegrity on snapshot with an unwritten gap page < maxPage.
	snapPath := filepath.Join(dir, "snap_gap.ghala")
	if err := os.WriteFile(snapPath, baseBytes, 0o444); err != nil {
		t.Fatalf("write snap base: %v", err)
	}
	if err := os.WriteFile(snapPath+".wal", walBytes, 0o444); err != nil {
		t.Fatalf("write snap wal: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(snapPath, 0o600)
		_ = os.Chmod(snapPath+".wal", 0o600)
	})

	ro, err := GetOrCreateWithOptions(snapPath, Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open ro gap snapshot: %v", err)
	}
	defer func() { _ = ro.Close() }()

	rep, err := ro.VerifyIntegrity()
	if err != nil {
		t.Fatalf("ro.VerifyIntegrity with sparse gap page: %v", err)
	}
	if rep.UnaccountedPages != 0 {
		t.Fatalf("UnaccountedPages = %d, want 0", rep.UnaccountedPages)
	}
}
