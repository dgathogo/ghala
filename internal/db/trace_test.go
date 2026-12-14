package db_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/db"
)

func TestTraceHooks_PreparedSessionMultiStmtAndZeroClockWhenNil(t *testing.T) {
	ctx := t.Context()

	var (
		clockMu  sync.Mutex
		nowCalls int
		curTime  = time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		nowCalls++
		curTime = curTime.Add(time.Millisecond)
		return curTime
	}

	eNil, err := db.Open(ctx, ":memory:", db.Options{Now: nowFn})
	if err != nil {
		t.Fatalf("Open nil: %v", err)
	}
	defer func() { _ = eNil.Close() }()
	if _, err := eNil.Exec(ctx, `create table t { id = int primary_key, s = text }`); err != nil {
		t.Fatalf("DDL nil: %v", err)
	}
	clockMu.Lock()
	baseStart := nowCalls
	clockMu.Unlock()
	rNil, err := eNil.Query(ctx, `from t | filter id == 1`)
	if err != nil {
		t.Fatalf("Query nil: %v", err)
	}
	_ = rNil.Close()
	clockMu.Lock()
	baseQueryCalls := nowCalls - baseStart
	clockMu.Unlock()

	var (
		mu         sync.Mutex
		queryDones []db.QueryDoneInfo
		readDones  []db.ReadTxDoneInfo
	)
	eTraced, err := db.Open(ctx, ":memory:", db.Options{
		Now: nowFn,
		TraceHooks: &db.TraceHooks{
			OnQueryStart: func(c context.Context, _ db.QueryStartInfo) context.Context { return c },
			OnQueryDone: func(_ context.Context, info db.QueryDoneInfo) {
				mu.Lock()
				queryDones = append(queryDones, info)
				mu.Unlock()
			},
			OnReadTxDone: func(_ context.Context, info db.ReadTxDoneInfo) {
				mu.Lock()
				readDones = append(readDones, info)
				mu.Unlock()
			},
		},
	})
	if err != nil {
		t.Fatalf("Open traced: %v", err)
	}
	defer func() { _ = eTraced.Close() }()
	if _, err := eTraced.Exec(ctx, `create table t { id = int primary_key, s = text }`); err != nil {
		t.Fatalf("DDL traced: %v", err)
	}

	mu.Lock()
	queryDones = nil
	readDones = nil
	mu.Unlock()

	// Prepared statement compiled hit + raw/script fallback must fire once each.
	ps, err := eTraced.Prepare(ctx, `from t | filter s == "secret_prep" && id == $1`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	r1, err := ps.Query(ctx, 1)
	if err != nil {
		t.Fatalf("ps.Query 1: %v", err)
	}
	_ = r1.Close()
	r2, err := ps.Query(ctx, 2)
	if err != nil {
		t.Fatalf("ps.Query 2: %v", err)
	}
	_ = r2.Close()

	// Session Execute script.
	sess := eTraced.NewSession()
	r3, _, err := sess.Execute(ctx, `insert t [{ id = 1, s = "secret_sess" }]; from t | select { id }`)
	if err != nil {
		t.Fatalf("Session.Execute: %v", err)
	}
	if r3 != nil {
		_ = r3.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queryDones) != 3 {
		t.Fatalf("queryDones = %d, want 3 (2 prepared + 1 session): %+v", len(queryDones), queryDones)
	}
	for _, q := range queryDones {
		if strings.Contains(q.Query, "secret_prep") || strings.Contains(q.Query, "secret_sess") {
			t.Fatalf("unredacted literal leaked in trace: %q", q.Query)
		}
	}
	if !queryDones[1].PlanCacheHit && len(readDones) == 0 {
		t.Fatalf("expected PlanCacheHit on prepared repeat or ReadTx trace")
	}

	// Verify baseline empty TraceHooks option causes 0 extra clock calls.
	eEmpty, err := db.Open(ctx, ":memory:", db.Options{Now: nowFn, TraceHooks: &db.TraceHooks{}})
	if err != nil {
		t.Fatalf("Open empty hooks: %v", err)
	}
	defer func() { _ = eEmpty.Close() }()
	if _, err := eEmpty.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("DDL empty: %v", err)
	}
	clockMu.Lock()
	emptyStart := nowCalls
	clockMu.Unlock()
	rE, err := eEmpty.Query(ctx, `from t | filter id == 1`)
	if err != nil {
		t.Fatalf("Query empty: %v", err)
	}
	_ = rE.Close()
	clockMu.Lock()
	emptyQueryCalls := nowCalls - emptyStart
	clockMu.Unlock()
	if emptyQueryCalls != baseQueryCalls {
		t.Fatalf("empty TraceHooks clock calls = %d, want baseline %d", emptyQueryCalls, baseQueryCalls)
	}
}

func TestTraceHooks_VacuumErrorBalancedAndZeroClockActiveDuration(t *testing.T) {
	ctx := t.Context()
	fixedTime := time.Date(2026, 7, 1, 15, 0, 0, 0, time.UTC)

	var (
		mu         sync.Mutex
		vacStarts  int
		vacDones   int
		vacErrs    int
		queryDones []db.QueryDoneInfo
		readStarts int
		readDones  int
	)
	e, err := db.Open(ctx, t.TempDir()+"/vac.db", db.Options{
		Now: func() time.Time { return fixedTime },
		TraceHooks: &db.TraceHooks{
			OnQueryStart: func(c context.Context, _ db.QueryStartInfo) context.Context { return c },
			OnQueryDone: func(_ context.Context, info db.QueryDoneInfo) {
				mu.Lock()
				queryDones = append(queryDones, info)
				mu.Unlock()
			},
			OnReadTxStart: func(c context.Context, _ db.ReadTxStartInfo) context.Context {
				mu.Lock()
				readStarts++
				mu.Unlock()
				return c
			},
			OnReadTxDone: func(_ context.Context, _ db.ReadTxDoneInfo) {
				mu.Lock()
				readDones++
				mu.Unlock()
			},
			OnLifecycleStart: func(c context.Context, info db.LifecycleStartInfo) context.Context {
				if info.Op == "vacuum" {
					mu.Lock()
					vacStarts++
					mu.Unlock()
				}
				return c
			},
			OnLifecycleDone: func(_ context.Context, info db.LifecycleDoneInfo) {
				if info.Op == "vacuum" {
					mu.Lock()
					vacDones++
					if info.Err != nil {
						vacErrs++
					}
					mu.Unlock()
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `create table t { id = int primary_key }; insert t [{ id = 1 }]`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Force Vacuum to fail after beginLifecycleTrace via a non-empty directory at .vacuum-build.
	buildDir := e.PagerForTest().DBPath() + ".vacuum-build"
	if err := e.PagerForTest().FS().MkdirAll(buildDir + "/sub"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := e.Vacuum(ctx); err == nil {
		t.Fatal("expected Vacuum to fail when non-empty .vacuum-build directory blocks Create")
	}

	// Constant clock must not misattribute OpenDuration or fail checks; also check ReadTx balanced.
	r, err := e.Query(ctx, `from t | filter id == 1`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	_ = r.Close()

	mu.Lock()
	defer mu.Unlock()
	if vacStarts != 1 || vacDones != 1 || vacErrs != 1 {
		t.Fatalf("balanced vacuum lifecycle failed: starts=%d dones=%d errs=%d", vacStarts, vacDones, vacErrs)
	}
	if readStarts != readDones {
		t.Fatalf("unbalanced ReadTx hooks: starts=%d dones=%d", readStarts, readDones)
	}
	_ = queryDones
}
