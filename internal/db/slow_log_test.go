package db_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/vfs"
)

func TestSlowQueryLog_DisabledZeroCapacity(t *testing.T) {
	ctx := t.Context()
	e, err := db.Open(ctx, "slow_off.db", db.Options{
		FS:                 vfs.NewMemFS(),
		SlowQueryThreshold: 0,
		SlowQueryCapacity:  0,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `create table items { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, _ = e.Exec(ctx, `from nonexistent_table`)
	if got := e.SlowQueries(); got != nil {
		t.Fatalf("expected nil SlowQueries when capacity=0, got %+v", got)
	}

	r, err := e.Query(ctx, `from information_schema.slow_queries`)
	if err != nil {
		t.Fatalf("query slow_queries: %v", err)
	}
	defer func() { _ = r.Close() }()
	if r.Next() {
		t.Fatal("expected 0 rows in information_schema.slow_queries when capacity=0")
	}
}

func TestSlowQueryLog_ValidationAndClosed(t *testing.T) {
	ctx := t.Context()
	if _, err := db.Open(ctx, "bad1.db", db.Options{
		FS:                 vfs.NewMemFS(),
		SlowQueryThreshold: -time.Millisecond,
		SlowQueryCapacity:  10,
	}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("negative threshold err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(ctx, "bad2.db", db.Options{
		FS:                vfs.NewMemFS(),
		SlowQueryCapacity: -1,
	}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("negative capacity err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.Open(ctx, "bad3.db", db.Options{
		FS:                vfs.NewMemFS(),
		SlowQueryCapacity: db.MaxSlowQueryLogCapacity + 1,
	}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("oversize capacity err = %v, want ErrInvalidArgument", err)
	}
}

func TestSlowQueryLog_ThresholdThinkTimeAndErrors(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)
	var step atomic.Int64
	// Use controllable clock pointer; single goroutine drives queries here.
	e, err := db.Open(ctx, "slow_thresh.db", db.Options{
		FS:                 vfs.NewMemFS(),
		SlowQueryThreshold: 50 * time.Millisecond,
		SlowQueryCapacity:  8,
		Now: func() time.Time {
			return now.Add(time.Duration(step.Load()) * time.Millisecond)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `
		create table items { id = int primary_key, secret = text not_null };
		insert items [{ id = 1, secret = "alpha" }, { id = 2, secret = "beta" }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1. Caller think-time > threshold (120ms pause before Next), but exec active duration == 0 -> NOT captured.
	fastQ := `from items | filter id > 0 | select { id }`
	rFast, err := e.Query(ctx, fastQ)
	if err != nil {
		t.Fatalf("fast Query: %v", err)
	}
	step.Add(120) // caller pause between Query() and Close()
	for rFast.Next() {
	}
	if err := rFast.Close(); err != nil {
		t.Fatalf("fast Close: %v", err)
	}
	if got := e.SlowQueries(); len(got) != 0 {
		t.Fatalf("caller think-time alone must not trigger slow log, got %+v", got)
	}
}

func TestSlowQueryLog_ActiveDurationErrorsEvictionAndRace(t *testing.T) {
	ctx := t.Context()
	// Verify activeDur threshold directly with a custom Now clock whose step toggles per phase,
	// plus DeadlineExceeded ("timeout"), Canceled (excluded), statement errors (redacted), and ring eviction.
	base := time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)
	var activeAdvance atomic.Int64
	e, err := db.Open(ctx, "slow_ring.db", db.Options{
		FS:                 vfs.NewMemFS(),
		SlowQueryThreshold: 50 * time.Millisecond,
		SlowQueryCapacity:  3,
		PlanCacheSize:      16,
		Now: func() time.Time {
			// Monotonically advance by activeAdvance per call when activeAdvance > 0.
			cur := activeAdvance.Load()
			if cur > 0 {
				return base.Add(time.Duration(activeAdvance.Add(30)) * time.Millisecond)
			}
			return base
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := e.Exec(ctx, `create table items { id = int primary_key, secret = text not_null }`); err != nil {
		_ = e.Close()
		t.Fatalf("create: %v", err)
	}
	if _, err := e.Exec(ctx, `insert items [{ id = 1, secret = "s3cr3t" }]`); err != nil {
		_ = e.Close()
		t.Fatalf("insert: %v", err)
	}

	// 1. Caller-initiated context.Canceled is NOT captured.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, err := e.Query(cctx, `from items | filter secret == "skip_cancel"`); !errors.Is(err, context.Canceled) {
		_ = e.Close()
		t.Fatalf("canceled err = %v", err)
	}
	if got := e.SlowQueries(); len(got) != 0 {
		_ = e.Close()
		t.Fatalf("context.Canceled must not be captured, got %+v", got)
	}

	// 2. context.DeadlineExceeded IS captured as error_code="timeout" with redacted literals.
	dctx, dcancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer dcancel()
	if _, err := e.Exec(dctx, `insert items [{ id = 99, secret = "topsecret_val" }]`); !errors.Is(
		err,
		context.DeadlineExceeded,
	) {
		_ = e.Close()
		t.Fatalf("deadline err = %v, want DeadlineExceeded", err)
	}

	// 3. Statement error captures redacted query & redacted category (neither inline literal nor table error leak).
	if _, err := e.Query(ctx, `from missing_tbl | filter token == "leak_token_123"`); err == nil {
		_ = e.Close()
		t.Fatal("expected statement error")
	}

	// 4. Slow query with active clock advancing 30ms per timestamp call (> 50ms activeDur).
	activeAdvance.Store(1)
	rows, err := e.Query(ctx, `from items | filter id == 1`)
	if err != nil {
		_ = e.Close()
		t.Fatalf("slow Query: %v", err)
	}
	for rows.Next() {
	}
	if err := rows.Close(); err != nil {
		_ = e.Close()
		t.Fatalf("slow Close: %v", err)
	}

	// 5. One more slow Exec pushes ring buffer past capacity=3, evicting entry #1 (timeout).
	if _, err := e.Exec(ctx, `insert items [{ id = 2, secret = "more_secret" }]`); err != nil {
		_ = e.Close()
		t.Fatalf("slow Exec: %v", err)
	}
	activeAdvance.Store(0)

	entries := e.SlowQueries()
	if len(entries) != 3 {
		_ = e.Close()
		t.Fatalf("SlowQueries len = %d, want 3 (capacity bound): %+v", len(entries), entries)
	}
	// Latest 3: statement error, slow Query, slow Exec.
	if entries[0].ErrorCode == "" ||
		strings.Contains(entries[0].ErrorCode, "missing_tbl") ||
		strings.Contains(entries[0].Query, "leak_token_123") ||
		!strings.Contains(entries[0].Query, "?") {
		_ = e.Close()
		t.Fatalf("unexpected redacted error entry: %+v", entries[0])
	}
	if entries[1].StmtKind != "query" ||
		entries[1].ActiveDuration < 50*time.Millisecond ||
		entries[1].TotalLifetime < entries[1].ActiveDuration ||
		entries[1].Rows != 1 ||
		entries[1].PagesRead == 0 ||
		strings.Contains(entries[1].Query, "== 1") {
		_ = e.Close()
		t.Fatalf("unexpected slow query entry: %+v", entries[1])
	}
	if entries[2].StmtKind != "exec" || strings.Contains(entries[2].Query, "more_secret") {
		_ = e.Close()
		t.Fatalf("unexpected slow exec entry: %+v", entries[2])
	}

	// Verify information_schema.slow_queries exposes all 10 columns cleanly.
	vrows, err := e.Query(ctx, `from information_schema.slow_queries`)
	if err != nil {
		_ = e.Close()
		t.Fatalf("query information_schema.slow_queries: %v", err)
	}
	vCount := 0
	for vrows.Next() {
		row, rerr := vrows.Row()
		if rerr != nil {
			_ = vrows.Close()
			_ = e.Close()
			t.Fatalf("Row: %v", rerr)
		}
		if len(row) != 10 {
			_ = vrows.Close()
			_ = e.Close()
			t.Fatalf("col count = %d, want 10", len(row))
		}
		vCount++
	}
	_ = vrows.Close()
	if vCount != 3 {
		_ = e.Close()
		t.Fatalf("information_schema.slow_queries rows = %d, want 3", vCount)
	}

	// Concurrent -race safety.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				_ = e.SlowQueries()
				_, _ = e.Query(ctx, `from missing_tbl | filter id == 1`)
				vr, qerr := e.Query(ctx, `from information_schema.slow_queries`)
				if qerr == nil {
					_ = vr.Close()
				}
			}
		})
	}
	wg.Wait()

	_ = e.Close()
	if got := e.SlowQueries(); got != nil {
		t.Fatalf("expected nil SlowQueries on closed Engine, got %+v", got)
	}
}

func TestSlowQueryLog_ReturningMultiStmtZeroThresholdAndPrepared(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)

	t.Run("zero_threshold_excludes_canceled", func(t *testing.T) {
		e, err := db.Open(ctx, "slow_zero.db", db.Options{
			FS:                 vfs.NewMemFS(),
			SlowQueryThreshold: 0,
			SlowQueryCapacity:  8,
			Now:                func() time.Time { return base },
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = e.Close() }()

		cctx, ccancel := context.WithCancel(ctx)
		ccancel()
		if _, err := e.Query(cctx, `from information_schema.tables`); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v", err)
		}
		if got := e.SlowQueries(); len(got) != 0 {
			t.Fatalf("expected 0 entries for canceled query at threshold=0, got %+v", got)
		}
	})

	t.Run("returning_nonrow_multistmt_and_prepared", func(t *testing.T) {
		var step atomic.Int64
		e, err := db.Open(ctx, "slow_edges.db", db.Options{
			FS:                 vfs.NewMemFS(),
			SlowQueryThreshold: 50 * time.Millisecond,
			SlowQueryCapacity:  16,
			Now: func() time.Time {
				if step.Load() > 0 {
					return base.Add(time.Duration(step.Add(30)) * time.Millisecond)
				}
				return base
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = e.Close() }()

		if _, err := e.Exec(ctx, `create table items { id = int primary_key, secret = text not_null }`); err != nil {
			t.Fatalf("create: %v", err)
		}

		// 1. DML | returning via Query must record ActiveDuration >= 50ms.
		step.Store(1)
		r1, err := e.Query(ctx, `insert items [{ id = 1, secret = "s1" }] | returning { id }`)
		if err != nil {
			t.Fatalf("Query DML returning: %v", err)
		}
		for r1.Next() {
		}
		_ = r1.Close()
		step.Store(0)

		entries := e.SlowQueries()
		if len(entries) != 1 || entries[0].ActiveDuration < 50*time.Millisecond || entries[0].Rows != 1 {
			t.Fatalf("expected DML | returning slow entry, got %+v", entries)
		}

		// 2. Non-row-returning statement via Query (`newEmptyRows`) must record ActiveDuration >= 50ms.
		step.Store(1)
		r2, err := e.Query(ctx, `insert items [{ id = 2, secret = "s2" }]`)
		if err != nil {
			t.Fatalf("Query non-returning: %v", err)
		}
		_ = r2.Close()
		step.Store(0)

		entries = e.SlowQueries()
		if len(entries) != 2 || entries[1].ActiveDuration < 50*time.Millisecond {
			t.Fatalf("expected non-returning Query slow entry, got %+v", entries)
		}

		// 3. PreparedStmt: pre-expired deadline -> timeout; Exec on pipeline -> stmt_kind="exec";
		//    epoch invalidation -> plan_cache_hit=false.
		psSel, err := e.Prepare(ctx, `from items | filter id == $1`)
		if err != nil {
			t.Fatalf("Prepare sel: %v", err)
		}
		defer func() { _ = psSel.Close() }()

		dctx, dcancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer dcancel()
		if _, err := psSel.Query(dctx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("psSel expired err = %v, want DeadlineExceeded", err)
		}
		entries = e.SlowQueries()
		if len(entries) != 3 || entries[2].ErrorCode != "timeout" {
			t.Fatalf("expected PreparedStmt timeout entry, got %+v", entries)
		}

		// Run DDL to bump catalog epoch so next psSel call recompiles (PlanCacheHit=false).
		if _, err := e.Exec(ctx, `create index idx_items_secret on items { secret }`); err != nil {
			t.Fatalf("create index: %v", err)
		}
		step.Store(1)
		if _, err := psSel.Exec(ctx, 1); err != nil {
			t.Fatalf("psSel.Exec: %v", err)
		}
		step.Store(0)

		entries = e.SlowQueries()
		if len(entries) != 4 || entries[3].StmtKind != "exec" || entries[3].PlanCacheHit {
			t.Fatalf("expected PreparedStmt exec entry with PlanCacheHit=false, got %+v", entries)
		}

		// 4. Multi-statement Exec script with pipeline before slow DML must capture full active duration.
		step.Store(1)
		if _, err := e.Exec(ctx, `from items; insert items [{ id = 3, secret = "s3" }]`); err != nil {
			t.Fatalf("multi-stmt Exec: %v", err)
		}
		step.Store(0)
		entries = e.SlowQueries()
		if len(entries) != 5 || entries[4].ActiveDuration < 50*time.Millisecond || entries[4].StmtKind != "exec" {
			t.Fatalf("expected multi-stmt Exec slow entry, got %+v", entries)
		}

		// 5. DML PreparedStmt after DDL epoch bump must report PlanCacheHit=false.
		psIns, err := e.Prepare(ctx, `insert items [{ id = $1, secret = $2 }]`)
		if err != nil {
			t.Fatalf("Prepare ins: %v", err)
		}
		defer func() { _ = psIns.Close() }()
		if _, err := e.Exec(ctx, `alter table items add tag = text`); err != nil {
			t.Fatalf("alter table: %v", err)
		}
		step.Store(1)
		if _, err := psIns.Exec(ctx, 4, "s4"); err != nil {
			t.Fatalf("psIns.Exec: %v", err)
		}
		step.Store(0)
		entries = e.SlowQueries()
		if got := entries[len(entries)-1]; got.PlanCacheHit || got.StmtKind != "exec" {
			t.Fatalf("expected post-DDL DML PreparedStmt PlanCacheHit=false, got %+v", got)
		}

		// 6. Multi-statement WriteTx.Query ending in DML | returning must not double-count activeDur.
		// Verify directly against unclamped QueryDoneInfo.ExecActiveDuration vs TotalLifetimeDuration
		// across multiple preceding pipelines (2 * D0 + D1 would exceed TotalLifetimeDuration).
		var traceStep atomic.Int64
		var gotDone db.QueryDoneInfo
		eTrace, err := db.Open(ctx, "slow_dml_trace.db", db.Options{
			FS:                 vfs.NewMemFS(),
			SlowQueryThreshold: 50 * time.Millisecond,
			SlowQueryCapacity:  8,
			Now: func() time.Time {
				return base.Add(time.Duration(traceStep.Add(30)) * time.Millisecond)
			},
			TraceHooks: &db.TraceHooks{
				OnQueryDone: func(_ context.Context, info db.QueryDoneInfo) {
					gotDone = info
				},
			},
		})
		if err != nil {
			t.Fatalf("Open eTrace: %v", err)
		}
		defer func() { _ = eTrace.Close() }()
		if _, err := eTrace.Exec(ctx, `create table t_multi { id = int primary_key }`); err != nil {
			t.Fatalf("create t_multi: %v", err)
		}
		wtx, err := eTrace.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		wr, err := wtx.Query(
			ctx,
			`from t_multi | select { id }; from t_multi | select { id }; `+
				`from t_multi | select { id }; insert t_multi [{ id = 5 }] | returning { id }`,
		)
		if err != nil {
			_ = wtx.Rollback()
			t.Fatalf("wtx.Query: %v", err)
		}
		for wr.Next() {
		}
		_ = wr.Close()
		_ = wtx.Rollback()
		if gotDone.ExecActiveDuration > gotDone.TotalLifetimeDuration {
			t.Fatalf(
				"unclamped ExecActiveDuration (%s) exceeded TotalLifetimeDuration (%s) — double-counted",
				gotDone.ExecActiveDuration,
				gotDone.TotalLifetimeDuration,
			)
		}
		entries = eTrace.SlowQueries()
		if len(entries) == 0 || entries[len(entries)-1].ActiveDuration > gotDone.TotalLifetimeDuration {
			t.Fatalf("unexpected slow_dml_trace entries (%+v) vs total=%s", entries, gotDone.TotalLifetimeDuration)
		}
	})
}
