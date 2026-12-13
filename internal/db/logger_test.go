package db_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/db"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureSlogHandler struct {
	mu      sync.Mutex
	minLvl  slog.Level
	records []capturedLog
}

func (h *captureSlogHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.minLvl
}

func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureSlogHandler) snapshot() []capturedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLog, len(h.records))
	copy(out, h.records)
	return out
}

func TestDBLogger_ContentionVacuumSlowQueryAndErrorRedaction(t *testing.T) {
	ctx := t.Context()
	handler := &captureSlogHandler{minLvl: slog.LevelDebug}
	logger := slog.New(handler)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	callCount := 0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		callCount++
		// Advance by 250ms per tick after query start checks if requested.
		return curTime
	}

	e, err := db.Open(ctx, ":memory:", db.Options{
		Logger:      logger,
		Now:         nowFn,
		BusyTimeout: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `
		create table users { id = int primary_key, secret = text not_null, born = date };
		insert users [{ id = 1, secret = "topsecret_seed" }];
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1. Write lock contention logs Warn.
	wtx, err := e.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := e.BeginWrite(ctx); err == nil {
		_ = wtx.Rollback()
		t.Fatal("expected ErrLocked on overlapping BeginWrite")
	}
	_ = wtx.Rollback()

	// 2. Statement errors log Debug with redacted query and safe error category
	// (no literal or param leakage across syntax, semantic, and runtime coercion errors).
	_, err = e.Query(ctx, `from users | filter secret == "inline_secret_val" && missing_col == $1`, "bound_secret_arg")
	if err == nil {
		t.Fatal("expected semantic error for missing_col")
	}
	if _, err = e.Query(ctx, `from users | "super_secret_pw"`); err == nil {
		t.Fatal("expected syntax error")
	}
	if _, err = e.Exec(ctx, `insert users [{ id = 2, secret = "ok", born = "secret_not_a_date" }]`); err == nil {
		t.Fatal("expected semantic date literal error")
	}
	if _, err = e.Query(ctx, `from users | filter regex secret $1`, "[bound_bad_regex_secret"); err == nil {
		t.Fatal("expected runtime regex coercion error")
	}

	// 3. Vacuum logs Info.
	if err := e.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}

	// 4. Slow query via advancing clock between calls logs Debug with redacted query.
	slowE, err := db.Open(ctx, ":memory:", db.Options{
		Logger: logger,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			curTime = curTime.Add(250 * time.Millisecond)
			return curTime
		},
	})
	if err != nil {
		t.Fatalf("Open slowE: %v", err)
	}
	defer func() { _ = slowE.Close() }()
	if _, err := slowE.Exec(ctx, `create table t { id = int primary_key, pw = text }`); err != nil {
		t.Fatalf("slowE DDL: %v", err)
	}
	r, err := slowE.Query(ctx, `from t | filter pw == "ultra_secret_password" | select { id }`)
	if err != nil {
		t.Fatalf("slowE query: %v", err)
	}
	for r.Next() {
	}
	_ = r.Close()

	recs := handler.snapshot()
	var sawLockWarn, sawErrDebug, sawVacuumInfo, sawSlowDebug bool
	secrets := []string{
		"inline_secret_val",
		"bound_secret_arg",
		"ultra_secret_password",
		"super_secret_pw",
		"secret_not_a_date",
		"bound_bad_regex_secret",
	}
	for _, rec := range recs {
		for k, v := range rec.attrs {
			for _, sec := range secrets {
				if strings.Contains(v, sec) {
					t.Fatalf("unredacted secret %q leaked in log attr %s=%q (msg=%q)", sec, k, v, rec.msg)
				}
			}
		}
		q := rec.attrs["query"]
		if rec.level == slog.LevelWarn && strings.Contains(strings.ToLower(rec.msg), "lock") {
			sawLockWarn = true
		}
		if rec.level == slog.LevelInfo && strings.Contains(strings.ToLower(rec.msg), "vacuum") {
			sawVacuumInfo = true
		}
		if rec.level == slog.LevelDebug && strings.Contains(q, "missing_col") && strings.Contains(q, "?") {
			sawErrDebug = true
		}
		if rec.level == slog.LevelDebug && strings.Contains(strings.ToLower(rec.msg), "slow") &&
			strings.Contains(q, "?") {
			sawSlowDebug = true
		}
	}
	if !sawLockWarn {
		t.Errorf("missing Warn log for write lock contention; records=%+v", recs)
	}
	if !sawVacuumInfo {
		t.Errorf("missing Info log for vacuum completion; records=%+v", recs)
	}
	if !sawErrDebug {
		t.Errorf("missing Debug log with redacted query for statement error; records=%+v", recs)
	}
	if !sawSlowDebug {
		t.Errorf("missing Debug log with redacted query for slow query; records=%+v", recs)
	}
}

func TestDBLogger_ZeroOverheadWhenDisabledOrNil(t *testing.T) {
	ctx := t.Context()
	var nowCalls int
	nowFn := func() time.Time {
		nowCalls++
		return time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	}

	// nil logger
	eNil, err := db.Open(ctx, ":memory:", db.Options{Now: nowFn})
	if err != nil {
		t.Fatalf("Open nil logger: %v", err)
	}
	defer func() { _ = eNil.Close() }()
	if _, err := eNil.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("DDL: %v", err)
	}
	nowBefore := nowCalls
	r, err := eNil.Query(ctx, `from t | filter id == 1`)
	if err != nil {
		t.Fatalf("Query nil logger: %v", err)
	}
	_ = r.Close()
	nilQueryNowCalls := nowCalls - nowBefore

	// LevelInfo logger disables Debug slow-query timing and adds zero extra now calls.
	infoHandler := &captureSlogHandler{minLvl: slog.LevelInfo}
	eInfo, err := db.Open(ctx, ":memory:", db.Options{
		Logger: slog.New(infoHandler),
		Now:    nowFn,
	})
	if err != nil {
		t.Fatalf("Open info logger: %v", err)
	}
	defer func() { _ = eInfo.Close() }()
	if _, err := eInfo.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("DDL info: %v", err)
	}
	nowBefore = nowCalls
	r2, err := eInfo.Query(ctx, `from t | filter id == 1`)
	if err != nil {
		t.Fatalf("Query info logger: %v", err)
	}
	_ = r2.Close()
	infoQueryNowCalls := nowCalls - nowBefore
	if infoQueryNowCalls != nilQueryNowCalls {
		t.Fatalf(
			"expected zero extra now calls above Debug level: nil=%d info=%d",
			nilQueryNowCalls,
			infoQueryNowCalls,
		)
	}
}
