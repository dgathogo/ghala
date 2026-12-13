package db_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/telemetry"
)

func metricMapFromSlice(snap []telemetry.Metric) map[string]int64 {
	out := make(map[string]int64, len(snap))
	for _, m := range snap {
		out[m.Name] = m.Value
	}
	return out
}

func metricMapFromVirtualTable(t *testing.T, rtx *db.ReadTx) map[string]int64 {
	t.Helper()
	rows, err := rtx.Query(t.Context(), `from information_schema.telemetry | select { metric, value }`)
	if err != nil {
		t.Fatalf("query information_schema.telemetry: %v", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]int64)
	for rows.Next() {
		var name string
		var val int64
		if err := rows.Scan(&name, &val); err != nil {
			t.Fatalf("scan telemetry row: %v", err)
		}
		out[name] = val
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("telemetry rows err: %v", err)
	}
	return out
}

func TestTelemetryUnificationAndGroupCommitAccounting(t *testing.T) {
	ctx := t.Context()
	nowMu := sync.Mutex{}
	curTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}

	dir := t.TempDir()
	dbPath := dir + "/tel.ghala"
	e, err := db.Open(ctx, dbPath, db.Options{Now: nowFn, PlanCacheSize: 32})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := e.Exec(ctx, `
		create table items { id = int primary_key autoincrement, v = text not_null };
		insert items [{ v = "a" }, { v = "b" }];
	`); err != nil {
		_ = e.Close()
		t.Fatalf("seed: %v", err)
	}
	// Run a cached query twice to generate plan_cache_hits/misses and pool hits/misses, plus one erroring query.
	for range 2 {
		r, qerr := e.Query(ctx, `from items | filter id == 1 | select { v }`)
		if qerr != nil {
			_ = e.Close()
			t.Fatalf("query: %v", qerr)
		}
		_ = r.Close()
	}
	if _, err := e.Query(ctx, `from no_such_table | select { id }`); err == nil {
		_ = e.Close()
		t.Fatal("expected error for missing table")
	}

	// Reopen without checkpointing to verify wal_frames_replayed_total > 0.
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	e, err = db.Open(ctx, dbPath, db.Options{Now: nowFn, PlanCacheSize: 32})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = e.Close() }()

	for range 3 {
		r, qerr := e.Query(ctx, `from items | select { id }`)
		if qerr != nil {
			t.Fatalf("post-reopen query: %v", qerr)
		}
		for r.Next() {
		}
		if rerr := r.Err(); rerr != nil {
			_ = r.Close()
			t.Fatalf("post-reopen rows err: %v", rerr)
		}
		_ = r.Close()
	}
	if _, err := e.Query(ctx, `from no_such_table | select { id }`); err == nil {
		t.Fatal("expected error for missing table")
	}

	// Pin an older ReadTx so active_readers, oldest_reader_lsn, and oldest_reader_age_ms are non-zero.
	pinned, err := e.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	nowMu.Lock()
	curTime = curTime.Add(3 * time.Second)
	nowMu.Unlock()

	rtxCheck, err := e.BeginRead(ctx)
	if err != nil {
		_ = pinned.Close()
		t.Fatalf("BeginRead check: %v", err)
	}
	vtMap := metricMapFromVirtualTable(t, rtxCheck)
	_ = rtxCheck.Close()
	_ = pinned.Close()

	st := e.Stats()
	stMap := metricMapFromSlice(st.Telemetry)

	if _, exists := stMap["flush_refusals_total"]; exists {
		t.Fatalf("flush_refusals_total should be removed from telemetry registry")
	}
	for _, wantName := range []string{
		"pool_hits_total",
		"pool_misses_total",
		"pages_evicted_total",
		"pages_flushed_total",
		"in_place_slot_reuses_total",
		"wal_frames_written_total",
		"wal_frames_committed_total",
		"wal_frames_replayed_total",
		"wal_size_bytes",
		"active_readers",
		"pinned_frames",
		"oldest_reader_lsn",
		"oldest_reader_age_ms",
		"checkpoints_completed_total",
		"encrypted_page_writes_total",
		"free_pages_available",
		"free_pages_pending",
		"plan_cache_hits_total",
		"plan_cache_misses_total",
		"plan_cache_entries",
		"tx_committed_total",
		"tx_aborted_total",
		"tx_active",
		"tx_group_commit_batches_total",
		"tx_update_calls_committed_total",
		"tx_savepoint_rollbacks_total",
		"gate_busy_total",
		"queries_total",
		"query_errors_total",
		"errors_total",
	} {
		if _, ok := stMap[wantName]; !ok {
			t.Errorf("Stats().Telemetry missing %q", wantName)
		}
		if _, ok := vtMap[wantName]; !ok {
			t.Errorf("information_schema.telemetry missing %q", wantName)
		}
	}

	if stMap["pool_hits_total"] == 0 || stMap["pool_hits_total"] != int64(st.Pager.CacheHits) {
		t.Errorf("pool_hits_total=%d, want non-zero Pager.CacheHits=%d", stMap["pool_hits_total"], st.Pager.CacheHits)
	}
	if stMap["wal_frames_replayed_total"] == 0 {
		t.Errorf("wal_frames_replayed_total = 0 after uncheckpointed reopen, want > 0")
	}
	if vtMap["active_readers"] < 2 || vtMap["oldest_reader_age_ms"] < 3000 {
		t.Errorf("vt active_readers=%d oldest_reader_age_ms=%d, want >=2 and >=3000",
			vtMap["active_readers"], vtMap["oldest_reader_age_ms"])
	}
	if stMap["queries_total"] < 1 || vtMap["queries_total"] < 1 {
		t.Errorf("queries_total = (%d, %d), want >= 1", stMap["queries_total"], vtMap["queries_total"])
	}
}

func TestUpdateGroupCommitTxAccounting(t *testing.T) {
	ctx := t.Context()
	e, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `create table items { id = int primary_key autoincrement, v = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	before := metricMapFromSlice(e.Stats().Telemetry)

	// 1. Inside Engine.Update: tx_active == 1; failed Update rolls back physical batch and increments aborted+savepoint.
	var activeInside int64 = -1
	sentinelErr := errors.New("boom")
	if err := e.Update(ctx, func(wtx *db.WriteTx) error {
		activeInside = metricMapFromSlice(e.Stats().Telemetry)["tx_active"]
		if _, xerr := wtx.Exec(ctx, `insert items [{ v = "will-rollback" }]`); xerr != nil {
			return xerr
		}
		return sentinelErr
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("expected sentinelErr, got %v", err)
	}
	if activeInside != 1 {
		t.Fatalf("tx_active inside Update = %d, want 1", activeInside)
	}
	afterFail := metricMapFromSlice(e.Stats().Telemetry)
	if afterFail["tx_active"] != 0 {
		t.Fatalf("tx_active after failed Update = %d, want 0", afterFail["tx_active"])
	}
	if afterFail["tx_aborted_total"] != before["tx_aborted_total"]+1 {
		t.Errorf("tx_aborted_total = %d, want %d", afterFail["tx_aborted_total"], before["tx_aborted_total"]+1)
	}
	if afterFail["tx_savepoint_rollbacks_total"] != before["tx_savepoint_rollbacks_total"]+1 {
		t.Errorf("tx_savepoint_rollbacks_total = %d, want %d",
			afterFail["tx_savepoint_rollbacks_total"], before["tx_savepoint_rollbacks_total"]+1)
	}
	if afterFail["tx_committed_total"] != before["tx_committed_total"] {
		t.Errorf("tx_committed_total changed on aborted batch: %d vs %d",
			afterFail["tx_committed_total"], before["tx_committed_total"])
	}

	// 2. Concurrent group-committed Updates (3 succeed, 1 fails).
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = e.Update(ctx, func(wtx *db.WriteTx) error {
				if idx == 3 {
					return sentinelErr
				}
				_, xerr := wtx.Exec(ctx, `insert items [{ v = "ok" }]`)
				return xerr
			})
		}(i)
	}
	wg.Wait()

	afterConc := metricMapFromSlice(e.Stats().Telemetry)
	if afterConc["tx_active"] != 0 {
		t.Fatalf("tx_active after concurrent Updates = %d, want 0", afterConc["tx_active"])
	}
	if delta := afterConc["tx_update_calls_committed_total"] - afterFail["tx_update_calls_committed_total"]; delta != 3 {
		t.Errorf("tx_update_calls_committed_total delta = %d, want 3", delta)
	}
	if delta := afterConc["tx_savepoint_rollbacks_total"] - afterFail["tx_savepoint_rollbacks_total"]; delta != 1 {
		t.Errorf("tx_savepoint_rollbacks_total delta = %d, want 1", delta)
	}
}

func TestPreparedStmtExecDrainErrorUpdatesQueryErrorsTotal(t *testing.T) {
	ctx := t.Context()
	e, err := db.Open(ctx, ":memory:", db.Options{PlanCacheSize: 32})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `
		create table nums { id = int primary_key, d = int not_null };
		insert nums [{ id = 1, d = 0 }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	ps, err := e.Prepare(ctx, `from nums | select { q = 10 / d }`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = ps.Close() }()

	before := metricMapFromSlice(e.Stats().Telemetry)
	if _, err := ps.Exec(ctx); err == nil {
		t.Fatal("expected division-by-zero error when draining prepared pipeline")
	}
	after := metricMapFromSlice(e.Stats().Telemetry)

	if delta := after["queries_total"] - before["queries_total"]; delta != 1 {
		t.Errorf("queries_total delta = %d, want 1", delta)
	}
	if delta := after["query_errors_total"] - before["query_errors_total"]; delta != 1 {
		t.Errorf("query_errors_total delta = %d, want 1", delta)
	}
}
