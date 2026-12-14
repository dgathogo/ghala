package ghala_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ghala.dev"
	"ghala.dev/internal/db"
)

func TestOpenAndOptionsValidation(t *testing.T) {
	ctx := t.Context()

	// Invalid option checks.
	invalidCases := []struct {
		name string
		path string
		opts []ghala.Option
		want error
	}{
		{"empty path", "", nil, ghala.ErrInvalidArgument},
		{"negative cache", ":memory:", []ghala.Option{ghala.WithCacheSize(-1)}, ghala.ErrInvalidArgument},
		{"negative workmem", ":memory:", []ghala.Option{ghala.WithWorkMem(-1)}, ghala.ErrInvalidArgument},
		{"negative max wal", ":memory:", []ghala.Option{ghala.WithMaxWALSize(-1)}, ghala.ErrInvalidArgument},
		{"oversize max val", ":memory:", []ghala.Option{ghala.WithMaxValueBytes(^uint32(0))}, ghala.ErrInvalidArgument},
		{"negative busy timeout", ":memory:", []ghala.Option{
			ghala.WithBusyTimeout(-time.Millisecond),
		}, ghala.ErrInvalidArgument},
		{"invalid durability", ":memory:", []ghala.Option{
			ghala.WithDurability(ghala.DurabilityMode(99)),
		}, ghala.ErrInvalidArgument},
		{"negative plan cache", ":memory:", []ghala.Option{ghala.WithPlanCacheSize(-1)}, ghala.ErrInvalidArgument},
		{"nil fs", ":memory:", []ghala.Option{ghala.WithFS(nil)}, ghala.ErrInvalidArgument},
		{"short encryption key", ":memory:", []ghala.Option{
			ghala.WithEncryption([]byte("short")),
		}, ghala.ErrInvalidKey},
		{"readonly+nocreate", filepath.Join(t.TempDir(), "a.db"), []ghala.Option{
			ghala.WithReadOnly(true), ghala.WithNoCreate(true),
		}, ghala.ErrInvalidArgument},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ghala.OpenWithContext(ctx, tc.path, tc.opts...); !errors.Is(err, tc.want) {
				t.Fatalf("OpenWithContext(%q) err = %v, want %v", tc.path, err, tc.want)
			}
		})
	}

	if _, err := ghala.OpenReaderAt(ctx, nil, 0); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("OpenReaderAt(nil) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.OpenReaderAt(ctx, bytes.NewReader(nil), -1); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("OpenReaderAt(size=-1) err = %v, want ErrInvalidArgument", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ghala.OpenReaderAt(cctx, bytes.NewReader(nil), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenReaderAt(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := ghala.VerifyFile(ctx, ":memory:"); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("VerifyFile(:memory:) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.VerifyFile(ctx, "x.db", ghala.WithCacheSize(-1)); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("VerifyFile(invalid opt) err = %v, want ErrInvalidArgument", err)
	}
	if !ghala.DurabilityPowerLoss.Valid() || ghala.DurabilityMode(5).Valid() {
		t.Fatal("unexpected DurabilityMode.Valid result")
	}
	if !ghala.CheckpointRestart.Valid() || ghala.CheckpointMode(5).Valid() {
		t.Fatal("unexpected CheckpointMode.Valid result")
	}
}

func TestOpenFileEncryptedBackupReaderAtEmbedFSAndVerify(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "main.ghala")
	key := bytes.Repeat([]byte{0x42}, 32)
	fixedNow := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	var commits atomic.Int64
	logger := slog.New(slog.DiscardHandler)

	d, err := ghala.Open(
		dbPath,
		nil,
		ghala.WithDurability(ghala.DurabilityOSCrash),
		ghala.WithCacheSize(2<<20),
		ghala.WithWorkMem(2<<20),
		ghala.WithMaxWALSize(8<<20),
		ghala.WithMaxValueBytes(1<<20),
		ghala.WithBusyTimeout(0),
		ghala.WithAutoCheckpoint(100),
		ghala.WithEncryption(key),
		ghala.WithReservedBytes(64),
		ghala.WithPlanCacheSize(0), // disables plan cache
		ghala.WithTraceHooks(ghala.TraceHooks{
			OnCommit: func(_ context.Context, info ghala.PhysicalCommitInfo) {
				if info.Committed {
					commits.Add(1)
				}
			},
		}),
		ghala.WithLogger(logger),
		ghala.WithNow(func() time.Time { return fixedNow }),
	)
	if err != nil {
		t.Fatalf("Open encrypted: %v", err)
	}
	if d.ReadOnly() {
		t.Fatal("expected read-write DB")
	}

	if _, err := d.Exec(ctx, `create table docs { id = int primary_key, body = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := d.Exec(ctx, `insert docs [{ id = $1, body = $2 }]`, 1, "hello"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if commits.Load() < 2 {
		t.Fatalf("commit hook count = %d, want >= 2", commits.Load())
	}

	// Plan cache disabled via WithPlanCacheSize(0).
	var body string
	if err := d.QueryRow(ctx, `from docs | filter id == $1 | select { body }`, 1).Scan(&body); err != nil {
		t.Fatalf("QueryRow: %v", err)
	}
	if body != "hello" {
		t.Fatalf("body = %q, want hello", body)
	}
	if st := d.Stats(); st.PlanCacheEntries != 0 {
		t.Fatalf("PlanCacheEntries = %d, want 0 when disabled", st.PlanCacheEntries)
	}

	// Checkpoint & Verify & Backup.
	ckpt, err := d.Checkpoint(ctx, ghala.CheckpointRestart)
	if err != nil {
		t.Fatalf("Checkpoint(Restart): %v", err)
	}
	if !ckpt.WALReset {
		t.Fatal("expected WALReset on CheckpointRestart")
	}
	if _, err := d.Checkpoint(ctx, ghala.CheckpointMode(99)); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("invalid CheckpointMode err = %v, want ErrInvalidArgument", err)
	}

	rep, err := d.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if rep.VerifiedTables != 1 {
		t.Fatalf("VerifiedTables = %d, want 1", rep.VerifiedTables)
	}

	bkpPath := filepath.Join(dir, "backup.ghala")
	if err := d.Backup(ctx, bkpPath); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Wrong encryption key -> ErrInvalidKey (identical to db.ErrInvalidKey).
	wrongKey := bytes.Repeat([]byte{0x99}, 32)
	if _, err := ghala.Open(
		dbPath,
		ghala.WithEncryption(wrongKey),
		ghala.WithNoCreate(true),
	); !errors.Is(
		err,
		ghala.ErrInvalidKey,
	) ||
		!errors.Is(err, db.ErrInvalidKey) {
		t.Fatalf("wrong key err = %v, want ErrInvalidKey", err)
	}

	// VerifyFile on encrypted backup.
	frep, err := ghala.VerifyFile(ctx, bkpPath, ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	if frep.VerifiedTables != 1 {
		t.Fatalf("VerifyFile VerifiedTables = %d, want 1", frep.VerifiedTables)
	}

	// OpenReaderAt.
	raw, err := os.ReadFile(bkpPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raDB, err := ghala.OpenReaderAt(ctx, bytes.NewReader(raw), int64(len(raw)), ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	if !raDB.ReadOnly() {
		t.Fatal("OpenReaderAt should be ReadOnly")
	}
	if err := raDB.QueryRow(ctx, `from docs | select { body }`).Scan(&body); err != nil || body != "hello" {
		t.Fatalf("OpenReaderAt QueryRow body=%q err=%v", body, err)
	}
	if _, err := raDB.Exec(ctx, `insert docs [{ id = 2, body = "no" }]`); !errors.Is(err, ghala.ErrReadOnly) {
		t.Fatalf("OpenReaderAt write err = %v, want ErrReadOnly", err)
	}
	_ = raDB.Close()

	// WithFS.
	efs := fstest.MapFS{"snap.ghala": &fstest.MapFile{Data: raw}}
	fsDB, err := ghala.Open("snap.ghala", ghala.WithFS(efs), ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("Open(WithFS): %v", err)
	}
	if !fsDB.ReadOnly() {
		t.Fatal("WithFS should force ReadOnly")
	}
	_ = fsDB.Close()
}

func TestTransactionsSessionPreparedStmtAndErrors(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:", ghala.WithBusyTimeout(2*time.Second), ghala.WithAutoCheckpoint(0))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table users {
			id = int primary_key,
			name = text not_null,
			email = text unique
		}
	`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Prepared statement lifecycle.
	if _, err := d.Prepare(ctx, "   "); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("Prepare empty err = %v, want ErrInvalidArgument", err)
	}
	insStmt, err := d.Prepare(ctx, `insert users [{ id = $id, name = $name, email = $email }]`)
	if err != nil {
		t.Fatalf("Prepare insert: %v", err)
	}
	res, err := insStmt.Exec(ctx,
		ghala.NamedParam{Name: "id", Value: 1},
		ghala.NamedParam{Name: "name", Value: "Alice"},
		ghala.NamedParam{Name: "email", Value: "a@example.com"},
	)
	if err != nil || res.RowsAffected != 1 {
		t.Fatalf("Stmt.Exec res=%+v err=%v", res, err)
	}

	if _, err := d.Prepare(ctx, "from users | filter (id =="); err == nil {
		t.Fatal("expected syntax error from Prepare on invalid PRQL")
	}
	stBefore := d.Stats()
	selStmt, err := d.Prepare(ctx, `from users | filter id == $1 | select { id, name }`)
	if err != nil {
		t.Fatalf("Prepare select: %v", err)
	}
	stAfterPrepare := d.Stats()
	var gotID int64
	var gotName string
	if err := selStmt.QueryRow(ctx, 1).Scan(&gotID, &gotName); err != nil || gotID != 1 || gotName != "Alice" {
		t.Fatalf("Stmt.QueryRow got=(%d, %q) err=%v", gotID, gotName, err)
	}
	r, err := selStmt.Query(ctx, 1)
	if err != nil {
		t.Fatalf("Stmt.Query: %v", err)
	}
	_ = r.Close()
	if stAfterExec := d.Stats(); stAfterExec.PlanCacheMisses != stAfterPrepare.PlanCacheMisses ||
		stAfterPrepare.PlanCacheEntries < stBefore.PlanCacheEntries {
		t.Fatalf("expected prepared plan reuse without new misses: before=%+v afterPrep=%+v afterExec=%+v",
			stBefore, stAfterPrepare, stAfterExec)
	}

	if err := insStmt.Close(); err != nil {
		t.Fatalf("Stmt.Close: %v", err)
	}
	if err := insStmt.Close(); err != nil {
		t.Fatalf("second Stmt.Close: %v", err)
	}
	if _, err := insStmt.Exec(ctx, 2, "Bob", "b@example.com"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("closed Stmt.Exec err = %v, want ErrClosed", err)
	}
	if _, err := insStmt.Query(ctx, 2); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("closed Stmt.Query err = %v, want ErrClosed", err)
	}
	if err := insStmt.QueryRow(ctx, 2).Err(); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("closed Stmt.QueryRow err = %v, want ErrClosed", err)
	}
	_ = selStmt.Close()

	// Auto-checkpoint 0 disables background checkpoints on write-heavy persistent DBs.
	noCkptDB, err := ghala.Open(filepath.Join(t.TempDir(), "no_ckpt.ghala"), ghala.WithAutoCheckpoint(0))
	if err != nil {
		t.Fatalf("Open(WithAutoCheckpoint(0)): %v", err)
	}
	if _, err := noCkptDB.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		_ = noCkptDB.Close()
		t.Fatalf("create t: %v", err)
	}
	if st := noCkptDB.Stats(); st.Pager.CheckpointsCompleted != 0 {
		_ = noCkptDB.Close()
		t.Fatalf("expected 0 auto checkpoints with WithAutoCheckpoint(0), got %d", st.Pager.CheckpointsCompleted)
	}
	_ = noCkptDB.Close()

	// Canonical error aliasing (Unique, NotNull, SyntaxError, SemanticError, ErrNoRows).
	if _, err := d.Exec(ctx, `insert users [{ id = 2, name = "A2", email = "a@example.com" }]`); !errors.Is(
		err,
		ghala.ErrUniqueViolation,
	) || !errors.Is(err, db.ErrUniqueViolation) {
		t.Fatalf("unique violation err = %v, want ErrUniqueViolation", err)
	}
	if _, err := d.Exec(ctx, `insert users [{ id = 2, name = null, email = "b@example.com" }]`); !errors.Is(
		err,
		ghala.ErrNotNullViolation,
	) || !errors.Is(err, db.ErrNotNullViolation) {
		t.Fatalf("not null violation err = %v, want ErrNotNullViolation", err)
	}
	if _, err := d.Query(ctx, `from users | filter (`); err == nil {
		t.Fatal("expected syntax error")
	} else if synErr, ok := errors.AsType[*ghala.SyntaxError](err); !ok || synErr == nil {
		t.Fatalf("expected *ghala.SyntaxError, got %T: %v", err, err)
	}
	if _, err := d.Query(ctx, `from nonexistent_table`); err == nil {
		t.Fatal("expected semantic error")
	} else if semErr, ok := errors.AsType[*ghala.SemanticError](err); !ok || semErr == nil {
		t.Fatalf("expected *ghala.SemanticError, got %T: %v", err, err)
	}

	// QueryRow ErrNoRows (aliased to sql.ErrNoRows) and double-Scan guard.
	row := d.QueryRow(ctx, `from users | filter id == 999 | select { id }`)
	if row.Err() != nil {
		t.Fatalf("QueryRow pre-Scan Err = %v, want nil", row.Err())
	}
	if err := row.Scan(&gotID); !errors.Is(err, ghala.ErrNoRows) || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("QueryRow missing row err = %v, want ErrNoRows", err)
	}
	if err := row.Scan(&gotID); !errors.Is(err, ghala.ErrNoRows) {
		t.Fatalf("QueryRow second Scan err = %v, want ErrNoRows", err)
	}

	// WriteTx + Savepoint + RollbackTo + ReleaseSavepoint + Verify + Commit/Rollback.
	wtx, err := d.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert users [{ id = 2, name = "Bob", email = "b@example.com" }]`); err != nil {
		t.Fatalf("wtx insert: %v", err)
	}
	if err := wtx.Savepoint(ctx, "sp1"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert users [{ id = 3, name = "Carol", email = "c@example.com" }]`); err != nil {
		t.Fatalf("wtx insert 3: %v", err)
	}
	if err := wtx.RollbackTo(ctx, "sp1"); err != nil {
		t.Fatalf("RollbackTo: %v", err)
	}
	if err := wtx.ReleaseSavepoint("sp1"); err != nil {
		t.Fatalf("ReleaseSavepoint: %v", err)
	}
	var cnt int64
	if err := wtx.QueryRow(ctx, `from users | aggregate { c = count this }`).Scan(&cnt); err != nil || cnt != 2 {
		t.Fatalf("wtx QueryRow count=%d err=%v", cnt, err)
	}
	if rep, err := wtx.Verify(ctx); err != nil || rep.VerifiedTables != 1 {
		t.Fatalf("wtx Verify rep=%+v err=%v", rep, err)
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("wtx Commit: %v", err)
	}

	// Rollback test.
	wtx2, err := d.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	if _, err := wtx2.Exec(ctx, `insert users [{ id = 4, name = "Dave", email = "d@example.com" }]`); err != nil {
		t.Fatalf("wtx2 insert: %v", err)
	}
	if err := wtx2.Rollback(); err != nil {
		t.Fatalf("wtx2 Rollback: %v", err)
	}

	// Update + View + BeginRead MVCC.
	if err := d.Update(ctx, func(tx *ghala.WriteTx) error {
		_, uerr := tx.Exec(ctx, `insert users [{ id = 5, name = "Eve", email = "e@example.com" }]`)
		return uerr
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := rtx.Exec(ctx, `insert users [{ id = 6, name = "X", email = "x@example.com" }]`); !errors.Is(
		err,
		ghala.ErrReadOnly,
	) {
		t.Fatalf("rtx write err = %v, want ErrReadOnly", err)
	}
	if err := rtx.QueryRow(ctx, `from users | filter id == 5 | select { name }`).Scan(&gotName); err != nil ||
		gotName != "Eve" {
		t.Fatalf("rtx QueryRow name=%q err=%v", gotName, err)
	}
	if rep, err := rtx.Verify(ctx); err != nil || rep.VerifiedTables != 1 {
		t.Fatalf("rtx Verify rep=%+v err=%v", rep, err)
	}
	if err := rtx.Close(); err != nil {
		t.Fatalf("rtx Close: %v", err)
	}

	if err := d.View(ctx, func(tx *ghala.ReadTx) error {
		return tx.QueryRow(ctx, `from users | aggregate { c = count this }`).Scan(&cnt)
	}); err != nil || cnt != 3 {
		t.Fatalf("View count=%d err=%v", cnt, err)
	}

	// Session: Execute, InTx, interactive begin/commit, let bindings.
	sess := d.NewSession()
	defer func() { _ = sess.Close() }()

	if inTx, ro := sess.InTx(); inTx || ro {
		t.Fatalf("initial InTx = (%v, %v), want (false, false)", inTx, ro)
	}
	sRows, _, err := sess.Execute(ctx, `begin`)
	if err != nil || sRows != nil {
		t.Fatalf("session begin rows=%v err=%v", sRows, err)
	}
	if inTx, ro := sess.InTx(); !inTx || ro {
		t.Fatalf("after begin InTx = (%v, %v), want (true, false)", inTx, ro)
	}
	if _, sRes, err := sess.Execute(
		ctx,
		`insert users [{ id = 6, name = "Frank", email = "f@example.com" }]`,
	); err != nil ||
		sRes.RowsAffected != 1 {
		t.Fatalf("session insert res=%+v err=%v", sRes, err)
	}
	if _, _, err := sess.Execute(ctx, `commit`); err != nil {
		t.Fatalf("session commit: %v", err)
	}
	sRows, _, err = sess.Execute(ctx, `from users | filter id == 6 | select { name }`)
	if err != nil || sRows == nil {
		t.Fatalf("session select rows=%v err=%v", sRows, err)
	}
	if !sRows.Next() || sRows.Scan(&gotName) != nil || gotName != "Frank" {
		t.Fatalf("session scan gotName=%q err=%v", gotName, sRows.Err())
	}
	_ = sRows.Close()
}

func TestNilSafetyAndClosedGuards(t *testing.T) {
	ctx := t.Context()

	var nilDB *ghala.DB
	if err := nilDB.Close(); err != nil {
		t.Fatalf("nilDB.Close = %v", err)
	}
	if nilDB.ReadOnly() {
		t.Fatal("nilDB.ReadOnly = true")
	}
	_ = nilDB.Stats()
	if _, err := nilDB.Exec(ctx, "from t"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Exec = %v, want ErrClosed", err)
	}
	if _, err := nilDB.Query(ctx, "from t"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Query = %v, want ErrClosed", err)
	}
	if err := nilDB.QueryRow(ctx, "from t").Err(); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.QueryRow = %v, want ErrClosed", err)
	}
	if _, err := nilDB.Prepare(ctx, "from t"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Prepare = %v, want ErrClosed", err)
	}
	if _, err := nilDB.BeginRead(ctx); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.BeginRead = %v, want ErrClosed", err)
	}
	if _, err := nilDB.BeginWrite(ctx); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.BeginWrite = %v, want ErrClosed", err)
	}
	if err := nilDB.View(ctx, func(*ghala.ReadTx) error { return nil }); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.View = %v, want ErrClosed", err)
	}
	if err := nilDB.Update(ctx, func(*ghala.WriteTx) error { return nil }); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Update = %v, want ErrClosed", err)
	}
	if _, err := nilDB.Checkpoint(ctx, ghala.CheckpointPassive); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Checkpoint = %v, want ErrClosed", err)
	}
	if err := nilDB.Backup(ctx, "b.db"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Backup = %v, want ErrClosed", err)
	}
	if _, err := nilDB.Verify(ctx); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Verify = %v, want ErrClosed", err)
	}
	if err := nilDB.Dump(ctx, &bytes.Buffer{}); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Dump = %v, want ErrClosed", err)
	}
	if err := nilDB.Restore(ctx, &bytes.Buffer{}); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Restore = %v, want ErrClosed", err)
	}
	if err := nilDB.Vacuum(ctx); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilDB.Vacuum = %v, want ErrClosed", err)
	}

	nilSess := nilDB.NewSession()
	if inTx, ro := nilSess.InTx(); inTx || ro {
		t.Fatal("nilSess.InTx should be false")
	}
	if _, _, err := nilSess.Execute(ctx, "from t"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("nilSess.Execute = %v, want ErrClosed", err)
	}
	if err := nilSess.Close(); err != nil {
		t.Fatalf("nilSess.Close = %v", err)
	}

	var nilRTx *ghala.ReadTx
	if _, err := nilRTx.Query(ctx, "from t"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilRTx.Query = %v", err)
	}
	if err := nilRTx.QueryRow(ctx, "from t").Err(); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilRTx.QueryRow = %v", err)
	}
	if _, err := nilRTx.Exec(ctx, "from t"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilRTx.Exec = %v", err)
	}
	if _, err := nilRTx.Verify(ctx); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilRTx.Verify = %v", err)
	}
	if err := nilRTx.Close(); err != nil {
		t.Fatalf("nilRTx.Close = %v", err)
	}

	var nilWTx *ghala.WriteTx
	if _, err := nilWTx.Query(ctx, "from t"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Query = %v", err)
	}
	if err := nilWTx.QueryRow(ctx, "from t").Err(); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.QueryRow = %v", err)
	}
	if _, err := nilWTx.Exec(ctx, "from t"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Exec = %v", err)
	}
	if err := nilWTx.Savepoint(ctx, "s"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Savepoint = %v", err)
	}
	if err := nilWTx.RollbackTo(ctx, "s"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.RollbackTo = %v", err)
	}
	if err := nilWTx.ReleaseSavepoint("s"); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.ReleaseSavepoint = %v", err)
	}
	if _, err := nilWTx.Verify(ctx); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Verify = %v", err)
	}
	if err := nilWTx.Commit(ctx); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Commit = %v", err)
	}
	if err := nilWTx.Rollback(); !errors.Is(err, ghala.ErrTxState) {
		t.Fatalf("nilWTx.Rollback = %v", err)
	}

	var nilRows *ghala.Rows
	if nilRows.Columns() != nil || nilRows.ColumnTypes() != nil || nilRows.Next() || nilRows.Err() != nil ||
		nilRows.Close() != nil {
		t.Fatal("unexpected non-nil behavior on nil Rows")
	}
	if err := nilRows.Scan(); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("nilRows.Scan = %v", err)
	}
	if err := nilRows.ScanStruct(&struct{}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("nilRows.ScanStruct = %v", err)
	}

	var nilRow *ghala.Row
	if nilRow.Err() != nil {
		t.Fatal("nilRow.Err != nil")
	}
	if err := nilRow.Scan(); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("nilRow.Scan = %v", err)
	}
}

type embeddedBase struct {
	ID int64 `ghala:"id"`
}

type addressStruct struct {
	Street string `ghala:"street"`
	Zip    int64  `ghala:"zip"`
}

type userNestedStruct struct {
	embeddedBase
	Name     string        `ghala:"name"`
	Role     int16         `ghala:"role"`
	Location addressStruct `ghala:"location"`
	Ignored  string        `ghala:"-"`
}

type userPtrNestedStruct struct {
	ID       int64          `ghala:"id"`
	Location *addressStruct `ghala:"location"`
}

func TestScanTypesAndScanStructNestedDottedAndComposite(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create enum UserRole { admin = 0, member = 1 }
		create type Address = { street = text, zip = int }
		create table users {
			id = int primary_key,
			name = text not_null,
			role = UserRole,
			score = float,
			active = bool,
			raw = blob,
			meta = json,
			created = timestamp,
			location = Address
		}
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	ts := time.Date(2026, 7, 1, 8, 30, 0, 0, time.UTC)
	if _, err := d.Exec(ctx, `
		insert users [
			{
				id = 1,
				name = "Jane",
				role = UserRole.member,
				score = 98.5,
				active = true,
				raw = $1,
				meta = '{"k":"v"}',
				created = $2,
				location.street = "123 Main",
				location.zip = 95110
			},
			{
				id = 2,
				name = "NullLoc",
				role = UserRole.admin,
				score = 10.0,
				active = false,
				raw = null,
				meta = null,
				created = $2,
				location = null
			}
		]
	`, []byte{0xde, 0xad}, ts); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// 1. README dotted projection into nested struct + ColumnTypes.
	rows, err := d.Query(ctx, `
		from users
		filter location.zip == $1
		select { id, name, role, location.street, location.zip }
	`, 95110)
	if err != nil {
		t.Fatalf("Query dotted: %v", err)
	}
	cts := rows.ColumnTypes()
	if len(cts) != 5 || cts[0].Name != "id" || cts[0].TypeName != "int" || cts[3].Name != "location.street" {
		_ = rows.Close()
		t.Fatalf("unexpected ColumnTypes: %+v", cts)
	}
	if !rows.Next() {
		_ = rows.Close()
		t.Fatalf("expected row, err=%v", rows.Err())
	}
	var u userNestedStruct
	u.Ignored = "keep"
	if err := rows.ScanStruct(&u); err != nil {
		_ = rows.Close()
		t.Fatalf("ScanStruct dotted: %v", err)
	}
	if u.ID != 1 || u.Name != "Jane" || u.Role != 1 || u.Location.Street != "123 Main" || u.Location.Zip != 95110 ||
		u.Ignored != "keep" {
		_ = rows.Close()
		t.Fatalf("unexpected scanned struct: %+v", u)
	}
	_ = rows.Close()

	// 2. Dotted projection into pointer nested struct (*addressStruct) including all-NULL row.
	rows, err = d.Query(ctx, `from users | sort id | select { id, location.street, location.zip }`)
	if err != nil {
		t.Fatalf("Query ptr dotted: %v", err)
	}
	var ptrUsers []userPtrNestedStruct
	for rows.Next() {
		var pu userPtrNestedStruct
		if err := rows.ScanStruct(&pu); err != nil {
			_ = rows.Close()
			t.Fatalf("ScanStruct ptr dotted: %v", err)
		}
		ptrUsers = append(ptrUsers, pu)
	}
	_ = rows.Close()
	if len(ptrUsers) != 2 || ptrUsers[0].Location == nil || ptrUsers[0].Location.Zip != 95110 ||
		ptrUsers[1].Location != nil {
		t.Fatalf("unexpected ptr dotted results: %+v", ptrUsers)
	}

	// 3. Whole TypeStruct column into nested struct and *addressStruct.
	var pu1 userPtrNestedStruct
	if err := d.QueryRow(ctx, `from users | filter id == 1 | select { id, location }`).ScanStruct(&pu1); err != nil {
		t.Fatalf("QueryRow.ScanStruct composite 1: %v", err)
	}
	if pu1.Location == nil || pu1.Location.Street != "123 Main" || pu1.Location.Zip != 95110 {
		t.Fatalf("unexpected composite 1: %+v", pu1)
	}
	pu2 := userPtrNestedStruct{Location: &addressStruct{Street: "stale"}}
	if err := d.QueryRow(ctx, `from users | filter id == 2 | select { id, location }`).ScanStruct(&pu2); err != nil {
		t.Fatalf("QueryRow.ScanStruct composite 2: %v", err)
	}
	if pu2.Location != nil {
		t.Fatalf("expected nil Location for NULL composite, got %+v", pu2.Location)
	}

	// 4. All scalar / nullable / JSON / blob / sql.Scanner / time.Time types via Scan and ScanStruct.
	type fullRow struct {
		ID      int64          `ghala:"id"`
		Name    sql.NullString `ghala:"name"`
		Score   float64        `ghala:"score"`
		Active  bool           `ghala:"active"`
		Raw     []byte         `ghala:"raw"`
		Meta    string         `ghala:"meta"`
		Created time.Time      `ghala:"created"`
		Extra   any            `ghala:"location"`
	}
	var fr fullRow
	if err := d.QueryRow(ctx, `from users | filter id == 1`).ScanStruct(&fr); err != nil {
		t.Fatalf("ScanStruct fullRow: %v", err)
	}
	if fr.ID != 1 || !fr.Name.Valid || fr.Name.String != "Jane" || fr.Score != 98.5 || !fr.Active ||
		!bytes.Equal(fr.Raw, []byte{0xde, 0xad}) || fr.Meta != `{"k": "v"}` || !fr.Created.Equal(ts) ||
		fr.Extra == nil {
		t.Fatalf("unexpected fullRow: %+v", fr)
	}

	// Scan with nullable pointer **byte / *string / *sql.NullString.
	var ns sql.NullString
	var rawPtr *[]byte
	var metaAny any
	if err := d.QueryRow(ctx, `from users | filter id == 2 | select { name, raw, meta }`).Scan(
		&ns, &rawPtr, &metaAny,
	); err != nil {
		t.Fatalf("Scan nullable: %v", err)
	}
	if !ns.Valid || ns.String != "NullLoc" || rawPtr != nil || metaAny != nil {
		t.Fatalf("unexpected nullable scan: ns=%+v rawPtr=%v metaAny=%v", ns, rawPtr, metaAny)
	}

	// Invalid ScanStruct targets.
	if err := d.QueryRow(ctx, `from users | filter id == 1 | select { id }`).ScanStruct(nil); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("ScanStruct(nil) err = %v", err)
	}
	var notStruct int64
	if err := d.QueryRow(ctx, `from users | filter id == 1 | select { id }`).ScanStruct(&notStruct); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("ScanStruct(*int64) err = %v", err)
	}
}

func TestScanStructZeroAllocSteadyState(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create type Coords = { lat = float, lon = float }
		create table points {
			id = int primary_key,
			flag = bool not_null,
			val = float not_null,
			coords = Coords not_null
		}
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}
	if _, err := d.Exec(ctx, `
		insert points [
			{ id = 1, flag = true, val = 1.5, coords.lat = 37.3, coords.lon = -121.9 },
			{ id = 2, flag = false, val = 2.5, coords.lat = 40.7, coords.lon = -74.0 }
		]
	`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	type coords struct {
		Lat float64 `ghala:"lat"`
		Lon float64 `ghala:"lon"`
	}
	type point struct {
		ID     int64   `ghala:"id"`
		Flag   bool    `ghala:"flag"`
		Val    float64 `ghala:"val"`
		Coords coords  `ghala:"coords"`
	}

	rows, err := d.Query(ctx, `from points | sort id | select { id, flag, val, coords.lat, coords.lon }`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatalf("expected first row, err=%v", rows.Err())
	}
	var p point
	// Warm up cache on first row.
	if err := rows.ScanStruct(&p); err != nil {
		t.Fatalf("warmup ScanStruct: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("expected second row, err=%v", rows.Err())
	}

	allocs := testing.AllocsPerRun(100, func() {
		if err := rows.ScanStruct(&p); err != nil {
			t.Fatalf("steady ScanStruct: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ScanStruct steady-state allocs = %.1f, want 0", allocs)
	}
	if p.ID != 2 || p.Flag || p.Val != 2.5 || p.Coords.Lat != 40.7 || p.Coords.Lon != -74.0 {
		t.Fatalf("unexpected point: %+v", p)
	}

	// Also prove TypeStruct composite column ScanStruct is 0 allocs in steady state.
	compRows, err := d.Query(ctx, `from points | sort id | select { id, flag, val, coords }`)
	if err != nil {
		t.Fatalf("Query composite: %v", err)
	}
	defer func() { _ = compRows.Close() }()
	if !compRows.Next() {
		t.Fatal("expected composite row 1")
	}
	if err := compRows.ScanStruct(&p); err != nil {
		t.Fatalf("warmup composite ScanStruct: %v", err)
	}
	if !compRows.Next() {
		t.Fatal("expected composite row 2")
	}
	compAllocs := testing.AllocsPerRun(100, func() {
		if err := compRows.ScanStruct(&p); err != nil {
			t.Fatalf("steady composite ScanStruct: %v", err)
		}
	})
	if compAllocs != 0 {
		t.Fatalf("composite ScanStruct steady-state allocs = %.1f, want 0", compAllocs)
	}
	if p.ID != 2 || p.Coords.Lat != 40.7 || p.Coords.Lon != -74.0 {
		t.Fatalf("unexpected composite point: %+v", p)
	}
}

func TestScanAllTypesAndErrorPaths(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create enum Status { active = 0, paused = 1 }
		create type Pair = { x = int, y = int }
		create table rich {
			id = int primary_key,
			st = Status,
			d = date,
			tm = time,
			ts = timestamp,
			u = uuid,
			j = json,
			p = Pair,
			txt = text,
			raw = blob,
			b = bool,
			f = float
		}
		insert rich [
			{
				id = 1,
				st = Status.paused,
				d = "2026-05-01",
				tm = "12:30:00",
				ts = "2026-05-01T12:30:00Z",
				u = "01020304-0506-0708-090a-0b0c0d0e0f10",
				j = "{\"a\":1}",
				p = { x = 3, y = 4 },
				txt = "hi",
				raw = x"abcd",
				b = true,
				f = 1.5
			},
			{
				id = 2,
				st = null,
				d = null,
				tm = null,
				ts = null,
				u = null,
				j = null,
				p = null,
				txt = null,
				raw = null,
				b = null,
				f = null
			}
		]
	`); err != nil {
		t.Fatalf("setup rich: %v", err)
	}

	type shadowBase struct {
		ID int64 `ghala:"id"`
	}
	type pair struct {
		X int `ghala:"x"`
		Y int `ghala:"y"`
	}
	type richStruct struct {
		shadowBase
		ID      uint64        `ghala:"id,omitempty"`
		Skipped int           `ghala:"-,omitempty"`
		St      int16         `ghala:"st"`
		D       time.Time     `ghala:"d"`
		Tm      time.Duration `ghala:"tm"`
		Ts      time.Time     `ghala:"ts"`
		U       [16]byte      `ghala:"u"`
		J       string        `ghala:"j"`
		P       pair          `ghala:"p"`
		Txt     string        `ghala:"txt"`
		Raw     []byte        `ghala:"raw"`
		B       bool          `ghala:"b"`
		F       float32       `ghala:"f"`
	}

	var rs richStruct
	if err := d.QueryRow(ctx, `from rich | filter id == 1`).ScanStruct(&rs); err != nil {
		t.Fatalf("ScanStruct rich: %v", err)
	}
	wantUUID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	if rs.ID != 1 || rs.St != 1 || rs.D.Format("2006-01-02") != "2026-05-01" ||
		rs.Tm != 12*time.Hour+30*time.Minute || rs.U != wantUUID || rs.J != `{"a": 1}` ||
		rs.P.X != 3 || rs.P.Y != 4 || rs.Txt != "hi" || !bytes.Equal(rs.Raw, []byte{0xab, 0xcd}) ||
		!rs.B || rs.F != 1.5 {
		t.Fatalf("unexpected richStruct: %+v", rs)
	}

	// Second query exercises cached structPlan across distinct *Rows.
	var rsAgain richStruct
	if err := d.QueryRow(ctx, `from rich | filter id == 1`).ScanStruct(&rsAgain); err != nil || rsAgain.ID != 1 {
		t.Fatalf("cached ScanStruct err=%v rs=%+v", err, rsAgain)
	}

	// Direct Scan across date, time, uuid (as [16]byte, string, []byte), json ([]byte), int, float64, any.
	var (
		scanInt  int
		scanDate time.Time
		scanDur  time.Duration
		scanUUID [16]byte
		scanUStr string
		scanUByt []byte
		scanJSON []byte
		scanF64  float64
		scanAny  any
	)
	if err := d.QueryRow(ctx, `from rich | filter id == 1 | select { id, d, tm, u, u, u, j, f, p }`).Scan(
		&scanInt, &scanDate, &scanDur, &scanUUID, &scanUStr, &scanUByt, &scanJSON, &scanF64, &scanAny,
	); err != nil {
		t.Fatalf("Scan rich: %v", err)
	}
	if scanInt != 1 || scanUUID != wantUUID || scanUStr != "01020304-0506-0708-090a-0b0c0d0e0f10" ||
		!bytes.Equal(scanUByt, wantUUID[:]) || string(scanJSON) != `{"a": 1}` || scanF64 != 1.5 || scanAny == nil {
		t.Fatalf("unexpected direct Scan values: int=%d u=%q j=%q f=%v", scanInt, scanUStr, scanJSON, scanF64)
	}

	// Scan error paths.
	rows, err := d.Query(ctx, `from rich | filter id == 2`)
	if err != nil {
		t.Fatalf("Query row 2: %v", err)
	}
	defer func() { _ = rows.Close() }()
	// Scan before Next -> ErrInvalidArgument.
	if err := rows.Scan(&scanInt); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("Scan before Next err = %v", err)
	}
	if !rows.Next() {
		t.Fatal("expected row 2")
	}
	if err := rows.Scan(&scanInt); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("wrong dest count err = %v", err)
	}
	// Scan NULL into non-nullable fields and type mismatches.
	var b bool
	var i64 int64
	var f64 float64
	var str string
	var tm time.Time
	var dur time.Duration
	var u16 [16]byte
	if err := rows.Scan(nil); err == nil {
		t.Fatal("expected nil dest error")
	}
	for _, fn := range []func() error{
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { b }`).Scan(&b) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { st }`).Scan(&i64) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { f }`).Scan(&f64) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { txt }`).Scan(&str) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { ts }`).Scan(&tm) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { tm }`).Scan(&dur) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 2 | select { u }`).Scan(&u16) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { txt }`).Scan(&b) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { txt }`).Scan(&i64) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { txt }`).Scan(&f64) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&str) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&tm) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&dur) },
		func() error { return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&u16) },
		func() error {
			var bs []byte
			return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&bs)
		},
		func() error {
			var bad chan int
			return d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).Scan(&bad)
		},
	} {
		if err := fn(); !errors.Is(err, ghala.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument, got %v", err)
		}
	}

	// ScanStruct error paths: NULL into non-pointer struct, overflow, unsupported field type.
	if err := d.QueryRow(ctx, `from rich | filter id == 2 | select { p }`).ScanStruct(&struct {
		P pair `ghala:"p"`
	}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("NULL into non-ptr struct err = %v", err)
	}
	if err := d.QueryRow(ctx, `from rich | filter id == 1 | select { id }`).ScanStruct(&struct {
		ID chan int `ghala:"id"`
	}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("unsupported struct field err = %v", err)
	}
	if err := d.QueryRow(ctx, `select { n = 999 }`).ScanStruct(&struct {
		N int8 `ghala:"n"`
	}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("int8 overflow err = %v", err)
	}
	if err := d.QueryRow(ctx, `select { n = -1 }`).ScanStruct(&struct {
		N uint64 `ghala:"n"`
	}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("negative uint64 err = %v", err)
	}
}

type uuidScanner struct {
	got []byte
}

func (u *uuidScanner) Scan(src any) error {
	b, ok := src.([]byte)
	if !ok {
		return errors.New("expected []byte for UUID")
	}
	u.got = b
	return nil
}

type ExportedEmbedded struct {
	ID int64 `ghala:"id"`
}

type unexportedEmbeddedPtr struct {
	ID int64 `ghala:"id"`
}

type unexportedTaggedEmbedded struct {
	Hidden int64 `ghala:"hidden"`
}

func TestPublicAPISurfaceAndNestedPointers(t *testing.T) {
	ctx := t.Context()

	// All exported public structs belong to package ghala (zero internal/* aliases).
	for _, typ := range []reflect.Type{
		reflect.TypeFor[ghala.Stats](),
		reflect.TypeFor[ghala.PagerStats](),
		reflect.TypeFor[ghala.Metric](),
		reflect.TypeFor[ghala.ExecResult](),
		reflect.TypeFor[ghala.VerifyReport](),
		reflect.TypeFor[ghala.NamedParam](),
		reflect.TypeFor[ghala.SyntaxError](),
		reflect.TypeFor[ghala.SemanticError](),
	} {
		if typ.PkgPath() != "ghala.dev" {
			t.Fatalf("type %s has PkgPath %q, want \"ghala.dev\"", typ.Name(), typ.PkgPath())
		}
	}

	// WithEncryption eagerly clones key before Open.
	dir := t.TempDir()
	encPath := filepath.Join(dir, "enc.ghala")
	key := bytes.Repeat([]byte{0x5a}, 32)
	encOpt := ghala.WithEncryption(key)
	clear(key) // mutate caller slice before Open
	ed, err := ghala.Open(encPath, encOpt)
	if err != nil {
		t.Fatalf("Open after caller key clear: %v", err)
	}
	if _, err := ed.Exec(ctx, `create table k { id = int primary_key }`); err != nil {
		_ = ed.Close()
		t.Fatalf("enc DDL: %v", err)
	}
	if err := ed.Close(); err != nil {
		t.Fatalf("enc Close: %v", err)
	}
	// Re-open with the original key pattern (0x5a) to confirm it was preserved.
	ed2, err := ghala.Open(encPath, ghala.WithEncryption(bytes.Repeat([]byte{0x5a}, 32)), ghala.WithNoCreate(true))
	if err != nil {
		t.Fatalf("reopen encrypted with original key: %v", err)
	}
	_ = ed2.Close()

	// Prepare after Close returns ErrClosed.
	if _, err := ed.Prepare(ctx, "from k"); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("Prepare after Close err = %v, want ErrClosed", err)
	}

	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table nested_tbl {
			id = int primary_key,
			name = text,
			u = uuid
		}
		insert nested_tbl [
			{ id = 1, name = "a", u = "01020304-0506-0708-090a-0b0c0d0e0f10" },
			{ id = 2, name = null, u = null }
		]
	`); err != nil {
		t.Fatalf("DDL/insert: %v", err)
	}

	// Multi-level pointer-to-struct in dotted projections.
	type innerPtr struct {
		Name *string `ghala:"name"`
	}
	type outerPtr struct {
		Inner *innerPtr `ghala:"inner"`
	}
	type rootPtr struct {
		ID    int64     `ghala:"id"`
		Outer *outerPtr `ghala:"outer"`
	}
	rows, err := d.Query(ctx, `from nested_tbl | sort id | select { id, outer.inner.name = name }`)
	if err != nil {
		t.Fatalf("Query multi-ptr: %v", err)
	}
	var gotMulti []rootPtr
	for rows.Next() {
		var r rootPtr
		if err := rows.ScanStruct(&r); err != nil {
			_ = rows.Close()
			t.Fatalf("ScanStruct multi-ptr: %v", err)
		}
		gotMulti = append(gotMulti, r)
	}
	_ = rows.Close()
	if len(gotMulti) != 2 || gotMulti[0].Outer == nil || gotMulti[0].Outer.Inner == nil ||
		gotMulti[0].Outer.Inner.Name == nil || *gotMulti[0].Outer.Inner.Name != "a" ||
		gotMulti[1].Outer != nil {
		t.Fatalf("unexpected multi-ptr result: %+v", gotMulti)
	}

	// Rows.Scan rejects non-Scanner/non-Time struct; ScanStruct rejects scalar into struct.
	type plainStruct struct{ X int }
	var ps plainStruct
	if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { id }`).Scan(&ps); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("Scan(&plainStruct) err = %v, want ErrInvalidArgument", err)
	}
	if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { id }`).ScanStruct(&struct {
		ID plainStruct `ghala:"id"`
	}{}); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("ScanStruct scalar into struct err = %v, want ErrInvalidArgument", err)
	}

	// Exported embedded pointer struct & tagged/unexported embedded pointer struct.
	type embPtrHolder struct {
		*ExportedEmbedded
		unexportedTaggedEmbedded `       ghala:"bad"`
		Name                     string `ghala:"name"`
	}
	var ep embPtrHolder
	if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { id, name }`).ScanStruct(&ep); err != nil {
		t.Fatalf("ScanStruct exported embedded ptr: %v", err)
	}
	if ep.ExportedEmbedded == nil || ep.ID != 1 || ep.Name != "a" {
		t.Fatalf("unexpected embPtrHolder: %+v", ep)
	}
	type unexpPtrHolder struct {
		*unexportedEmbeddedPtr
		Name string `ghala:"name"`
	}
	var up unexpPtrHolder
	if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { id, name }`).ScanStruct(&up); err != nil {
		t.Fatalf("ScanStruct unexported embedded ptr: %v", err)
	}
	if up.unexportedEmbeddedPtr != nil || up.Name != "a" {
		t.Fatalf("unexpected unexpPtrHolder: %+v", up)
	}

	// UUID in vectorValueToAny returns []byte for sql.Scanner & *any.
	var us uuidScanner
	var uAny any
	if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { u, u }`).Scan(&us, &uAny); err != nil {
		t.Fatalf("Scan UUID scanner/any: %v", err)
	}
	if len(us.got) != 16 {
		t.Fatalf("uuidScanner got len=%d, want 16", len(us.got))
	}
	if _, ok := uAny.([]byte); !ok {
		t.Fatalf("uAny type = %T, want []byte", uAny)
	}

	// Alternating two destination struct types on the same *Rows.
	type altA struct {
		ID int64 `ghala:"id"`
	}
	type altB struct {
		ID   int64   `ghala:"id"`
		Name *string `ghala:"name"`
	}
	altRows, err := d.Query(ctx, `from nested_tbl | sort id | select { id, name }`)
	if err != nil {
		t.Fatalf("Query alt: %v", err)
	}
	if !altRows.Next() {
		t.Fatal("expected alt row 1")
	}
	var a altA
	if err := altRows.ScanStruct(&a); err != nil || a.ID != 1 {
		_ = altRows.Close()
		t.Fatalf("altA err=%v a=%+v", err, a)
	}
	if !altRows.Next() {
		t.Fatal("expected alt row 2")
	}
	var b altB
	if err := altRows.ScanStruct(&b); err != nil || b.ID != 2 || b.Name != nil {
		_ = altRows.Close()
		t.Fatalf("altB err=%v b=%+v", err, b)
	}
	_ = altRows.Close()

	// Concurrent ScanStruct goroutines under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				var out altB
				if err := d.QueryRow(ctx, `from nested_tbl | filter id == 1 | select { id, name }`).
					ScanStruct(&out); err != nil {
					t.Errorf("concurrent ScanStruct: %v", err)
					return
				}
				if out.ID != 1 || out.Name == nil || *out.Name != "a" {
					t.Errorf("concurrent ScanStruct unexpected: %+v", out)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestOpenSQLAndDBSQLDB(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "opensql.ghala")

	// OpenSQL with DSN query params + Option overrides.
	sqlDB, err := ghala.OpenSQL(
		dbPath+"?durability=os-crash&busy_timeout=1s",
		ghala.WithCacheSize(2<<20),
	)
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `create table t { id = int primary_key, v = text }`); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `insert t [{ id = $1, v = $2 }]`, 1, "one"); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("insert: %v", err)
	}
	var got string
	if err := sqlDB.QueryRowContext(ctx, `from t | filter id == $1 | select { v }`, 1).Scan(&got); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("select: %v", err)
	}
	if got != "one" {
		_ = sqlDB.Close()
		t.Fatalf("got = %q, want one", got)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("OpenSQL Close: %v", err)
	}

	// Reopen via ghala.Open (proves OpenSQL.Close released the exclusive lock & closed the engine).
	d, err := ghala.Open(dbPath, ghala.WithNoCreate(true))
	if err != nil {
		t.Fatalf("ghala.Open after OpenSQL.Close: %v", err)
	}
	defer func() { _ = d.Close() }()

	// (*DB).SQLDB() shares d without double-closing on sqlDB.Close() or d.Close().
	sdb1 := d.SQLDB()
	sdb2 := d.SQLDB()
	if sdb1 == nil || sdb1 != sdb2 {
		t.Fatalf("expected cached non-nil *sql.DB, got %v / %v", sdb1, sdb2)
	}
	if _, err := sdb1.ExecContext(ctx, `insert t [{ id = $1, v = $2 }]`, 2, "two"); err != nil {
		t.Fatalf("SQLDB insert: %v", err)
	}
	if err := sdb1.QueryRowContext(ctx, `from t | filter id == 2 | select { v }`).Scan(&got); err != nil ||
		got != "two" {
		t.Fatalf("SQLDB select = (%q, %v), want (two, nil)", got, err)
	}
	// Closing sdb1 leaves d open.
	if err := sdb1.Close(); err != nil {
		t.Fatalf("sdb1.Close: %v", err)
	}
	var nativeGot string
	if err := d.QueryRow(ctx, `from t | filter id == 2 | select { v }`).Scan(&nativeGot); err != nil ||
		nativeGot != "two" {
		t.Fatalf("native query after sdb1.Close = (%q, %v)", nativeGot, err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("d.Close: %v", err)
	}

	// OpenSQL with DSN encryption_key overridden by WithEncryption Option.
	encPath := filepath.Join(t.TempDir(), "enc_override.ghala")
	dsnKeyHex := "0000000000000000000000000000000000000000000000000000000000000001"
	optKey := bytes.Repeat([]byte{0x7e}, 32)
	encDB, err := ghala.OpenSQL(encPath+"?encryption_key="+dsnKeyHex, ghala.WithEncryption(optKey))
	if err != nil {
		t.Fatalf("OpenSQL WithEncryption override: %v", err)
	}
	if _, err := encDB.ExecContext(ctx, `create table k { id = int primary_key }`); err != nil {
		_ = encDB.Close()
		t.Fatalf("encDB DDL: %v", err)
	}
	if err := encDB.Close(); err != nil {
		t.Fatalf("encDB.Close: %v", err)
	}
	// Reopen with optKey confirms optKey won over DSN key.
	reopenDB, err := ghala.Open(encPath, ghala.WithEncryption(optKey), ghala.WithNoCreate(true))
	if err != nil {
		t.Fatalf("reopen encrypted with optKey: %v", err)
	}
	_ = reopenDB.Close()
}

func TestDB_ConcurrentCloseAndSQLDB(t *testing.T) {
	ctx := t.Context()
	for range 25 {
		d, err := ghala.Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		var (
			wg  sync.WaitGroup
			sdb *sql.DB
		)
		wg.Go(func() {
			sdb = d.SQLDB()
		})
		wg.Go(func() {
			if cerr := d.Close(); cerr != nil {
				t.Errorf("Close: %v", cerr)
			}
		})
		wg.Wait()
		if sdb != nil {
			if err := sdb.PingContext(ctx); err == nil {
				_ = sdb.Close()
				t.Fatal("SQLDB returned live *sql.DB after concurrent DB.Close()")
			}
		}
	}
}

func TestDB_Vacuum(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "vac_pub.db")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	d, err := ghala.Open(dbPath, ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table notes { id = int primary_key autoincrement, body = text };
	`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	big := strings.Repeat("vacuum-public-api-", 600)
	for i := range 20 {
		if _, err := d.Exec(ctx, `insert notes [{ body = $body }]`, ghala.NamedParam{
			Name:  "body",
			Value: fmt.Sprintf("%s-%d", big, i),
		}); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if _, err := d.Exec(ctx, `from notes | filter id <= 15 | delete`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	beforePages := d.Stats().Pager.FreePagesAvailable + d.Stats().Pager.FreePagesPending
	_ = beforePages

	if err := d.Vacuum(ctx); err != nil {
		t.Fatalf("d.Vacuum: %v", err)
	}
	if _, err := d.Exec(ctx, `vacuum`); err != nil {
		t.Fatalf("Exec(vacuum): %v", err)
	}
	st := d.Stats()
	if st.Pager.FreePagesAvailable != 0 || st.Pager.FreePagesPending != 0 {
		t.Fatalf("expected 0 free pages after Vacuum, got %+v", st.Pager)
	}

	var cnt int64
	if err := d.QueryRow(ctx, `from notes | aggregate { n = count id }`).Scan(&cnt); err != nil {
		t.Fatalf("QueryRow count: %v", err)
	}
	if cnt != 5 {
		t.Fatalf("post-vacuum row count = %d, want 5", cnt)
	}
	if _, err := d.Exec(ctx, `insert notes [{ body = "next" }]`); err != nil {
		t.Fatalf("post-vacuum insert: %v", err)
	}
}

func TestDB_DumpAndRestorePublicAPI(t *testing.T) {
	ctx := t.Context()
	src, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()
	if _, err := src.Exec(ctx, `
		create table docs { id = int primary_key, data = blob, msg = text };
		insert docs [{ id = 1, data = x"deadbeef", msg = "hello" }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var buf bytes.Buffer
	if err := src.Dump(ctx, &buf); err != nil {
		t.Fatalf("Dump: %v", err)
	}

	dst, err := ghala.Open(filepath.Join(t.TempDir(), "restored.db"))
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Restore(ctx, &buf); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	var msg string
	if err := dst.QueryRow(ctx, `from docs | filter id == 1 | select { msg }`).Scan(&msg); err != nil {
		t.Fatalf("QueryRow: %v", err)
	}
	if msg != "hello" {
		t.Fatalf("restored msg = %q, want hello", msg)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := dst.Dump(cctx, &buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Dump = %v, want Canceled", err)
	}
	roPath := filepath.Join(t.TempDir(), "ro.db")
	rwInit, err := ghala.Open(roPath)
	if err != nil {
		t.Fatalf("Open roInit: %v", err)
	}
	_ = rwInit.Close()
	roDB, err := ghala.Open(roPath, ghala.WithReadOnly(true))
	if err != nil {
		t.Fatalf("Open roDB: %v", err)
	}
	if err := roDB.Restore(ctx, strings.NewReader("")); !errors.Is(err, ghala.ErrReadOnly) {
		_ = roDB.Close()
		t.Fatalf("ro Restore = %v, want ErrReadOnly", err)
	}
	_ = roDB.Close()
	if err := roDB.Dump(ctx, &buf); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("closed Dump = %v, want ErrClosed", err)
	}
	if err := roDB.Restore(ctx, strings.NewReader("")); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("closed Restore = %v, want ErrClosed", err)
	}
}

func TestDB_DumpSchemaAndOptionToDSNParity(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create enum Role { admin = 0, member = 1 };
		create table users {
			id = int primary_key,
			name = text not_null,
			role = Role not_null
		};
		create index idx_users_name on users { name };
		insert users [{ id = 1, name = "secret_row_data", role = Role.admin }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var schemaBuf bytes.Buffer
	if err := d.DumpSchema(ctx, &schemaBuf); err != nil {
		t.Fatalf("DumpSchema: %v", err)
	}
	ddl := schemaBuf.String()
	if !strings.Contains(ddl, "create table users") || !strings.Contains(ddl, "idx_users_name") {
		t.Fatalf("DumpSchema missing DDL:\n%s", ddl)
	}
	if strings.Contains(ddl, "secret_row_data") || strings.Contains(ddl, "insert ") {
		t.Fatalf("DumpSchema leaked row data:\n%s", ddl)
	}

	fresh, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	if err := fresh.Restore(ctx, strings.NewReader(ddl)); err != nil {
		t.Fatalf("Restore DumpSchema output: %v", err)
	}
	var cnt int64
	if err := fresh.QueryRow(ctx, `from users | aggregate { c = count this }`).Scan(&cnt); err != nil {
		t.Fatalf("count: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("DumpSchema restore row count = %d, want 0", cnt)
	}

	// Verify Option-over-DSN precedence and parity via OpenSQL for all string-serializable options.
	key := bytes.Repeat([]byte{0x7a}, 32)
	dbPath := filepath.Join(t.TempDir(), "parity.ghala")
	dsn := dbPath + "?durability=process-crash&cache_size=2097152&work_mem=1048576" +
		"&max_wal_size=8388608&max_value_bytes=65536&busy_timeout=1500ms" +
		"&auto_checkpoint=32&read_only=false" +
		"&no_create=false&reserved_bytes=32&plan_cache_size=16"
	sqlDB, err := ghala.OpenSQL(dsn, ghala.WithEncryption(key), ghala.WithPlanCacheSize(32))
	if err != nil {
		t.Fatalf("OpenSQL parity: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `create table t { id = int primary_key }; insert t [{ id = 1 }];`); err != nil {
		_ = sqlDB.Close()
		t.Fatalf("OpenSQL Exec: %v", err)
	}
	_ = sqlDB.Close()

	roSQL, err := ghala.OpenSQL(dbPath+"?read_only=true", ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("OpenSQL read_only: %v", err)
	}
	defer func() { _ = roSQL.Close() }()
	var got int64
	if err := roSQL.QueryRowContext(ctx, `from t | select { id }`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("OpenSQL ro query = (%d, %v), want (1, nil)", got, err)
	}
	if _, err := roSQL.ExecContext(ctx, `insert t [{ id = 2 }]`); !errors.Is(err, ghala.ErrReadOnly) {
		t.Fatalf("OpenSQL ro write = %v, want ErrReadOnly", err)
	}
	_ = roSQL.Close()
	noCreateSQL, err := ghala.OpenSQL(dbPath+"?no_create=true", ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("OpenSQL no_create: %v", err)
	}
	_ = noCreateSQL.Close()
}

func TestPublicAPI_SentinelsUnimplementedAndGrammarHeadroom(t *testing.T) {
	ctx := t.Context()
	if errors.Is(ghala.ErrUnsupportedFormat, ghala.ErrCorrupt) {
		t.Fatal("ErrUnsupportedFormat must be distinct from ErrCorrupt")
	}
	if errors.Is(ghala.ErrBufferPoolExhausted, ghala.ErrMemoryLimitExceeded) {
		t.Fatal("ErrBufferPoolExhausted must be distinct from ErrMemoryLimitExceeded")
	}

	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	// v1.x DDL keyword headroom: filter, rekey, attach remain valid unquoted identifiers.
	if _, err := d.Exec(ctx, `
		create table headroom { id = int primary_key, filter = text, rekey = int, attach = bool };
		insert headroom [{ id = 1, filter = "ok", rekey = 2, attach = true }];
	`); err != nil {
		t.Fatalf("headroom identifiers DDL/DML: %v", err)
	}
	var fVal string
	if err := d.QueryRow(ctx, `from headroom | select { filter }`).Scan(&fVal); err != nil || fVal != "ok" {
		t.Fatalf("headroom select = (%q, %v), want (\"ok\", nil)", fVal, err)
	}

	// Deterministic ErrUnimplemented across parsed-but-unexecuted PRQL constructs.
	unimplQueries := []string{
		`from headroom | loop (take 1)`,
		`from headroom | aggregate { n = concat_array id }`,
		`from headroom | derive { r = tuple_reverse filter }`,
		`from headroom | filter (all [true])`,
		`from headroom | filter (any [true])`,
	}
	for _, q := range unimplQueries {
		if _, err := d.Query(ctx, q); !errors.Is(err, ghala.ErrUnimplemented) {
			t.Fatalf("Query(%q) err = %v, want ErrUnimplemented", q, err)
		} else if errors.Is(err, ghala.ErrInvalidArgument) {
			t.Fatalf("Query(%q) err %v must not match ErrInvalidArgument", q, err)
		}
	}

	// Future alter / filtered index forms fail without partial schema mutation.
	for _, futureDDL := range []string{
		`alter type Foo add a = int`,
		`alter enum Status add member = 3`,
		`create index idx_h on headroom { rekey } filter (rekey > 0)`,
	} {
		if _, err := d.Exec(ctx, futureDDL); err == nil {
			t.Fatalf("expected error for future DDL %q", futureDDL)
		}
	}
}

func TestWithUnlimitedWorkMem(t *testing.T) {
	ctx := t.Context()

	if _, err := ghala.Open(
		":memory:",
		ghala.WithUnlimitedWorkMem(),
		ghala.WithWorkMem(1024),
	); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("Unlimited+WorkMem err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.Open(
		":memory:",
		ghala.WithWorkMem(1024),
		ghala.WithUnlimitedWorkMem(),
	); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("WorkMem+Unlimited err = %v, want ErrInvalidArgument", err)
	}
	dZero, err := ghala.Open(":memory:", ghala.WithUnlimitedWorkMem(), ghala.WithWorkMem(0))
	if err != nil {
		t.Fatalf("Unlimited+WorkMem(0) failed: %v", err)
	}
	_ = dZero.Close()

	// Prove a tiny WorkMemBytes fails the same sort/DML workload that UnlimitedWorkMem completes.
	tiny, err := ghala.Open(":memory:", ghala.WithWorkMem(128))
	if err != nil {
		t.Fatalf("Open tiny: %v", err)
	}
	defer func() { _ = tiny.Close() }()
	unlim, err := ghala.Open(":memory:", ghala.WithUnlimitedWorkMem())
	if err != nil {
		t.Fatalf("Open unlimited: %v", err)
	}
	defer func() { _ = unlim.Close() }()

	setup := `create table nums { id = int primary_key, payload = text };`
	if _, err := tiny.Exec(ctx, setup); err != nil {
		t.Fatalf("tiny create: %v", err)
	}
	if _, err := unlim.Exec(ctx, setup); err != nil {
		t.Fatalf("unlim create: %v", err)
	}
	for i := range 25 {
		q := fmt.Sprintf(`insert nums [{ id = %d, payload = "%s" }]`, i, strings.Repeat("x", 128))
		if _, err := tiny.Exec(ctx, q); err != nil {
			t.Fatalf("tiny insert %d: %v", i, err)
		}
		if _, err := unlim.Exec(ctx, q); err != nil {
			t.Fatalf("unlim insert %d: %v", i, err)
		}
	}

	sortQuery := `from nums | sort { -id } | select { id, payload }`
	rows, err := tiny.Query(ctx, sortQuery)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		_ = rows.Close()
	}
	if !errors.Is(err, ghala.ErrMemoryLimitExceeded) {
		t.Fatalf("tiny sort err = %v, want ErrMemoryLimitExceeded", err)
	}

	uRows, err := unlim.Query(ctx, sortQuery)
	if err != nil {
		t.Fatalf("unlimited sort query: %v", err)
	}
	var count int
	for uRows.Next() {
		count++
	}
	if err := uRows.Err(); err != nil {
		_ = uRows.Close()
		t.Fatalf("unlimited sort rows: %v", err)
	}
	_ = uRows.Close()
	if count != 25 {
		t.Fatalf("unlimited sort rows = %d, want 25", count)
	}

	// Prove newStmtContext enforces tight WorkMem (and bypasses under WithUnlimitedWorkMem).
	ddlStmt := `create text index idx_nums_payload on nums { payload }`
	if _, err := tiny.Exec(ctx, ddlStmt); !errors.Is(err, ghala.ErrMemoryLimitExceeded) {
		t.Fatalf("tiny DDL err = %v, want ErrMemoryLimitExceeded", err)
	}
	if _, err := unlim.Exec(ctx, ddlStmt); err != nil {
		t.Fatalf("unlimited DDL err = %v", err)
	}

	// Prove OpenSQL rejects conflicting DSN work_mem + Option and accepts compatible WithWorkMem(0).
	if _, err := ghala.OpenSQL(":memory:?work_mem=unlimited", ghala.WithWorkMem(1024)); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("OpenSQL unlimited+WorkMem err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.OpenSQL(":memory:?work_mem=1024", ghala.WithUnlimitedWorkMem()); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("OpenSQL 1024+Unlimited err = %v, want ErrInvalidArgument", err)
	}
	sqlUnlim, err := ghala.OpenSQL(":memory:?work_mem=unlimited", ghala.WithWorkMem(0))
	if err != nil {
		t.Fatalf("OpenSQL unlimited+WorkMem(0) failed: %v", err)
	}
	_ = sqlUnlim.Close()
}

func TestDB_StorageStats(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := d.Exec(ctx, `
		create table notes { id = int primary_key, body = text not_null };
		insert notes [{ id = 1, body = "`+strings.Repeat("x", 6000)+`" }];
	`); err != nil {
		_ = d.Close()
		t.Fatalf("Exec: %v", err)
	}

	full, err := d.StorageStats(ctx)
	if err != nil {
		_ = d.Close()
		t.Fatalf("StorageStats default: %v", err)
	}
	if len(full) != 2 || full[0].Kind != "table" || full[1].Kind != "toast" || full[1].PageCount == 0 {
		_ = d.Close()
		t.Fatalf("unexpected default StorageStats: %+v", full)
	}

	noToast, err := d.StorageStats(ctx, ghala.WithIncludeToast(false))
	if err != nil {
		_ = d.Close()
		t.Fatalf("StorageStats WithIncludeToast(false): %v", err)
	}
	if len(noToast) != 1 || noToast[0].Kind != "table" {
		_ = d.Close()
		t.Fatalf("expected only table entry with WithIncludeToast(false), got %+v", noToast)
	}

	_ = d.Close()
	if _, err := d.StorageStats(ctx); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("expected ErrClosed after Close, got %v", err)
	}
}

func TestDB_ActiveReaders(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	d, err := ghala.Open(":memory:", ghala.WithTrackReaderStacks(true), ghala.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := d.Exec(ctx, `create table items { id = int primary_key }`); err != nil {
		_ = d.Close()
		t.Fatalf("create: %v", err)
	}
	rtx, err := d.BeginRead(ctx)
	if err != nil {
		_ = d.Close()
		t.Fatalf("BeginRead: %v", err)
	}
	now = now.Add(15 * time.Millisecond)

	readers := d.ActiveReaders()
	if len(readers) != 1 ||
		readers[0].Age != 15*time.Millisecond ||
		!strings.Contains(readers[0].Stack, "TestDB_ActiveReaders") {
		_ = rtx.Close()
		_ = d.Close()
		t.Fatalf("unexpected ActiveReaders: %+v", readers)
	}
	_ = rtx.Close()
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := d.ActiveReaders(); got != nil {
		t.Fatalf("expected nil ActiveReaders on closed DB, got %+v", got)
	}
}

func TestDB_ActiveReaders_OpenReaderAt(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "src.ghala")
	src, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	if _, err := src.Exec(ctx, `create table items { id = int primary_key }`); err != nil {
		_ = src.Close()
		t.Fatalf("create: %v", err)
	}
	if _, err := src.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		_ = src.Close()
		t.Fatalf("CheckpointRestart: %v", err)
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close src: %v", err)
	}

	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	now := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	d, err := ghala.OpenReaderAt(
		ctx,
		bytes.NewReader(raw),
		int64(len(raw)),
		ghala.WithTrackReaderStacks(true),
		ghala.WithNow(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = d.Close() }()

	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	now = now.Add(22 * time.Millisecond)

	readers := d.ActiveReaders()
	if len(readers) != 1 ||
		readers[0].Age != 22*time.Millisecond ||
		!strings.Contains(readers[0].Stack, "TestDB_ActiveReaders_OpenReaderAt") {
		t.Fatalf("unexpected OpenReaderAt ActiveReaders: %+v", readers)
	}
}

func TestDB_Explain(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(":memory:", ghala.WithWorkMem(2<<20))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := d.Exec(ctx, `
		create table notes { id = int primary_key, tag = text not_null };
		insert notes [{ id = 1, tag = "go" }, { id = 2, tag = "db" }];
	`); err != nil {
		_ = d.Close()
		t.Fatalf("Exec: %v", err)
	}

	rep, err := d.Explain(
		ctx,
		`from notes | filter tag == $1 | select { id }`,
		ghala.WithExplainAnalyze(true),
		ghala.WithExplainArgs("db"),
	)
	if err != nil {
		_ = d.Close()
		t.Fatalf("Explain: %v", err)
	}
	if !rep.Analyze || rep.Text == "" || rep.WorkMemLimitBytes != 2<<20 || rep.WorkMemPeakBytes <= 0 {
		_ = d.Close()
		t.Fatalf("unexpected ExplainReport: %+v", rep)
	}
	if rep.Plan.Name == "" {
		_ = d.Close()
		t.Fatalf("expected populated Plan tree: %+v", rep)
	}

	rawJSON, err := json.Marshal(rep)
	if err != nil {
		_ = d.Close()
		t.Fatalf("json.Marshal ExplainReport: %v", err)
	}
	if !strings.Contains(string(rawJSON), `"compile_duration_ns"`) ||
		!strings.Contains(string(rawJSON), `"duration_ns"`) {
		_ = d.Close()
		t.Fatalf("expected *_ns wire keys in ExplainReport JSON: %s", rawJSON)
	}
	var roundTrip ghala.ExplainReport
	if err := json.Unmarshal(rawJSON, &roundTrip); err != nil {
		_ = d.Close()
		t.Fatalf("json.Unmarshal ExplainReport: %v", err)
	}
	if roundTrip.CompileDuration != rep.CompileDuration ||
		roundTrip.Plan.Stats == nil ||
		roundTrip.Plan.Stats.Duration != rep.Plan.Stats.Duration {
		_ = d.Close()
		t.Fatalf("ExplainReport JSON duration round-trip mismatch: got=%+v want=%+v", roundTrip, rep)
	}

	_ = d.Close()
	if _, err := d.Explain(ctx, `from notes`); !errors.Is(err, ghala.ErrClosed) {
		t.Fatalf("expected ErrClosed after Close, got %v", err)
	}
}

func TestDB_SlowQueryLog(t *testing.T) {
	ctx := t.Context()
	if _, err := ghala.Open(":memory:", ghala.WithSlowQueryLog(-time.Millisecond, 10)); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("negative threshold err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.Open(":memory:", ghala.WithSlowQueryLog(0, -1)); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("negative capacity err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ghala.Open(":memory:", ghala.WithSlowQueryLog(0, 5000)); !errors.Is(
		err,
		ghala.ErrInvalidArgument,
	) {
		t.Fatalf("oversize capacity err = %v, want ErrInvalidArgument", err)
	}

	d, err := ghala.Open(":memory:", ghala.WithSlowQueryLog(0, 8))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := d.Exec(ctx, `create table items { id = int primary_key, secret = text not_null }`); err != nil {
		_ = d.Close()
		t.Fatalf("create: %v", err)
	}
	if _, err := d.Exec(ctx, `insert items [{ id = 1, secret = "dont_leak_me" }]`); err != nil {
		_ = d.Close()
		t.Fatalf("insert: %v", err)
	}

	entries := d.SlowQueries()
	if len(entries) != 2 || strings.Contains(entries[1].Query, "dont_leak_me") {
		_ = d.Close()
		t.Fatalf("unexpected DB.SlowQueries: %+v", entries)
	}

	rows, err := d.Query(ctx, `from information_schema.slow_queries`)
	if err != nil {
		_ = d.Close()
		t.Fatalf("query slow_queries: %v", err)
	}
	count := 0
	for rows.Next() {
		count++
	}
	_ = rows.Close()
	if count < 2 {
		_ = d.Close()
		t.Fatalf("expected >= 2 rows in information_schema.slow_queries, got %d", count)
	}

	_ = d.Close()
	if got := d.SlowQueries(); got != nil {
		t.Fatalf("expected nil SlowQueries on closed DB, got %+v", got)
	}
}

func TestVerify_PreservesPartialReportOnError(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "partial_verify.ghala")

	d, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := d.Exec(ctx, `
		create table t1 { id = int primary_key, v = text not_null };
		insert t1 [{ id = 1, v = "ok" }];
	`); err != nil {
		_ = d.Close()
		t.Fatalf("Exec: %v", err)
	}
	stats, err := d.StorageStats(ctx)
	if err != nil {
		_ = d.Close()
		t.Fatalf("StorageStats: %v", err)
	}
	var t1Root uint32
	for _, s := range stats {
		if s.TableName == "t1" && s.Kind == "table" {
			t1Root = s.RootPageID
			break
		}
	}
	if t1Root == 0 {
		_ = d.Close()
		t.Fatal("failed to locate t1 RootPageID")
	}
	if _, err := d.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		_ = d.Close()
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Corrupt byte inside t1's root page while keeping Page 0, freelist, and sys_schema valid.
	f, err := os.OpenFile(dbPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	var b [1]byte
	off := int64(t1Root)*8192 + 50
	if _, err := f.ReadAt(b[:], off); err != nil {
		_ = f.Close()
		t.Fatalf("ReadAt: %v", err)
	}
	b[0] ^= 0xff
	if _, err := f.WriteAt(b[:], off); err != nil {
		_ = f.Close()
		t.Fatalf("WriteAt: %v", err)
	}
	_ = f.Close()

	rep, err := ghala.VerifyFile(ctx, dbPath)
	if !errors.Is(err, ghala.ErrCorrupt) {
		t.Fatalf("VerifyFile err = %v, want ErrCorrupt", err)
	}
	if rep.TotalPages == 0 || rep.SchemaPages == 0 {
		t.Fatalf("expected partial VerifyReport preserved on error, got %+v", rep)
	}

	ro, err := ghala.Open(dbPath, ghala.WithReadOnly(true))
	if err != nil {
		t.Fatalf("Open read-only: %v", err)
	}
	defer func() { _ = ro.Close() }()

	dbRep, err := ro.Verify(ctx)
	if !errors.Is(err, ghala.ErrCorrupt) || dbRep.TotalPages == 0 || dbRep.SchemaPages == 0 {
		t.Fatalf("DB.Verify partial report=%+v err=%v", dbRep, err)
	}
	rtx, err := ro.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	rtxRep, err := rtx.Verify(ctx)
	if !errors.Is(err, ghala.ErrCorrupt) || rtxRep.TotalPages == 0 || rtxRep.SchemaPages == 0 {
		t.Fatalf("ReadTx.Verify partial report=%+v err=%v", rtxRep, err)
	}
	_ = rtx.Close()
	_ = ro.Close()

	rw, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	defer func() { _ = rw.Close() }()
	wtx, err := rw.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	defer func() { _ = wtx.Rollback() }()
	wtxRep, err := wtx.Verify(ctx)
	if !errors.Is(err, ghala.ErrCorrupt) || wtxRep.TotalPages == 0 || wtxRep.SchemaPages == 0 {
		t.Fatalf("WriteTx.Verify partial report=%+v err=%v", wtxRep, err)
	}
}

func TestMaterializedRowsScanAndDefinedTypes(t *testing.T) {
	d, err := ghala.Open(filepath.Join(t.TempDir(), "mat_scan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := t.Context()
	if _, err := d.Exec(ctx, `create table items { id = int primary_key, name = text, raw = blob }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	retRows, err := d.Query(
		ctx,
		`insert items [ { id = 7, name = "seven", raw = $1 } ] | returning { id, name, raw }`,
		[]byte{1, 2},
	)
	if err != nil {
		t.Fatalf("insert returning: %v", err)
	}
	// Before Next(), Scan and ScanStruct reject with ErrInvalidArgument.
	var preID int64
	if err := retRows.Scan(&preID); !errors.Is(err, ghala.ErrInvalidArgument) {
		_ = retRows.Close()
		t.Fatalf("pre-Next Scan err = %v, want ErrInvalidArgument", err)
	}
	type itemRow struct {
		ID   int64  `ghala:"id"`
		Name string `ghala:"name"`
		Raw  []byte `ghala:"raw"`
	}
	var preItem itemRow
	if err := retRows.ScanStruct(&preItem); !errors.Is(err, ghala.ErrInvalidArgument) {
		_ = retRows.Close()
		t.Fatalf("pre-Next ScanStruct err = %v, want ErrInvalidArgument", err)
	}
	if !retRows.Next() {
		t.Fatalf("retRows.Next: %v", retRows.Err())
	}
	if err := retRows.ScanStruct(&preItem); err != nil {
		_ = retRows.Close()
		t.Fatalf("retRows.ScanStruct: %v", err)
	}
	if preItem.ID != 7 || preItem.Name != "seven" || !bytes.Equal(preItem.Raw, []byte{1, 2}) {
		_ = retRows.Close()
		t.Fatalf("unexpected retRows item: %+v", preItem)
	}
	_ = retRows.Close()

	// Defined scalar types still scan via vector path.
	type myID int64
	type myName string
	var (
		gotID   myID
		gotName myName
	)
	if err := d.QueryRow(
		ctx,
		`from items | filter id == 7 | select { id, name }`,
	).Scan(&gotID, &gotName); err != nil {
		t.Fatalf("Scan defined types: %v", err)
	}
	if gotID != 7 || gotName != "seven" {
		t.Fatalf("unexpected defined values: %v %q", gotID, gotName)
	}

	// Explain rows support ScanStruct too.
	type explainRow struct {
		Plan string `ghala:"plan"`
	}
	var exp explainRow
	if err := d.QueryRow(ctx, `explain from items | select { id }`).ScanStruct(&exp); err != nil || exp.Plan == "" {
		t.Fatalf("explain ScanStruct err=%v exp=%+v", err, exp)
	}

	// Steady-state ScanStruct on autocommit materialized rows is 0 allocs.
	for i := range 20 {
		if _, err := d.Exec(ctx, `insert items [ { id = $1, name = $2 } ]`, int64(100+i), "bulk"); err != nil {
			t.Fatalf("insert bulk %d: %v", i, err)
		}
	}
	type smallItem struct {
		ID int64 `ghala:"id"`
	}
	allocRows, err := d.Query(ctx, `from items | sort id | select { id }`)
	if err != nil {
		t.Fatalf("query bulk: %v", err)
	}
	defer func() { _ = allocRows.Close() }()
	if !allocRows.Next() {
		t.Fatalf("warmup Next: %v", allocRows.Err())
	}
	var si smallItem
	if err := allocRows.ScanStruct(&si); err != nil {
		t.Fatalf("warmup ScanStruct: %v", err)
	}
	allocs := testing.AllocsPerRun(10, func() {
		if !allocRows.Next() {
			t.Fatalf("alloc Next: %v", allocRows.Err())
		}
		if err := allocRows.ScanStruct(&si); err != nil {
			t.Fatalf("alloc ScanStruct: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("materialized ScanStruct allocs = %.1f, want 0", allocs)
	}
}

func TestSQLDB_PublicSyntaxAndSemanticErrors(t *testing.T) {
	ctx := t.Context()

	checkSQL := func(t *testing.T, sqlDB *sql.DB) {
		t.Helper()
		var synErr *ghala.SyntaxError
		rowsSyn, err := sqlDB.QueryContext(ctx, `from ( broken`)
		if rowsSyn != nil {
			_ = rowsSyn.Err()
			_ = rowsSyn.Close()
		}
		if !errors.As(err, &synErr) {
			t.Fatalf("QueryContext syntax err = %T (%v), want *ghala.SyntaxError", err, err)
		}

		var semErr *ghala.SemanticError
		rowsSem, err := sqlDB.QueryContext(ctx, `from nonexistent_table | select { id }`)
		if rowsSem != nil {
			_ = rowsSem.Err()
			_ = rowsSem.Close()
		}
		if !errors.As(err, &semErr) || !errors.Is(err, ghala.ErrNotFound) {
			t.Fatalf("QueryContext semantic err = %T (%v), want *ghala.SemanticError + ErrNotFound", err, err)
		}

		stmt, err := sqlDB.PrepareContext(ctx, `from items | filter id == $1 | select { name }`)
		if err != nil {
			t.Fatalf("PrepareContext valid: %v", err)
		}
		defer func() { _ = stmt.Close() }()

		var name string
		if err := stmt.QueryRowContext(ctx, 999999).Scan(&name); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("QueryRowContext missing = %v, want sql.ErrNoRows", err)
		}

		if _, err := sqlDB.ExecContext(ctx, `from ( broken`); !errors.As(err, &synErr) {
			t.Fatalf("ExecContext syntax err = %T (%v), want *ghala.SyntaxError", err, err)
		}
		if _, err := sqlDB.PrepareContext(ctx, `from items | select { missing_col }`); !errors.As(err, &semErr) {
			t.Fatalf("PrepareContext semantic err = %T (%v), want *ghala.SemanticError", err, err)
		}
	}

	const createItems = `create table items { id = int primary_key, name = text not_null }`

	t.Run("OpenSQL", func(t *testing.T) {
		sqlDB, err := ghala.OpenSQL(":memory:")
		if err != nil {
			t.Fatalf("OpenSQL: %v", err)
		}
		defer func() { _ = sqlDB.Close() }()
		if _, err := sqlDB.ExecContext(ctx, createItems); err != nil {
			t.Fatalf("create: %v", err)
		}
		checkSQL(t, sqlDB)
	})

	t.Run("DB_SQLDB", func(t *testing.T) {
		d, err := ghala.Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = d.Close() }()
		if _, err := d.Exec(ctx, createItems); err != nil {
			t.Fatalf("create: %v", err)
		}
		sqlDB := d.SQLDB()
		defer func() { _ = sqlDB.Close() }()
		checkSQL(t, sqlDB)
	})

	t.Run("sql_Open_registered", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "registered.ghala")
		sqlDB, err := sql.Open("ghala", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer func() { _ = sqlDB.Close() }()
		if _, err := sqlDB.ExecContext(ctx, createItems); err != nil {
			t.Fatalf("create: %v", err)
		}
		checkSQL(t, sqlDB)
	})
}
