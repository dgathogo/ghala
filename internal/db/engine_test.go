package db_test

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

// Ensure embed package is referenced when needed in tests.
var _ embed.FS

func openTestEngine(t *testing.T, opts db.Options) *db.Engine {
	t.Helper()
	if opts.FS == nil && opts.EmbedFS == nil {
		opts.FS = vfs.NewMemFS()
	}
	eng, err := db.Open(t.Context(), "test.db", opts)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestEngine_OpenOptionsMemoryEmbedReaderAtVerifyFile(t *testing.T) {
	ctx := t.Context()

	// Invalid options guards.
	if _, err := db.Open(ctx, "", db.Options{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("empty path err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(
		ctx,
		"a.db",
		db.Options{ReadOnly: true, NoCreate: true},
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("ReadOnly+NoCreate err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(
		ctx,
		"a.db",
		db.Options{BusyTimeout: -time.Millisecond},
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("negative BusyTimeout err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(ctx, "a.db", db.Options{WorkMemBytes: -1}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("negative WorkMemBytes err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(
		ctx,
		"a.db",
		db.Options{UnlimitedWorkMem: true, WorkMemBytes: 1024},
	); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("UnlimitedWorkMem+WorkMemBytes err = %v, want ErrInvalidArgument", err)
	}
	okUnlimZero, err := db.Open(ctx, ":memory:", db.Options{UnlimitedWorkMem: true, WorkMemBytes: 0})
	if err != nil {
		t.Fatalf("UnlimitedWorkMem+WorkMemBytes(0) err = %v", err)
	}
	_ = okUnlimZero.Close()
	if _, err := db.Open(
		ctx,
		"a.db",
		db.Options{MaxValueBytes: record.MaxAllowedValueBytes + 1},
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("oversized MaxValueBytes err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(ctx, "a.db", db.Options{EncryptionKey: []byte("short")}); !errors.Is(err, db.ErrInvalidKey) {
		t.Fatalf("short EncryptionKey err = %v, want ErrInvalidKey", err)
	}
	if _, err := db.OpenReaderAt(ctx, nil, 0, db.Options{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("nil ReaderAt err = %v, want ErrInvalidArgument", err)
	}

	// :memory: isolated MemFS, external OSFS/opts.FS for from_csv and backup.
	extDir := t.TempDir()
	csvPath := filepath.Join(extDir, "people.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	memEng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	if _, err := memEng.Exec(ctx, fmt.Sprintf(`create table people from_csv %q`, csvPath)); err != nil {
		_ = memEng.Close()
		t.Fatalf("from_csv on :memory: via OSFS: %v", err)
	}
	bkpPath := filepath.Join(extDir, "mem_backup.db")
	if _, err := memEng.Exec(ctx, `backup to $1`, bkpPath); err != nil {
		_ = memEng.Close()
		t.Fatalf("backup on :memory: to OSFS: %v", err)
	}
	if err := memEng.Close(); err != nil {
		t.Fatalf("memEng.Close: %v", err)
	}
	// VerifyFile on the OS backup file.
	rep, err := db.VerifyFile(ctx, bkpPath, db.Options{})
	if err != nil {
		t.Fatalf("VerifyFile(%s): %v", bkpPath, err)
	}
	if rep.VerifiedTables != 1 {
		t.Fatalf("VerifyFile VerifiedTables = %d, want 1", rep.VerifiedTables)
	}
	if _, err := db.VerifyFile(
		ctx,
		bkpPath,
		db.Options{UnlimitedWorkMem: true, WorkMemBytes: 1024},
	); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("VerifyFile UnlimitedWorkMem+WorkMemBytes err = %v, want ErrInvalidArgument", err)
	}

	// OpenReaderAt over the backup bytes.
	rawBytes, err := os.ReadFile(bkpPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", bkpPath, err)
	}
	if _, err := db.OpenReaderAt(
		ctx,
		bytes.NewReader(rawBytes),
		int64(len(rawBytes)),
		db.Options{UnlimitedWorkMem: true, WorkMemBytes: 1024},
	); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("OpenReaderAt UnlimitedWorkMem+WorkMemBytes err = %v, want ErrInvalidArgument", err)
	}
	raEng, err := db.OpenReaderAt(ctx, bytes.NewReader(rawBytes), int64(len(rawBytes)), db.Options{})
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	if !raEng.ReadOnly() {
		t.Fatalf("OpenReaderAt ReadOnly() = false, want true")
	}
	rows, err := raEng.Query(ctx, `from people | sort id | select { id, name }`)
	if err != nil {
		_ = raEng.Close()
		t.Fatalf("OpenReaderAt Query: %v", err)
	}
	var gotID int64
	var gotName string
	if !rows.Next() || rows.Scan(&gotID, &gotName) != nil || gotID != 1 || gotName != "alice" {
		_ = rows.Close()
		_ = raEng.Close()
		t.Fatalf("unexpected row from OpenReaderAt: id=%d name=%q err=%v", gotID, gotName, rows.Err())
	}
	_ = rows.Close()
	if _, err := raEng.Exec(ctx, `insert people [{ id = 3, name = "carol" }]`); !errors.Is(err, db.ErrReadOnly) {
		_ = raEng.Close()
		t.Fatalf("write on OpenReaderAt err = %v, want ErrReadOnly", err)
	}
	_ = raEng.Close()

	// EmbedFS forces ReadOnly.
	efs := fstest.MapFS{
		"sub/snap.db": &fstest.MapFile{Data: rawBytes},
	}
	embEng, err := db.Open(ctx, "sub/snap.db", db.Options{EmbedFS: efs})
	if err != nil {
		t.Fatalf("Open(EmbedFS): %v", err)
	}
	if !embEng.ReadOnly() {
		_ = embEng.Close()
		t.Fatalf("EmbedFS ReadOnly() = false, want true")
	}
	if _, err := embEng.Exec(ctx, `create table t { id = int }`); !errors.Is(err, db.ErrReadOnly) {
		_ = embEng.Close()
		t.Fatalf("write on EmbedFS err = %v, want ErrReadOnly", err)
	}
	_ = embEng.Close()

	// VerifyFile rejects :memory:.
	if _, err := db.VerifyFile(ctx, ":memory:", db.Options{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("VerifyFile(:memory:) err = %v, want ErrInvalidArgument", err)
	}
}

func TestEngine_PlanCacheExplainParamsAndReturning(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{PlanCacheSize: 2})

	if _, err := eng.Exec(ctx, `
create table items {
  id = int primary_key,
  name = text not_null,
  price = float,
  active = bool,
  payload = blob,
  created_at = timestamp
}
`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Parameter binding: positional + all supported Go types + NamedParam.
	ts := time.Date(2026, 5, 1, 12, 30, 0, 123000000, time.UTC)
	retRows, err := eng.Query(ctx, `
insert items [
  { id = $1, name = $2, price = $3, active = $4, payload = $5, created_at = $6 }
] | returning { id, name }
`, 1, "widget", 9.5, true, []byte{0xca, 0xfe}, ts)
	if err != nil {
		t.Fatalf("insert returning: %v", err)
	}
	cols := retRows.Columns()
	if len(cols) != 2 || cols[0] != "id" || cols[1] != "name" {
		_ = retRows.Close()
		t.Fatalf("returning columns = %v, want [id name]", cols)
	}
	var id int64
	var name string
	if !retRows.Next() || retRows.Scan(&id, &name) != nil || id != 1 || name != "widget" {
		_ = retRows.Close()
		t.Fatalf("returning scan failed: id=%d name=%q err=%v", id, name, retRows.Err())
	}
	if retRows.Next() {
		_ = retRows.Close()
		t.Fatalf("expected exactly 1 returning row")
	}
	_ = retRows.Close()

	// NamedParam binding in arbitrary order + record.Value + nil.
	if _, err := eng.Exec(ctx, `
insert items [{ id = $id, name = $nm, price = $pr, active = $act, payload = $pl, created_at = $ts }]
`,
		db.NamedParam{Name: "nm", Value: "gadget"},
		db.NamedParam{Name: "id", Value: int64(2)},
		db.NamedParam{Name: "pr", Value: nil},
		db.NamedParam{Name: "act", Value: record.BoolValue(false)},
		db.NamedParam{Name: "pl", Value: []byte("abc")},
		db.NamedParam{Name: "ts", Value: ts},
	); err != nil {
		t.Fatalf("NamedParam insert: %v", err)
	}

	// Unsupported Go type / mixed / invalid UTF-8 -> ErrInvalidArgument.
	if _, err := eng.Query(ctx, `from items | filter id == $1`, struct{}{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("unsupported param type err = %v, want ErrInvalidArgument", err)
	}
	if _, err := eng.Query(
		ctx,
		`from items | filter id == $1`,
		1,
		db.NamedParam{Name: "x", Value: 2},
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("mixed positional/named err = %v, want ErrInvalidArgument", err)
	}
	if _, err := eng.Query(
		ctx,
		`from items | filter name == $1`,
		string([]byte{0xff}),
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("invalid UTF-8 param err = %v, want ErrInvalidArgument", err)
	}

	// Plan cache hit/miss & LRU eviction (cap = 2).
	q1 := `from items | filter id == $1 | select { name }`
	q2 := `from items | filter id > $1 | select { id }`
	q3 := `from items | sort id | select { id, name }`

	drainOne := func(q string, args ...any) {
		t.Helper()
		r, err := eng.Query(ctx, q, args...)
		if err != nil {
			t.Fatalf("Query(%q): %v", q, err)
		}
		for r.Next() {
		}
		if err := r.Err(); err != nil {
			t.Fatalf("Rows.Err(%q): %v", q, err)
		}
		_ = r.Close()
	}

	drainOne(q1, 1) // miss 1
	drainOne(q1, 2) // hit 1
	drainOne(q2, 0) // miss 2
	drainOne(q3)    // miss 3 -> evicts q1 (LRU)
	st := eng.Stats()
	if st.PlanCacheHits != 1 || st.PlanCacheMisses != 3 || st.PlanCacheEntries != 2 {
		t.Fatalf("plan cache stats = %+v, want hits=1 misses=3 entries=2", st)
	}
	drainOne(q1, 1) // miss 4 (was evicted)
	if eng.Stats().PlanCacheMisses != 4 {
		t.Fatalf("expected q1 eviction miss, stats = %+v", eng.Stats())
	}

	// DDL bumps SchemaEpoch -> stale epoch entry not reused.
	if _, err := eng.Exec(ctx, `create index idx_items_name on items { name }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	drainOne(q1, 1) // miss 5 (new epoch)
	if eng.Stats().PlanCacheMisses != 5 {
		t.Fatalf("expected epoch miss after DDL, stats = %+v", eng.Stats())
	}

	// EXPLAIN and EXPLAIN ANALYZE (not cached, single "plan" column).
	for _, tc := range []struct {
		query       string
		wantAnalyze bool
	}{
		{`explain from items | filter id == 1 | select { name }`, false},
		{`explain analyze from items | filter id == 1 | select { name }`, true},
	} {
		r, err := eng.Query(ctx, tc.query)
		if err != nil {
			t.Fatalf("Query(%q): %v", tc.query, err)
		}
		if gotCols := r.Columns(); len(gotCols) != 1 || gotCols[0] != "plan" {
			_ = r.Close()
			t.Fatalf("%q columns = %v, want [plan]", tc.query, gotCols)
		}
		var planTxt string
		if !r.Next() || r.Scan(&planTxt) != nil || planTxt == "" {
			_ = r.Close()
			t.Fatalf("%q failed to read plan text: %v", tc.query, r.Err())
		}
		if tc.wantAnalyze && !strings.Contains(planTxt, "rows_out=") {
			_ = r.Close()
			t.Fatalf("EXPLAIN ANALYZE output missing runtime stats: %q", planTxt)
		}
		if !tc.wantAnalyze && strings.Contains(planTxt, "rows_out=") {
			_ = r.Close()
			t.Fatalf("plain EXPLAIN must not include runtime stats: %q", planTxt)
		}
		_ = r.Close()
	}

	// Negative PlanCacheSize disables caching completely.
	engNoCache := openTestEngine(t, db.Options{PlanCacheSize: -1})
	if _, err := engNoCache.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for range 2 {
		r, err := engNoCache.Query(ctx, `from t`)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		_ = r.Close()
	}
	if st := engNoCache.Stats(); st.PlanCacheHits != 0 || st.PlanCacheEntries != 0 {
		t.Fatalf("disabled plan cache recorded hits/entries: %+v", st)
	}
}

func TestEngine_TxFencingSavepointsMVCCInfoSchemaAndSession(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{})

	if _, err := eng.Exec(ctx, `
create table seq_tbl { id = int primary_key autoincrement, v = text }
insert seq_tbl [{ v = "committed" }]
`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Open ReadTx snapshot before WriteTx advances sequence.
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	// ReadTx rejects DML/DDL/tx-control.
	if _, err := rtx.Exec(ctx, `insert seq_tbl [{ v = "x" }]`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadTx insert err = %v, want ErrReadOnly", err)
	}
	if _, err := rtx.Exec(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("ReadTx begin err = %v, want ErrTxState", err)
	}

	// WriteTx advances sequence and creates a savepoint + rollback to.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert seq_tbl [{ v = "uncommitted_1" }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx insert 1: %v", err)
	}
	if _, err := wtx.Exec(ctx, `savepoint sp1`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("savepoint sp1: %v", err)
	}
	if _, err := wtx.Exec(ctx, `create table tmp_sp { x = int }`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("create table tmp_sp: %v", err)
	}
	if _, err := wtx.Exec(ctx, `rollback to sp1`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("rollback to sp1: %v", err)
	}
	if _, ok := wtx.Catalog().Table("tmp_sp"); ok {
		_ = wtx.Rollback()
		t.Fatalf("tmp_sp still visible in WriteTx catalog after rollback to sp1")
	}
	if _, err := wtx.Exec(ctx, `release sp1`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("release sp1: %v", err)
	}
	// WriteTx rejects raw PRQL begin/commit/rollback.
	if _, err := wtx.Exec(ctx, `commit`); !errors.Is(err, db.ErrTxState) {
		_ = wtx.Rollback()
		t.Fatalf("WriteTx raw commit err = %v, want ErrTxState", err)
	}

	// Concurrent MVCC information_schema.tables sequence_val:
	// ReadTx sees sequence_val == 1; WriteTx sees sequence_val == 2!
	readSeq := func(q func(string) (*db.Rows, error)) int64 {
		t.Helper()
		r, err := q(`from information_schema.tables | filter table_name == "seq_tbl" | select { sequence_val }`)
		if err != nil {
			t.Fatalf("query information_schema.tables: %v", err)
		}
		defer func() { _ = r.Close() }()
		var seq int64
		if !r.Next() || r.Scan(&seq) != nil {
			t.Fatalf("scan sequence_val: %v", r.Err())
		}
		return seq
	}
	if got := readSeq(func(q string) (*db.Rows, error) { return rtx.Query(ctx, q) }); got != 1 {
		_ = wtx.Rollback()
		t.Fatalf("ReadTx sequence_val = %d, want 1", got)
	}
	if got := readSeq(func(q string) (*db.Rows, error) { return wtx.Query(ctx, q) }); got != 2 {
		_ = wtx.Rollback()
		t.Fatalf("WriteTx sequence_val = %d, want 2", got)
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("wtx.Commit: %v", err)
	}
	// Existing ReadTx snapshot STILL sees 1!
	if got := readSeq(func(q string) (*db.Rows, error) { return rtx.Query(ctx, q) }); got != 1 {
		t.Fatalf("ReadTx after commit sequence_val = %d, want 1", got)
	}
	_ = rtx.Close()

	// Vacuum compacts on an open rw Engine.
	if _, err := eng.Exec(ctx, `vacuum`); err != nil {
		t.Fatalf("vacuum err = %v, want nil", err)
	}

	// Stateful Session: persistent let bindings, begin/commit/rollback, nested begin, dangling Close rollback.
	sess := eng.NewSession()
	defer func() { _ = sess.Close() }()

	if _, _, err := sess.Execute(ctx, `let target = "committed"`); err != nil {
		t.Fatalf("session let: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `commit`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("idle commit err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `begin`); err != nil {
		t.Fatalf("session begin: %v", err)
	}
	if inTx, ro := sess.InTx(); !inTx || ro {
		t.Fatalf("InTx = (%v, %v), want (true, false)", inTx, ro)
	}
	if _, _, err := sess.Execute(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("nested begin err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `insert seq_tbl [{ v = "sess_tmp" }]`); err != nil {
		t.Fatalf("session insert: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `rollback`); err != nil {
		t.Fatalf("session rollback: %v", err)
	}
	if inTx, _ := sess.InTx(); inTx {
		t.Fatalf("expected idle after rollback")
	}

	// Multi-statement idle script atomic rollback on error.
	if _, _, err := sess.Execute(ctx, `
insert seq_tbl [{ v = "atomic_should_rollback" }]
from missing_table
`); err == nil {
		t.Fatalf("expected error on missing_table in multi-statement script")
	}

	srows, _, err := sess.Execute(ctx, `from seq_tbl | filter v == target | select { v }`)
	if err != nil {
		t.Fatalf("session query with let: %v", err)
	}
	var v string
	if !srows.Next() || srows.Scan(&v) != nil || v != "committed" {
		_ = srows.Close()
		t.Fatalf("session query got (%q, %v)", v, srows.Err())
	}
	_ = srows.Close()

	// Dangling session write tx rolls back on Close.
	if _, _, err := sess.Execute(ctx, `begin`); err != nil {
		t.Fatalf("session begin 2: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("session Close: %v", err)
	}
	// Verify Engine can immediately BeginWrite after session Close.
	wtx2, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite after session Close: %v", err)
	}
	_ = wtx2.Rollback()
}

func TestEngine_GroupCommitUpdateCommitHookBusyTimeoutAndLock(t *testing.T) {
	ctx := t.Context()

	// 1. Advisory file lock conflict returns ErrLocked.
	fsys := vfs.NewMemFS()
	eng1, err := db.Open(ctx, "locked.db", db.Options{FS: fsys})
	if err != nil {
		t.Fatalf("Open eng1: %v", err)
	}
	if _, err := db.Open(ctx, "locked.db", db.Options{FS: fsys}); !errors.Is(err, db.ErrLocked) {
		_ = eng1.Close()
		t.Fatalf("second Open err = %v, want ErrLocked", err)
	}
	_ = eng1.Close()

	// 2. BusyTimeout expiry maps to ErrLocked, whereas caller ctx cancellation stays Canceled/DeadlineExceeded.
	var hookCalls atomic.Int64
	var schemaChangedCount atomic.Int64
	eng := openTestEngine(t, db.Options{
		BusyTimeout: 30 * time.Millisecond,
		TraceHooks: &db.TraceHooks{
			OnCommit: func(_ context.Context, info db.PhysicalCommitInfo) {
				if !info.Committed {
					return
				}
				hookCalls.Add(1)
				if info.SchemaChanged {
					schemaChangedCount.Add(1)
				}
			},
		},
	})
	if _, err := eng.Exec(ctx, `create table gc { id = int primary_key, who = int }`); err != nil {
		t.Fatalf("create table gc: %v", err)
	}

	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := eng.BeginWrite(ctx); !errors.Is(err, db.ErrLocked) {
		_ = wtx.Rollback()
		t.Fatalf("busy timeout BeginWrite err = %v, want ErrLocked", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.BeginWrite(cctx); !errors.Is(err, context.Canceled) {
		_ = wtx.Rollback()
		t.Fatalf("canceled BeginWrite err = %v, want context.Canceled", err)
	}
	_ = wtx.Rollback()

	// 3. Concurrent group-commit updates with mixed success/failure under -race.
	beforeHooks := hookCalls.Load()
	const workers = 6
	var wg sync.WaitGroup
	var errCount atomic.Int64
	for g := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			err := eng.Update(ctx, func(tx *db.WriteTx) error {
				if id%2 == 1 {
					if _, err := tx.Exec(ctx, fmt.Sprintf(`create table tmp_%d { x = int }`, id)); err != nil {
						return err
					}
					return errors.New("intentional abort")
				}
				_, err := tx.Exec(ctx, `insert gc [{ id = $1, who = $2 }]`, id+1, id)
				return err
			})
			if err != nil {
				errCount.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if errCount.Load() != workers/2 {
		t.Fatalf("failed worker count = %d, want %d", errCount.Load(), workers/2)
	}
	if hookCalls.Load() <= beforeHooks {
		t.Fatalf("expected CommitHook calls after concurrent updates")
	}
	// None of the aborted tmp_* tables may exist in catalog.
	for id := range workers {
		if _, ok := eng.Catalog().Table(fmt.Sprintf("tmp_%d", id)); ok {
			t.Fatalf("aborted table tmp_%d leaked into catalog", id)
		}
	}
	// NoBusyTimeout fails immediately when write lock is held.
	engNoWait := openTestEngine(t, db.Options{NoBusyTimeout: true})
	holdTx, err := engNoWait.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite(NoBusyTimeout): %v", err)
	}
	if _, err := engNoWait.BeginWrite(ctx); !errors.Is(err, db.ErrLocked) {
		_ = holdTx.Rollback()
		t.Fatalf("NoBusyTimeout BeginWrite err = %v, want ErrLocked", err)
	}
	_ = holdTx.Rollback()
}

func TestEngine_CrashRecoveryDSTAndVerify(t *testing.T) {
	ctx := t.Context()
	sim, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	eng, err := db.Open(ctx, "dst_eng.db", db.Options{FS: sim})
	if err != nil {
		t.Fatalf("Open(simvfs): %v", err)
	}
	if _, err := eng.Exec(ctx, `
create table events { id = int primary_key autoincrement, kind = text }
insert events [{ kind = "boot" }, { kind = "ready" }]
checkpoint
`); err != nil {
		_ = eng.Close()
		t.Fatalf("setup DST: %v", err)
	}
	_ = eng.Close()

	crashed, err := sim.CrashPowerLoss(42, simvfs.CrashOptions{})
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	eng2, err := db.Open(ctx, "dst_eng.db", db.Options{FS: crashed})
	if err != nil {
		t.Fatalf("reopen crashed simvfs: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	rep, err := eng2.Verify(ctx, db.VerifyOptions{})
	if err != nil {
		t.Fatalf("eng2.Verify: %v", err)
	}
	if rep.VerifiedTables != 1 {
		t.Fatalf("VerifiedTables = %d, want 1", rep.VerifiedTables)
	}
	rows, err := eng2.Query(ctx, `from events | sort id | select { id, kind }`)
	if err != nil {
		t.Fatalf("eng2.Query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var count int
	for rows.Next() {
		count++
	}
	if rows.Err() != nil || count != 2 {
		t.Fatalf("recovered row count = %d, err = %v, want 2", count, rows.Err())
	}
}

func TestEngine_RowsScanViewVerifyReadOnlySessionAndPlanCacheIsolation(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{BusyTimeout: 25 * time.Millisecond})

	if eng.PagerForTest() == nil {
		t.Fatalf("eng.PagerForTest() == nil")
	}
	if err := eng.Vacuum(ctx); err != nil {
		t.Fatalf("eng.Vacuum err = %v, want nil", err)
	}

	if _, err := eng.Exec(ctx, `
create table all_types {
  id = int primary_key,
  b = bool,
  f = float,
  s = text,
  raw = blob,
  ts = timestamp
}
`); err != nil {
		t.Fatalf("create table all_types: %v", err)
	}

	ts := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	if _, err := eng.Exec(ctx, `
insert all_types [
  { id = 1, b = true, f = 3.25, s = "hello", raw = x"deadbeef", ts = $1 },
  { id = 2, b = null, f = null, s = null, raw = null, ts = null }
]
`, ts); err != nil {
		t.Fatalf("insert all_types: %v", err)
	}

	// Scan all Go types + Row + RawRow + ColumnTypes + PRQLColumns via View.
	err := eng.View(ctx, func(rtx *db.ReadTx) error {
		if rtx.Catalog() == nil {
			t.Fatalf("rtx.Catalog() == nil")
		}
		if rep, err := rtx.Verify(ctx, db.VerifyOptions{}); err != nil || rep.VerifiedTables != 1 {
			t.Fatalf("rtx.Verify = (%+v, %v)", rep, err)
		}
		rows, err := rtx.Query(ctx, `from all_types | sort id | select { id, b, f, s, raw, ts }`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		if len(rows.ColumnTypes()) != 6 || len(rows.PRQLColumnsRef()) != 6 {
			t.Fatalf("unexpected metadata lengths: types=%d prql=%d",
				len(rows.ColumnTypes()), len(rows.PRQLColumnsRef()))
		}

		// Row 1: typed pointers + Row + RawRow.
		if !rows.Next() {
			t.Fatalf("expected row 1, err=%v", rows.Err())
		}
		vals, err := rows.Row()
		if err != nil || len(vals) != 6 {
			t.Fatalf("Row() = (%v, %v)", vals, err)
		}
		rawVals, err := rows.RawRow()
		if err != nil || len(rawVals) != 6 {
			t.Fatalf("RawRow() = (%v, %v)", rawVals, err)
		}
		var (
			idInt int
			bVal  bool
			fVal  float64
			sVal  string
			blob  []byte
			tsVal time.Time
		)
		if err := rows.Scan(&idInt, &bVal, &fVal, &sVal, &blob, &tsVal); err != nil {
			t.Fatalf("Scan row 1: %v", err)
		}
		if idInt != 1 || !bVal || fVal != 3.25 || sVal != "hello" ||
			!bytes.Equal(blob, []byte{0xde, 0xad, 0xbe, 0xef}) || !tsVal.Equal(ts) {
			t.Fatalf("unexpected row 1 values: %d %v %v %q %x %v", idInt, bVal, fVal, sVal, blob, tsVal)
		}

		// Row 2: NULLs into *int64 (error) vs *any / *record.Value / *[]byte (ok).
		if !rows.Next() {
			t.Fatalf("expected row 2, err=%v", rows.Err())
		}
		var badInt int64
		if err := rows.Scan(&badInt, &bVal, &fVal, &sVal, &blob, &tsVal); !errors.Is(err, db.ErrInvalidArgument) {
			t.Fatalf("Scan NULL into *int64 err = %v, want ErrInvalidArgument", err)
		}
		var (
			id64 int64
			anyB any
			anyF any
			rvS  record.Value
			nilB []byte
			anyT any
		)
		if err := rows.Scan(&id64, &anyB, &anyF, &rvS, &nilB, &anyT); err != nil {
			t.Fatalf("Scan row 2 nullable: %v", err)
		}
		if id64 != 2 || anyB != nil || anyF != nil || !rvS.IsNull() || nilB != nil || anyT != nil {
			t.Fatalf("unexpected nullable row 2: %d %v %v %v %v %v", id64, anyB, anyF, rvS, nilB, anyT)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	// Uncommitted DDL inside WriteTx that rolls back must NOT poison shared plan cache.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `create table ghost { id = int primary_key }`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("create ghost: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert ghost [{ id = 7 }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("insert ghost: %v", err)
	}
	if rep, err := wtx.Verify(ctx, db.VerifyOptions{}); err != nil || rep.VerifiedTables != 2 {
		_ = wtx.Rollback()
		t.Fatalf("wtx.Verify = (%+v, %v)", rep, err)
	}
	// Streaming returning query inside WriteTx.
	wRows, err := wtx.Query(ctx, `from all_types | filter id == 1 | update { s = "tmp" } | returning { id, s }`)
	if err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx.Query returning: %v", err)
	}
	var wid int64
	var ws string
	if !wRows.Next() || wRows.Scan(&wid, &ws) != nil || wid != 1 || ws != "tmp" {
		_ = wRows.Close()
		_ = wtx.Rollback()
		t.Fatalf("wtx returning scan failed: %v", wRows.Err())
	}
	_ = wRows.Close()
	if err := wtx.Rollback(); err != nil {
		t.Fatalf("wtx.Rollback: %v", err)
	}
	// Idempotent second Rollback, Commit after Rollback -> ErrTxState.
	if err := wtx.Rollback(); err != nil {
		t.Fatalf("second Rollback err = %v, want nil", err)
	}
	if err := wtx.Commit(ctx); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("Commit after Rollback err = %v, want ErrTxState", err)
	}

	// Commit new table "ghost" with DIFFERENT schema (id text) and verify query works.
	if _, err := eng.Exec(ctx, `create table ghost { label = text primary_key }`); err != nil {
		t.Fatalf("create real ghost: %v", err)
	}
	gRows, err := eng.Query(ctx, `from ghost | select { label }`)
	if err != nil {
		t.Fatalf("query real ghost: %v", err)
	}
	_ = gRows.Close()

	// Session: begin read only, NamedParam multi-statement script, savepoints, Close fencing.
	sess := eng.NewSession()
	if _, _, err := sess.Execute(ctx, `begin read only`); err != nil {
		_ = sess.Close()
		t.Fatalf("begin read only: %v", err)
	}
	if inTx, ro := sess.InTx(); !inTx || !ro {
		_ = sess.Close()
		t.Fatalf("InTx = (%v, %v), want (true, true)", inTx, ro)
	}
	if _, _, err := sess.Execute(ctx, `insert all_types [{ id = 9 }]`); !errors.Is(err, db.ErrReadOnly) {
		_ = sess.Close()
		t.Fatalf("insert in read-only session err = %v, want ErrReadOnly", err)
	}
	sr, _, err := sess.Execute(
		ctx,
		`from all_types | filter id == $id | select { s }`,
		db.NamedParam{Name: "id", Value: 1},
	)
	if err != nil {
		_ = sess.Close()
		t.Fatalf("select in read-only session: %v", err)
	}
	_ = sr.Close()
	if _, _, err := sess.Execute(ctx, `commit`); err != nil {
		_ = sess.Close()
		t.Fatalf("commit read-only session: %v", err)
	}
	// Multi-statement idle script with NamedParams across statements.
	if _, res, err := sess.Execute(ctx, `
insert all_types [{ id = $id1, s = $s1 }]
insert all_types [{ id = $id2, s = $s2 }]
`,
		db.NamedParam{Name: "id1", Value: 10},
		db.NamedParam{Name: "s1", Value: "ten"},
		db.NamedParam{Name: "id2", Value: 11},
		db.NamedParam{Name: "s2", Value: "eleven"},
	); err != nil || res.RowsAffected != 2 {
		_ = sess.Close()
		t.Fatalf("multi-stmt NamedParam err=%v res=%+v", err, res)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `from all_types`); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("Execute after Close err = %v, want ErrClosed", err)
	}

	// Engine.Update busy timeout -> ErrLocked, Engine.Exec on SELECT, Engine.Query on DML without returning.
	holdTx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := eng.Update(ctx, func(_ *db.WriteTx) error { return nil }); !errors.Is(err, db.ErrLocked) {
		_ = holdTx.Rollback()
		t.Fatalf("Update busy timeout err = %v, want ErrLocked", err)
	}
	_ = holdTx.Rollback()

	if _, err := eng.Exec(ctx, `from all_types | select { id }`); err != nil {
		t.Fatalf("Exec on SELECT: %v", err)
	}
	qDML, err := eng.Query(ctx, `insert all_types [{ id = 12, s = "twelve" }]`)
	if err != nil {
		t.Fatalf("Query on non-returning DML: %v", err)
	}
	if qDML.Next() {
		_ = qDML.Close()
		t.Fatalf("expected empty rows for non-returning DML")
	}
	_ = qDML.Close()
}

func TestEngine_AdversarialFixesAndCoverage(t *testing.T) {
	ctx := t.Context()

	t.Run("Minor9_OpenReaderAt_NoCreate", func(t *testing.T) {
		if _, err := db.OpenReaderAt(
			ctx,
			bytes.NewReader(make([]byte, 8192)),
			8192,
			db.Options{NoCreate: true},
		); !errors.Is(
			err,
			db.ErrInvalidArgument,
		) ||
			!strings.Contains(err.Error(), "NoCreate") {
			t.Fatalf("OpenReaderAt(NoCreate) err = %v, want ErrInvalidArgument mentioning NoCreate", err)
		}
	})

	eng := openTestEngine(t, db.Options{BusyTimeout: 20 * time.Millisecond})
	if _, err := eng.Exec(ctx, `create table gc_dml { id = int primary_key }`); err != nil {
		t.Fatalf("create gc_dml: %v", err)
	}

	t.Run("MixedDMLDDLCommitTrace", func(t *testing.T) {
		var sawDDL atomic.Bool
		var bHooks atomic.Int64
		var bEng *db.Engine
		bEng = openTestEngine(t, db.Options{
			BusyTimeout: 500 * time.Millisecond,
			TraceHooks: &db.TraceHooks{
				OnCommit: func(_ context.Context, info db.PhysicalCommitInfo) {
					if !info.Committed {
						return
					}
					bHooks.Add(1)
					if info.SchemaChanged && bEng != nil {
						if _, ok := bEng.Catalog().Table("batch_ddl"); ok {
							sawDDL.Store(true)
						}
					}
				},
			},
		})
		if _, err := bEng.Exec(ctx, `create table gc_dml { id = int primary_key }`); err != nil {
			t.Fatalf("create gc_dml: %v", err)
		}
		hold, err := bEng.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		before := bHooks.Load()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := bEng.Update(ctx, func(tx *db.WriteTx) error {
				_, err := tx.Exec(ctx, `insert gc_dml [{ id = 1 }]`)
				return err
			}); err != nil {
				t.Errorf("cb1 Update: %v", err)
			}
		}()
		time.Sleep(5 * time.Millisecond)
		go func() {
			defer wg.Done()
			if err := bEng.Update(ctx, func(tx *db.WriteTx) error {
				_, err := tx.Exec(ctx, `create table batch_ddl { id = int primary_key }`)
				return err
			}); err != nil {
				t.Errorf("cb2 Update: %v", err)
			}
		}()
		time.Sleep(5 * time.Millisecond)
		if err := hold.Rollback(); err != nil {
			t.Fatalf("hold.Rollback: %v", err)
		}
		wg.Wait()
		if got := bHooks.Load() - before; got != 1 {
			t.Fatalf("expected 1 batched CommitHook call, got %d", got)
		}
		if !sawDDL.Load() {
			t.Fatalf("CommitHook did not see batch_ddl in bEng.Catalog() after mixed DML+DDL group commit")
		}
	})

	t.Run("SlowUncontendedUpdate", func(t *testing.T) {
		if err := eng.Update(ctx, func(tx *db.WriteTx) error {
			time.Sleep(45 * time.Millisecond)
			_, err := tx.Exec(ctx, `insert gc_dml [{ id = 2 }]`)
			return err
		}); err != nil {
			t.Fatalf("slow uncontended Update failed: %v", err)
		}
	})

	t.Run("NoBusyTimeoutUpdateAndBeginWrite", func(t *testing.T) {
		engNoWait := openTestEngine(t, db.Options{NoBusyTimeout: true})
		if _, err := engNoWait.Exec(ctx, `create table nw { id = int primary_key }`); err != nil {
			t.Fatalf("create nw: %v", err)
		}
		inUpdate := make(chan struct{})
		releaseUpdate := make(chan struct{})
		var uWg sync.WaitGroup
		uWg.Go(func() {
			_ = engNoWait.Update(ctx, func(tx *db.WriteTx) error {
				close(inUpdate)
				<-releaseUpdate
				_, err := tx.Exec(ctx, `insert nw [{ id = 1 }]`)
				return err
			})
		})
		<-inUpdate
		if _, err := engNoWait.BeginWrite(ctx); !errors.Is(err, db.ErrLocked) {
			close(releaseUpdate)
			uWg.Wait()
			t.Fatalf("NoBusyTimeout BeginWrite while Update holds writeSem err = %v, want ErrLocked", err)
		}
		if err := engNoWait.Update(ctx, func(_ *db.WriteTx) error { return nil }); !errors.Is(err, db.ErrLocked) {
			close(releaseUpdate)
			uWg.Wait()
			t.Fatalf("NoBusyTimeout Update while Update active err = %v, want ErrLocked", err)
		}
		close(releaseUpdate)
		uWg.Wait()
	})

	t.Run("SessionAtomicityAndLetRollback", func(t *testing.T) {
		sess := eng.NewSession()
		defer func() { _ = sess.Close() }()
		for _, badTrail := range []struct {
			script string
			want   error
		}{
			{"insert gc_dml [{ id = 100 }]\ncommit", db.ErrTxState},
			{"insert gc_dml [{ id = 101 }]\nrollback", db.ErrTxState},
			{"insert gc_dml [{ id = 102 }]\nsavepoint sp1", db.ErrTxState},
			{"insert gc_dml [{ id = 103 }]\nrelease sp1", db.ErrTxState},
			{"insert gc_dml [{ id = 104 }]\nrollback to sp1", db.ErrTxState},
		} {
			if _, _, err := sess.Execute(ctx, badTrail.script); !errors.Is(err, badTrail.want) {
				t.Fatalf("script %q err = %v, want %v", badTrail.script, err, badTrail.want)
			}
		}
		rCheck, err := eng.Query(ctx, `from gc_dml | filter id >= 100 | select { id }`)
		if err != nil {
			t.Fatalf("check gc_dml: %v", err)
		}
		if rCheck.Next() {
			_ = rCheck.Close()
			t.Fatalf("uncommitted insert leaked despite trailing tx-control/vacuum error")
		}
		_ = rCheck.Close()

		if _, _, err := sess.Execute(ctx, "let leaked_var = 2\nfrom missing_tbl"); err == nil {
			t.Fatalf("expected error on missing_tbl")
		}
		if _, _, err := sess.Execute(ctx, `from gc_dml | filter id == leaked_var`); err == nil {
			t.Fatalf("leaked_var persisted after failed Session.Execute")
		}
		hitsBefore := eng.Stats().PlanCacheHits
		for range 2 {
			sr, _, err := sess.Execute(ctx, `from gc_dml | filter id == 1 | select { id }`)
			if err != nil {
				t.Fatalf("session query: %v", err)
			}
			_ = sr.Close()
		}
		if eng.Stats().PlanCacheHits <= hitsBefore {
			t.Fatalf("expected plan cache hit after rolled-back let (hasLets should remain false)")
		}
	})

	bkpDir := t.TempDir()
	bkpPath := filepath.Join(bkpDir, "named_bkp.db")

	t.Run("BackupNamedParamAndMultiStmt", func(t *testing.T) {
		osEng, err := db.Open(ctx, filepath.Join(bkpDir, "src.db"), db.Options{})
		if err != nil {
			t.Fatalf("Open(OSFS): %v", err)
		}
		defer func() { _ = osEng.Close() }()
		if _, err := osEng.Exec(ctx, `create table gc_dml { id = int primary_key }`); err != nil {
			t.Fatalf("create gc_dml: %v", err)
		}
		if _, err := osEng.Exec(ctx, `backup to $dst`, db.NamedParam{Name: "wrong", Value: bkpPath}); !errors.Is(
			err,
			db.ErrInvalidArgument,
		) {
			t.Fatalf("backup with wrong NamedParam err = %v, want ErrInvalidArgument", err)
		}
		if _, err := osEng.Exec(ctx, `
insert gc_dml [{ id = $row_id }]
checkpoint
`, db.NamedParam{Name: "row_id", Value: 50}); err != nil {
			t.Fatalf("multi-stmt NamedParam + checkpoint err = %v", err)
		}
		if _, err := osEng.Exec(ctx, `backup to $dst`, db.NamedParam{Name: "dst", Value: bkpPath}); err != nil {
			t.Fatalf("backup to $dst with NamedParam err = %v", err)
		}
	})

	t.Run("MultiStmtReadOnlyEngine", func(t *testing.T) {
		roEng, err := db.Open(ctx, bkpPath, db.Options{ReadOnly: true})
		if err != nil {
			t.Fatalf("Open ReadOnly backup: %v", err)
		}
		defer func() { _ = roEng.Close() }()
		roRows, err := roEng.Query(ctx, `
let min_id = 1
from gc_dml | filter id >= min_id | sort id | select { id }
from gc_dml | filter id == 50 | select { id }
`)
		if err != nil {
			t.Fatalf("multi-stmt read-only Query on ReadOnly engine: %v", err)
		}
		var got50 int64
		if !roRows.Next() || roRows.Scan(&got50) != nil || got50 != 50 {
			_ = roRows.Close()
			t.Fatalf("multi-stmt read-only Query got (%d, %v), want 50", got50, roRows.Err())
		}
		_ = roRows.Close()
		roSess := roEng.NewSession()
		defer func() { _ = roSess.Close() }()
		roSessRows, _, err := roSess.Execute(ctx, `
let target = 50
from gc_dml | filter id == target | select { id }
from gc_dml | filter id == 50 | select { id }
`)
		if err != nil {
			t.Fatalf("multi-stmt read-only Session.Execute on ReadOnly engine: %v", err)
		}
		_ = roSessRows.Close()
	})

	t.Run("ConcurrentCloseIdempotent", func(t *testing.T) {
		closeEng, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open(:memory:): %v", err)
		}
		const closers = 4
		var cWg sync.WaitGroup
		cWg.Add(closers)
		for range closers {
			go func() {
				defer cWg.Done()
				if cerr := closeEng.Close(); cerr != nil {
					t.Errorf("concurrent Close() returned error: %v", cerr)
				}
			}()
		}
		cWg.Wait()
	})
}

func TestEngine_RowsTypesParamsSessionAndErrorPaths(t *testing.T) {
	ctx := t.Context()

	// Option validation edge cases.
	for _, tc := range []struct {
		name string
		path string
		opts db.Options
	}{
		{"embed+nocreate", "a.db", db.Options{EmbedFS: fstest.MapFS{}, NoCreate: true}},
		{"mem+readonly", ":memory:", db.Options{ReadOnly: true}},
		{"neg_cache", "a.db", db.Options{FS: vfs.NewMemFS(), CacheSizeBytes: -1}},
		{"neg_wal", "a.db", db.Options{FS: vfs.NewMemFS(), MaxWALSizeBytes: -1}},
		{"bad_durability", "a.db", db.Options{FS: vfs.NewMemFS(), Durability: pager.DurabilityMode(99)}},
	} {
		if _, err := db.Open(ctx, tc.path, tc.opts); !errors.Is(err, db.ErrInvalidArgument) {
			t.Fatalf("%s err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}
	if _, err := db.VerifyFile(ctx, "", db.Options{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("VerifyFile(\"\") err = %v, want ErrInvalidArgument", err)
	}

	eng := openTestEngine(t, db.Options{})
	if _, err := eng.Exec(ctx, `
create enum Status { pending = 1, active = 2 }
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
create table aux { id = int primary_key, k = text }
insert aux [{ id = 1, k = "one" }]
`); err != nil {
		t.Fatalf("setup rich: %v", err)
	}

	if _, err := eng.Exec(ctx, `
insert rich [{
  id = 1,
  st = Status.active,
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
}]
`); err != nil {
		t.Fatalf("insert rich: %v", err)
	}

	// Scan *any across every record type + Scan conversions + Scan error guards.
	rows, err := eng.Query(ctx, `from rich | select { id, st, d, tm, ts, u, j, p, txt, raw, b, f }`)
	if err != nil {
		t.Fatalf("query rich: %v", err)
	}
	if err := rows.Scan(); !errors.Is(err, db.ErrInvalidArgument) {
		_ = rows.Close()
		t.Fatalf("Scan before Next err = %v, want ErrInvalidArgument", err)
	}
	if _, err := rows.Row(); !errors.Is(err, db.ErrInvalidArgument) {
		_ = rows.Close()
		t.Fatalf("Row before Next err = %v, want ErrInvalidArgument", err)
	}
	if !rows.Next() {
		_ = rows.Close()
		t.Fatalf("expected 1 rich row, err=%v", rows.Err())
	}
	var anyCols [12]any
	ptrs := make([]any, 12)
	for i := range anyCols {
		ptrs[i] = &anyCols[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		_ = rows.Close()
		t.Fatalf("Scan *any rich: %v", err)
	}
	var (
		enumI64  int64
		dateTime time.Time
		txtBytes []byte
		jsonByte []byte
		intFloat float64
	)
	if err := rows.Scan(
		&intFloat, &enumI64, &dateTime, new(any), new(any), new(any),
		&jsonByte, new(any), &txtBytes, new([]byte), new(bool), new(float64),
	); err != nil {
		_ = rows.Close()
		t.Fatalf("Scan conversion rich: %v", err)
	}
	if intFloat != 1 || enumI64 != 2 || string(txtBytes) != "hi" || len(jsonByte) == 0 {
		_ = rows.Close()
		t.Fatalf("unexpected converted scan values: %v %d %q %v", intFloat, enumI64, txtBytes, jsonByte)
	}
	// Wrong dest count, nil pointer, unsupported dest type.
	if err := rows.Scan(&enumI64); !errors.Is(err, db.ErrInvalidArgument) {
		_ = rows.Close()
		t.Fatalf("wrong dest count err = %v, want ErrInvalidArgument", err)
	}
	if err := rows.Scan(
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		_ = rows.Close()
		t.Fatalf("nil dest err = %v, want ErrInvalidArgument", err)
	}
	_ = rows.Close()

	// Exercise param collection & binding across derive, sort, take, join, group/aggregate,
	// window, append, case, f-string, in-array, range, unary, is-null, and DML conflict/returning.
	complexQ := `
from rich
| join aux (==id)
| filter (rich.id >= $1 && rich.txt != null && (rich.id | in [$2, 99]) && (rich.id | in 1..$3))
| derive {
    label = f"{rich.txt}-{aux.k}",
    tag = case [ rich.id == $4 => "hit", true => "miss" ],
    neg = -rich.id
  }
| group { id = rich.id } (aggregate { cnt = count this })
| sort id
| take $5
| append (from aux | filter id == $6 | derive { cnt = 1 } | select { id, cnt })
| select { id, cnt }
`
	cr, err := eng.Query(ctx, complexQ, 1, 1, 10, 1, 5, 1)
	if err != nil {
		t.Fatalf("complexQ: %v", err)
	}
	_ = cr.Close()

	winQ := `from rich | sort id | window expanding:true (derive { rn = row_number }) | filter id == $1 | select { id, rn }`
	wr, err := eng.Query(ctx, winQ, 1)
	if err != nil {
		t.Fatalf("winQ: %v", err)
	}
	_ = wr.Close()

	if _, err := eng.Exec(
		ctx,
		`insert aux [{ id = $1, k = $2 }] on conflict id do update { k = $3 } filter aux.id == $4`,
		1,
		"ignored",
		"updated",
		1,
	); err != nil {
		t.Fatalf("upsert param: %v", err)
	}
	delRows, err := eng.Query(ctx, `from aux | filter id == $1 | delete | returning { id, k }`, 1)
	if err != nil {
		t.Fatalf("delete returning param: %v", err)
	}
	_ = delRows.Close()

	// Parameter error paths.
	for _, tc := range []struct {
		name  string
		query string
		args  []any
	}{
		{"missing_pos", `from rich | filter id == $2`, []any{1}},
		{"empty_named", `from rich | filter id == $x`, []any{db.NamedParam{Name: "", Value: 1}}},
		{"dup_named", `from rich | filter id == $x`, []any{db.NamedParam{Name: "x", Value: 1}, db.NamedParam{Name: "x", Value: 2}}},
		{"missing_named", `from rich | filter id == $x`, []any{db.NamedParam{Name: "y", Value: 1}}},
		{"unexpected_named", `from rich | select { id }`, []any{db.NamedParam{Name: "x", Value: 1}}},
		{"empty_query", ``, nil},
	} {
		if _, err := eng.Query(ctx, tc.query, tc.args...); !errors.Is(err, db.ErrInvalidArgument) {
			t.Fatalf("%s err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}

	// Session WriteTx & ReadTx interactive branches (savepoint, rollback to, release, let, errors).
	sess := eng.NewSession()
	if _, _, err := sess.Execute(ctx, `begin`); err != nil {
		t.Fatalf("sess begin: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `let s_id = 1`); err != nil {
		t.Fatalf("sess let in wtx: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `savepoint sp_a`); err != nil {
		t.Fatalf("sess savepoint: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `rollback to sp_a`); err != nil {
		t.Fatalf("sess rollback to: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `release sp_a`); err != nil {
		t.Fatalf("sess release: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `vacuum`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("sess vacuum in wtx err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `checkpoint`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("sess checkpoint in wtx err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `commit`); err != nil {
		t.Fatalf("sess commit: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `begin read only`); err != nil {
		t.Fatalf("sess begin read only: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `let s_ro = 1`); err != nil {
		t.Fatalf("sess let in rtx: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("sess nested begin in rtx err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `savepoint s1`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("sess savepoint in rtx err = %v, want ErrTxState", err)
	}
	if _, _, err := sess.Execute(ctx, `checkpoint`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("sess checkpoint in rtx err = %v, want ErrReadOnly", err)
	}
	if _, _, err := sess.Execute(ctx, `rollback`); err != nil {
		t.Fatalf("sess rollback rtx: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `begin read only`); err != nil {
		t.Fatalf("sess begin read only 2: %v", err)
	}
	_ = sess.Close() // Closes dangling ReadTx.

	// ReadTx.Exec on query + closed ReadTx/Engine guards.
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := rtx.Exec(ctx, `from rich | select { id }`); err != nil {
		t.Fatalf("rtx.Exec(SELECT): %v", err)
	}
	_ = rtx.Close()
	if _, err := rtx.Query(ctx, `from rich`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("closed ReadTx Query err = %v, want ErrTxState", err)
	}
	if _, err := rtx.Verify(ctx, db.VerifyOptions{}); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("closed ReadTx Verify err = %v, want ErrTxState", err)
	}

	_ = eng.Close()
	if _, err := eng.Query(ctx, `from rich`); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Engine Query err = %v, want ErrClosed", err)
	}
	if _, err := eng.Exec(ctx, `from rich`); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Engine Exec err = %v, want ErrClosed", err)
	}
	if _, err := eng.BeginRead(ctx); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Engine BeginRead err = %v, want ErrClosed", err)
	}
	if _, err := eng.BeginWrite(ctx); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Engine BeginWrite err = %v, want ErrClosed", err)
	}
	if err := eng.Vacuum(ctx); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Engine Vacuum err = %v, want ErrClosed", err)
	}

	// ReadOnly fencing across Engine & Session + cached Exec + runtime exec error in Rows.Next().
	roEng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	if _, err := roEng.Exec(ctx, `create table t { id = int primary_key }; insert t [{ id = 1 }]`); err != nil {
		_ = roEng.Close()
		t.Fatalf("setup t: %v", err)
	}
	// Cached Exec hit + empty Exec + let-only Exec + runtime division-by-zero in Rows.Next().
	for range 2 {
		if _, err := roEng.Exec(ctx, `from t | select { id }`); err != nil {
			_ = roEng.Close()
			t.Fatalf("Exec(SELECT): %v", err)
		}
	}
	if _, err := roEng.Exec(ctx, ``); err != nil {
		_ = roEng.Close()
		t.Fatalf("Exec empty: %v", err)
	}
	if _, err := roEng.Exec(ctx, `let only_let = 1`); err != nil {
		_ = roEng.Close()
		t.Fatalf("Exec let-only: %v", err)
	}
	divRows, err := roEng.Query(ctx, `from t | derive { z = id // 0 } | select { z }`)
	if err != nil {
		_ = roEng.Close()
		t.Fatalf("Query div0: %v", err)
	}
	if divRows.Next() || !errors.Is(divRows.Err(), db.ErrInvalidArgument) {
		_ = divRows.Close()
		_ = roEng.Close()
		t.Fatalf("expected runtime div0 ErrInvalidArgument in Rows.Err, got %v", divRows.Err())
	}
	_ = divRows.Close()

	// WriteTx error paths & after-commit ErrTxState.
	wtx, err := roEng.BeginWrite(ctx)
	if err != nil {
		_ = roEng.Close()
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Query(
		ctx,
		`from t | filter id == $id | select { id }`,
		db.NamedParam{Name: "id", Value: 1},
	); err != nil {
		_ = wtx.Rollback()
		_ = roEng.Close()
		t.Fatalf("wtx.Query NamedParam: %v", err)
	}
	if _, err := wtx.Exec(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		_ = wtx.Rollback()
		_ = roEng.Close()
		t.Fatalf("wtx begin err = %v", err)
	}
	if _, err := wtx.Exec(ctx, `vacuum`); !errors.Is(err, db.ErrTxState) {
		_ = wtx.Rollback()
		_ = roEng.Close()
		t.Fatalf("wtx vacuum err = %v", err)
	}
	if _, err := wtx.Exec(ctx, `checkpoint`); !errors.Is(err, db.ErrTxState) {
		_ = wtx.Rollback()
		_ = roEng.Close()
		t.Fatalf("wtx checkpoint err = %v", err)
	}
	if err := wtx.Commit(ctx); err != nil {
		_ = roEng.Close()
		t.Fatalf("wtx.Commit: %v", err)
	}
	for _, fn := range []func() error{
		func() error { return wtx.Savepoint(ctx, "s") },
		func() error { return wtx.RollbackTo(ctx, "s") },
		func() error { return wtx.ReleaseSavepoint("s") },
		func() error { _, err := wtx.Query(ctx, `from t`); return err },
		func() error { _, err := wtx.Exec(ctx, `from t`); return err },
		func() error { _, err := wtx.Verify(ctx, db.VerifyOptions{}); return err },
		func() error { return wtx.Rollback() },
	} {
		if err := fn(); !errors.Is(err, db.ErrTxState) {
			_ = roEng.Close()
			t.Fatalf("post-commit WriteTx op err = %v, want ErrTxState", err)
		}
	}

	// Session idle->begin->insert->commit->checkpoint & Scan type mismatch paths.
	s2 := roEng.NewSession()
	if _, _, err := s2.Execute(ctx, ``); err != nil {
		_ = s2.Close()
		_ = roEng.Close()
		t.Fatalf("sess empty: %v", err)
	}
	if _, _, err := s2.Execute(ctx, `begin; insert t [{ id = 2 }]; commit; checkpoint`); err != nil {
		_ = s2.Close()
		_ = roEng.Close()
		t.Fatalf("sess script begin+commit+checkpoint: %v", err)
	}
	if _, _, err := s2.Execute(ctx, `vacuum`); err != nil {
		_ = s2.Close()
		_ = roEng.Close()
		t.Fatalf("sess vacuum err = %v, want nil", err)
	}
	_ = s2.Close()

	// Scan mismatch matrix on 1-row result.
	scanRows, err := roEng.Query(ctx, `from t | filter id == 1 | select { id }`)
	if err != nil {
		_ = roEng.Close()
		t.Fatalf("Query t: %v", err)
	}
	if !scanRows.Next() {
		_ = scanRows.Close()
		_ = roEng.Close()
		t.Fatalf("expected 1 row")
	}
	for _, badDest := range []any{
		new(bool),
		new(string),
		new([]byte),
		new(time.Time),
		(*int64)(nil),
		(*int)(nil),
		(*float64)(nil),
		(*bool)(nil),
		(*string)(nil),
		(*[]byte)(nil),
		(*time.Time)(nil),
		(*record.Value)(nil),
		(*any)(nil),
		42,
	} {
		if err := scanRows.Scan(badDest); !errors.Is(err, db.ErrInvalidArgument) {
			_ = scanRows.Close()
			_ = roEng.Close()
			t.Fatalf("Scan(%T) err = %v, want ErrInvalidArgument", badDest, err)
		}
	}
	_ = scanRows.Close()

	// ReadOnly Engine checks via backup file.
	roBkp := filepath.Join(t.TempDir(), "ro.db")
	if err := roEng.Backup(ctx, roBkp); err != nil {
		_ = roEng.Close()
		t.Fatalf("roEng.Backup: %v", err)
	}
	_ = roEng.Close()

	roOnly, err := db.Open(ctx, roBkp, db.Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("Open(ReadOnly): %v", err)
	}
	defer func() { _ = roOnly.Close() }()
	if _, err := roOnly.Checkpoint(ctx, pager.CheckpointPassive); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Checkpoint err = %v, want ErrReadOnly", err)
	}
	if err := roOnly.Vacuum(ctx); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Vacuum err = %v, want ErrReadOnly", err)
	}
	if _, err := roOnly.BeginWrite(ctx); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly BeginWrite err = %v, want ErrReadOnly", err)
	}
	if err := roOnly.Update(ctx, func(_ *db.WriteTx) error { return nil }); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Update err = %v, want ErrReadOnly", err)
	}
	if _, err := roOnly.Exec(ctx, `vacuum`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Exec(vacuum) err = %v, want ErrReadOnly", err)
	}
	roS := roOnly.NewSession()
	defer func() { _ = roS.Close() }()
	if _, _, err := roS.Execute(ctx, `vacuum`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Session(vacuum) err = %v, want ErrReadOnly", err)
	}
	if _, _, err := roS.Execute(ctx, `insert t [{ id = 9 }]`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Session(insert) err = %v, want ErrReadOnly", err)
	}
	if _, err := roOnly.Exec(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("Engine Exec(begin) err = %v, want ErrTxState", err)
	}
	if _, err := roOnly.Query(ctx, `begin`); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("Engine Query(begin) err = %v, want ErrTxState", err)
	}
	roRTX, err := roOnly.BeginRead(ctx)
	if err != nil {
		t.Fatalf("roOnly.BeginRead: %v", err)
	}
	if _, err := roRTX.Query(ctx, `let x = 1; from t | filter id == x | select { id }`); err != nil {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Query(let+pipeline): %v", err)
	}
	if _, err := roRTX.Query(ctx, `savepoint s1`); !errors.Is(err, db.ErrTxState) {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Query(savepoint) err = %v", err)
	}
	if _, err := roRTX.Query(ctx, `insert t [{ id = 2 }]`); !errors.Is(err, db.ErrReadOnly) {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Query(insert) err = %v", err)
	}
	if _, err := roRTX.Exec(ctx, ``); err != nil {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Exec empty: %v", err)
	}
	if _, err := roRTX.Exec(ctx, `checkpoint`); !errors.Is(err, db.ErrReadOnly) {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Exec(checkpoint) err = %v", err)
	}
	if _, err := roRTX.Exec(ctx, `commit`); !errors.Is(err, db.ErrTxState) {
		_ = roRTX.Close()
		t.Fatalf("roRTX.Exec(commit) err = %v", err)
	}
	_ = roRTX.Close()

	// Engine.Query on checkpoint/backup/let-only.
	if _, err := roOnly.Query(ctx, `let a = 1`); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("Engine Query(let-only) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := roOnly.Query(ctx, `checkpoint`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ReadOnly Engine Query(checkpoint) err = %v, want ErrReadOnly", err)
	}
	if err := roOnly.View(ctx, nil); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("View(nil) err = %v, want ErrInvalidArgument", err)
	}

	// Text row Scan type mismatches (*int64, *int, *float64).
	txtRows, err := roOnly.Query(ctx, `from t | derive { txt = "abc" } | select { txt }`)
	if err != nil {
		t.Fatalf("Query txt: %v", err)
	}
	if txtRows.Next() {
		for _, bad := range []any{new(int64), new(int), new(float64)} {
			if err := txtRows.Scan(bad); !errors.Is(err, db.ErrInvalidArgument) {
				_ = txtRows.Close()
				t.Fatalf("Scan text into %T err = %v, want ErrInvalidArgument", bad, err)
			}
		}
	}
	_ = txtRows.Close()

	if err := roOnly.Close(); err != nil {
		t.Fatalf("roOnly.Close: %v", err)
	}
	if _, err := roOnly.Verify(ctx, db.VerifyOptions{}); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Verify err = %v, want ErrClosed", err)
	}
	if err := roOnly.Backup(ctx, filepath.Join(t.TempDir(), "x.db")); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Backup err = %v, want ErrClosed", err)
	}
	if _, err := roOnly.Checkpoint(ctx, pager.CheckpointPassive); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Checkpoint err = %v, want ErrClosed", err)
	}
	if err := roOnly.Update(ctx, func(_ *db.WriteTx) error { return nil }); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Update err = %v, want ErrClosed", err)
	}
}

func TestEngine_MaterializedCurrentChunkRow(t *testing.T) {
	eng := openTestEngine(t, db.Options{})
	ctx := t.Context()

	if _, err := eng.Exec(ctx, `create table items { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	retRows, err := eng.Query(
		ctx,
		`insert items [ { id = 1, name = "a" }, { id = 2, name = "b" } ] | returning { id, name }`,
	)
	if err != nil {
		t.Fatalf("insert returning: %v", err)
	}
	if !retRows.Next() {
		t.Fatalf("returning Next failed: err=%v", retRows.Err())
	}
	if _, _, ok := retRows.CurrentChunkRow(); !ok {
		_ = retRows.Close()
		t.Fatal("returning CurrentChunkRow() = false, want true")
	}
	_ = retRows.Close()

	qRows, err := eng.Query(ctx, `from items | sort id | select { id, name }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if !qRows.Next() {
		t.Fatalf("query Next failed: err=%v", qRows.Err())
	}
	if _, _, ok := qRows.CurrentChunkRow(); !ok {
		_ = qRows.Close()
		t.Fatal("materialized query CurrentChunkRow() = false, want true")
	}
	_ = qRows.Close()

	expRows, err := eng.Query(ctx, `explain from items | select { id }`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !expRows.Next() {
		t.Fatalf("explain Next failed: err=%v", expRows.Err())
	}
	if _, _, ok := expRows.CurrentChunkRow(); !ok {
		_ = expRows.Close()
		t.Fatal("explain CurrentChunkRow() = false, want true")
	}
	var planText string
	if err := expRows.Scan(&planText); err != nil || planText == "" {
		_ = expRows.Close()
		t.Fatalf("explain Scan err=%v plan=%q", err, planText)
	}
	if expRows.Next() {
		_ = expRows.Close()
		t.Fatal("expected single explain row")
	}
	_ = expRows.Close()
}

func TestOptionsValidateAndParseDurabilityMode(t *testing.T) {
	if _, err := db.ParseDurabilityMode("bad"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("ParseDurabilityMode(\"bad\") err = %v, want ErrInvalidArgument", err)
	}
	if m, err := db.ParseDurabilityMode("power-loss"); err != nil || m != pager.DurabilityPowerLoss {
		t.Fatalf("ParseDurabilityMode(\"power-loss\") = (%v, %v)", m, err)
	}

	if err := (db.Options{}).Validate(); err != nil {
		t.Fatalf("zero Options.Validate() = %v", err)
	}
	for _, tc := range []struct {
		name string
		opts db.Options
		want error
	}{
		{"negative_work_mem", db.Options{WorkMemBytes: -1}, db.ErrInvalidArgument},
		{"conflict_work_mem", db.Options{UnlimitedWorkMem: true, WorkMemBytes: 128}, db.ErrInvalidArgument},
		{"bad_max_val", db.Options{MaxValueBytes: record.MaxAllowedValueBytes + 1}, db.ErrInvalidArgument},
		{"neg_cache", db.Options{CacheSizeBytes: -1}, db.ErrInvalidArgument},
		{"neg_wal", db.Options{MaxWALSizeBytes: -1}, db.ErrInvalidArgument},
		{"bad_durability", db.Options{Durability: pager.DurabilityMode(99)}, db.ErrInvalidArgument},
		{"neg_busy", db.Options{BusyTimeout: -time.Millisecond}, db.ErrInvalidArgument},
		{"bad_key", db.Options{EncryptionKey: []byte("short")}, db.ErrInvalidKey},
		{"neg_slow_thresh", db.Options{SlowQueryThreshold: -time.Millisecond}, db.ErrInvalidArgument},
		{"neg_slow_cap", db.Options{SlowQueryCapacity: -1}, db.ErrInvalidArgument},
		{"over_slow_cap", db.Options{SlowQueryCapacity: db.MaxSlowQueryLogCapacity + 1}, db.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.opts.Validate(); !errors.Is(err, tc.want) {
				t.Fatalf("Validate() = %v, want %v", err, tc.want)
			}
		})
	}
}
