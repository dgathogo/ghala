package ghala_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"runtime/trace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev"
)

type traceCtxKey struct{}

func TestWithTraceHooks_StreamingThinkTimePartialCloseConcurrentAndRedaction(t *testing.T) {
	ctx := t.Context()

	var (
		clockMu sync.Mutex
		curTime = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		curTime = curTime.Add(time.Millisecond)
		return curTime
	}

	var (
		mu          sync.Mutex
		queryStarts []ghala.QueryStartInfo
		queryDones  []ghala.QueryDoneInfo
		doneCtxVals []string
	)
	var doneCount atomic.Int64

	hooks := ghala.TraceHooks{
		OnQueryStart: func(c context.Context, info ghala.QueryStartInfo) context.Context {
			mu.Lock()
			queryStarts = append(queryStarts, info)
			mu.Unlock()
			return context.WithValue(c, traceCtxKey{}, "qspan-1")
		},
		OnQueryDone: func(c context.Context, info ghala.QueryDoneInfo) {
			doneCount.Add(1)
			val, _ := c.Value(traceCtxKey{}).(string)
			mu.Lock()
			queryDones = append(queryDones, info)
			doneCtxVals = append(doneCtxVals, val)
			mu.Unlock()
		},
	}

	d, err := ghala.OpenWithContext(ctx, ":memory:", ghala.WithNow(nowFn), ghala.WithTraceHooks(hooks))
	if err != nil {
		t.Fatalf("OpenWithContext: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table users { id = int primary_key, secret = text not_null };
		insert users [
			{ id = 1, secret = "seed_alpha" },
			{ id = 2, secret = "seed_alpha" },
			{ id = 3, secret = "seed_alpha" },
		];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	mu.Lock()
	queryStarts = nil
	queryDones = nil
	doneCtxVals = nil
	mu.Unlock()
	doneCount.Store(0)

	rows, err := d.Query(ctx, `from users | filter secret == "leak_literal" || id > 0 | select { id }`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("expected first row; err=%v", rows.Err())
	}

	// Inject 5s of caller think-time between Next() and partial Close().
	clockMu.Lock()
	curTime = curTime.Add(5 * time.Second)
	clockMu.Unlock()

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_ = rows.Close()
		})
	}
	wg.Wait()

	if got := doneCount.Load(); got != 1 {
		t.Fatalf("OnQueryDone count on concurrent Close = %d, want 1", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queryStarts) != 1 || len(queryDones) != 1 {
		t.Fatalf("starts=%d dones=%d, want 1/1", len(queryStarts), len(queryDones))
	}
	if doneCtxVals[0] != "qspan-1" {
		t.Fatalf("OnQueryDone context val = %q, want qspan-1", doneCtxVals[0])
	}
	if strings.Contains(queryStarts[0].Query, "leak_literal") ||
		strings.Contains(queryDones[0].Query, "leak_literal") {
		t.Fatalf("unredacted literal leaked: start=%q done=%q", queryStarts[0].Query, queryDones[0].Query)
	}
	if queryDones[0].Rows != 1 {
		t.Fatalf("Rows = %d, want 1 on partial close", queryDones[0].Rows)
	}
	if queryDones[0].PagesRead <= 0 {
		t.Fatalf("PagesRead = %d, want > 0", queryDones[0].PagesRead)
	}
	if queryDones[0].TotalLifetimeDuration < 5*time.Second {
		t.Fatalf("TotalLifetimeDuration = %s, want >= 5s", queryDones[0].TotalLifetimeDuration)
	}
	if queryDones[0].ExecActiveDuration >= time.Second {
		t.Fatalf(
			"ExecActiveDuration = %s, must exclude caller think-time (< 1s)",
			queryDones[0].ExecActiveDuration,
		)
	}
}

func TestWithTraceHooks_WriteTxGroupCommitReadTxLifecycleAndRuntimeTrace(t *testing.T) {
	ctx := t.Context()
	if err := trace.Start(io.Discard); err != nil {
		t.Fatalf("runtime trace.Start: %v", err)
	}
	defer trace.Stop()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "traced.db")

	var (
		mu             sync.Mutex
		writeDoneModes []string
		commits        []ghala.PhysicalCommitInfo
		readDones      []ghala.ReadTxDoneInfo
		lifecycles     []ghala.LifecycleDoneInfo
		queryDones     []ghala.QueryDoneInfo
	)

	hooks := ghala.TraceHooks{
		OnQueryStart: func(c context.Context, _ ghala.QueryStartInfo) context.Context { return c },
		OnQueryDone: func(_ context.Context, info ghala.QueryDoneInfo) {
			mu.Lock()
			queryDones = append(queryDones, info)
			mu.Unlock()
		},
		OnWriteTxStart: func(c context.Context, _ ghala.WriteTxStartInfo) context.Context {
			return context.WithValue(c, traceCtxKey{}, "wtx")
		},
		OnWriteTxDone: func(c context.Context, info ghala.WriteTxDoneInfo) {
			if c.Value(traceCtxKey{}) != "wtx" {
				t.Errorf("OnWriteTxDone missing span ctx")
			}
			mu.Lock()
			writeDoneModes = append(writeDoneModes, info.Mode)
			mu.Unlock()
		},
		OnCommit: func(_ context.Context, info ghala.PhysicalCommitInfo) {
			mu.Lock()
			commits = append(commits, info)
			mu.Unlock()
		},
		OnReadTxStart: func(c context.Context, _ ghala.ReadTxStartInfo) context.Context {
			return context.WithValue(c, traceCtxKey{}, "rtx")
		},
		OnReadTxDone: func(c context.Context, info ghala.ReadTxDoneInfo) {
			if c.Value(traceCtxKey{}) != "rtx" {
				t.Errorf("OnReadTxDone missing span ctx")
			}
			mu.Lock()
			readDones = append(readDones, info)
			mu.Unlock()
		},
		OnLifecycleStart: func(c context.Context, _ ghala.LifecycleStartInfo) context.Context {
			return context.WithValue(c, traceCtxKey{}, "life")
		},
		OnLifecycleDone: func(c context.Context, info ghala.LifecycleDoneInfo) {
			if c.Value(traceCtxKey{}) != "life" {
				t.Errorf("OnLifecycleDone missing span ctx")
			}
			mu.Lock()
			lifecycles = append(lifecycles, info)
			mu.Unlock()
		},
	}

	d, err := ghala.OpenWithContext(ctx, dbPath, ghala.WithTraceHooks(hooks))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `create table items { id = int primary_key, val = text }`); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	// Explicit WriteTx with savepoint rollback + commit.
	wtx, err := d.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert items [{ id = 1, val = "a" }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx insert: %v", err)
	}
	if err := wtx.Savepoint(ctx, "sp1"); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("Savepoint: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert items [{ id = 2, val = "b" }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx insert sp: %v", err)
	}
	if err := wtx.RollbackTo(ctx, "sp1"); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("RollbackTo: %v", err)
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("wtx Commit: %v", err)
	}

	// Concurrent group-committed Updates.
	var wg sync.WaitGroup
	for i := range 4 {
		id := i + 10
		wg.Go(func() {
			if uerr := d.Update(ctx, func(u *ghala.WriteTx) error {
				_, xerr := u.Exec(ctx, `insert items [{ id = $1, val = "g" }]`, id)
				return xerr
			}); uerr != nil {
				t.Errorf("Update %d: %v", id, uerr)
			}
		})
	}
	wg.Wait()

	// ReadTx + View.
	if err := d.View(ctx, func(rtx *ghala.ReadTx) error {
		rs, qerr := rtx.Query(ctx, `from items | select { id }`)
		if qerr != nil {
			return qerr
		}
		for rs.Next() {
		}
		return errors.Join(rs.Err(), rs.Close())
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	// Prepared statement & error wrapping check.
	st, err := d.Prepare(ctx, `from items | filter id == $1`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	for range 2 {
		rs, qerr := st.Query(ctx, 1)
		if qerr != nil {
			t.Fatalf("st.Query: %v", qerr)
		}
		_ = rs.Close()
	}
	_ = st.Close()
	if _, qerr := d.Query(ctx, `from nonexistent_tbl`); qerr == nil {
		t.Fatal("expected error querying missing table")
	}

	// Lifecycle operations: Checkpoint, Backup, Vacuum.
	if _, err := d.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := d.Backup(ctx, filepath.Join(dir, "backup.db")); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if err := d.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(writeDoneModes) < 5 {
		t.Fatalf("writeDoneModes len = %d, want >= 5: %v", len(writeDoneModes), writeDoneModes)
	}
	hasCommit := false
	for _, c := range commits {
		if c.Committed && c.DirtyPages > 0 {
			hasCommit = true
		}
	}
	if !hasCommit {
		t.Fatalf("expected physical OnCommit with Committed && DirtyPages > 0; commits=%+v", commits)
	}
	if len(readDones) == 0 || readDones[0].SnapshotLSN == 0 {
		t.Fatalf("expected ReadTxDone with SnapshotLSN > 0; got %+v", readDones)
	}
	seenOps := make(map[string]bool)
	for _, l := range lifecycles {
		seenOps[l.Op] = true
	}
	for _, op := range []string{"open", "checkpoint", "backup", "vacuum"} {
		if !seenOps[op] {
			t.Fatalf("missing lifecycle op %q; seen=%v", op, seenOps)
		}
	}
	sawNotFoundErr := false
	for _, q := range queryDones {
		if errors.Is(q.Err, ghala.ErrNotFound) {
			sawNotFoundErr = true
		}
	}
	if !sawNotFoundErr {
		t.Fatalf("expected mapped ghala.ErrNotFound in OnQueryDone; queryDones=%+v", queryDones)
	}
}

func TestWithTraceHooks_ZeroOverheadWhenEmpty(t *testing.T) {
	ctx := t.Context()
	dNil, err := ghala.OpenWithContext(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open nil hooks: %v", err)
	}
	defer func() { _ = dNil.Close() }()

	dEmpty, err := ghala.OpenWithContext(ctx, ":memory:", ghala.WithTraceHooks(ghala.TraceHooks{}))
	if err != nil {
		t.Fatalf("Open empty hooks: %v", err)
	}
	defer func() { _ = dEmpty.Close() }()

	for _, d := range []*ghala.DB{dNil, dEmpty} {
		if _, err := d.Exec(ctx, `create table t { id = int primary_key }; insert t [{ id = 1 }]`); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	allocNil := testing.AllocsPerRun(50, func() {
		r, qerr := dNil.Query(ctx, `from t | filter id == 1`)
		if qerr != nil {
			t.Fatal(qerr)
		}
		_ = r.Close()
	})
	allocEmpty := testing.AllocsPerRun(50, func() {
		r, qerr := dEmpty.Query(ctx, `from t | filter id == 1`)
		if qerr != nil {
			t.Fatal(qerr)
		}
		_ = r.Close()
	})
	if allocEmpty > allocNil {
		t.Fatalf("empty TraceHooks allocs = %.1f > baseline nil %.1f", allocEmpty, allocNil)
	}
}

func TestWithTraceHooks_MaterializedRowsRollbackDirtyPagesAndNilLifecycleCtx(t *testing.T) {
	ctx := t.Context()

	var (
		mu             sync.Mutex
		queryDones     []ghala.QueryDoneInfo
		commits        []ghala.PhysicalCommitInfo
		readStarts     int
		readDones      int
		lifecycleNilOK = true
	)
	hooks := ghala.TraceHooks{
		OnQueryStart: func(c context.Context, _ ghala.QueryStartInfo) context.Context { return c },
		OnQueryDone: func(_ context.Context, info ghala.QueryDoneInfo) {
			mu.Lock()
			queryDones = append(queryDones, info)
			mu.Unlock()
		},
		OnCommit: func(_ context.Context, info ghala.PhysicalCommitInfo) {
			mu.Lock()
			commits = append(commits, info)
			mu.Unlock()
		},
		OnReadTxStart: func(c context.Context, _ ghala.ReadTxStartInfo) context.Context {
			mu.Lock()
			readStarts++
			mu.Unlock()
			return c
		},
		OnReadTxDone: func(_ context.Context, _ ghala.ReadTxDoneInfo) {
			mu.Lock()
			readDones++
			mu.Unlock()
		},
		OnLifecycleStart: func(c context.Context, _ ghala.LifecycleStartInfo) context.Context {
			if c == nil {
				mu.Lock()
				lifecycleNilOK = false
				mu.Unlock()
			}
			return c
		},
		OnLifecycleDone: func(c context.Context, _ ghala.LifecycleDoneInfo) {
			if c == nil {
				mu.Lock()
				lifecycleNilOK = false
				mu.Unlock()
			}
		},
	}

	d, err := ghala.OpenWithContext(ctx, filepath.Join(t.TempDir(), "edge.db"), ghala.WithTraceHooks(hooks))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table t { id = int primary_key };
		insert t [{ id = 1 }, { id = 2 }, { id = 3 }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Materialized Query inside Update (managed WriteTx): iterating 1 of 3 rows must report Rows=1;
	// iterating all 3 rows must report Rows=3.
	mu.Lock()
	queryDones = nil
	mu.Unlock()
	if err := d.Update(ctx, func(u *ghala.WriteTx) error {
		rs1, qerr := u.Query(ctx, `from t | sort id`)
		if qerr != nil {
			return qerr
		}
		if !rs1.Next() {
			_ = rs1.Close()
			return errors.New("expected row 1")
		}
		_ = rs1.Close()

		rs2, qerr := u.Query(ctx, `from t | sort id`)
		if qerr != nil {
			return qerr
		}
		for rs2.Next() {
		}
		return rs2.Close()
	}); err != nil {
		t.Fatalf("Update materialized queries: %v", err)
	}

	// Dirty a page without spilling in explicit WriteTx and Rollback:
	// OnCommit must see Committed=false and DirtyPages > 0.
	mu.Lock()
	commits = nil
	mu.Unlock()
	wtx, err := d.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert t [{ id = 99 }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx insert: %v", err)
	}
	if err := wtx.Rollback(); err != nil {
		t.Fatalf("wtx.Rollback: %v", err)
	}

	// Nil context to Checkpoint/Backup must still pass non-nil context to lifecycle hooks.
	//nolint:staticcheck // intentionally testing nil context guard
	_, _ = d.Checkpoint(nil, ghala.CheckpointPassive)

	mu.Lock()
	defer mu.Unlock()
	if len(queryDones) < 2 {
		t.Fatalf("queryDones len = %d, want >= 2", len(queryDones))
	}
	if queryDones[0].Rows != 1 {
		t.Fatalf("partial materialized WriteTx.Query Rows = %d, want 1", queryDones[0].Rows)
	}
	if queryDones[1].Rows != 3 {
		t.Fatalf("full materialized WriteTx.Query Rows = %d, want 3", queryDones[1].Rows)
	}
	if len(commits) != 1 || commits[0].Committed || commits[0].DirtyPages <= 0 {
		t.Fatalf("expected rollback OnCommit with Committed=false, DirtyPages>0; got %+v", commits)
	}
	if !lifecycleNilOK {
		t.Fatal("lifecycle hook received nil context")
	}
	if readStarts != readDones {
		t.Fatalf("unbalanced ReadTx callbacks: starts=%d dones=%d", readStarts, readDones)
	}
}
