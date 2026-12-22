package pager

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

type pagerCapturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type pagerCaptureHandler struct {
	mu      sync.Mutex
	minLvl  slog.Level
	records []pagerCapturedLog
}

func (h *pagerCaptureHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.minLvl
}

func (h *pagerCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, pagerCapturedLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *pagerCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *pagerCaptureHandler) WithGroup(string) slog.Handler      { return h }

func (h *pagerCaptureHandler) snapshot() []pagerCapturedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]pagerCapturedLog, len(h.records))
	copy(out, h.records)
	return out
}

func (h *pagerCaptureHandler) countMsg(level slog.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.level == level && strings.Contains(strings.ToLower(r.msg), strings.ToLower(substr)) {
			n++
		}
	}
	return n
}

func TestPagerLogger_RecoveryBackpressureStallAndNonceLatches(t *testing.T) {
	ctx := t.Context()
	handler := &pagerCaptureHandler{minLvl: slog.LevelInfo}
	logger := slog.New(handler)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	fs := vfs.NewMemFS()
	p, err := Open(ctx, "logged.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		DisableAutoCheckpoint: true,
		Logger:                logger,
		Now:                   nowFn,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write uncheckpointed frames so reopen logs WAL recovery Info.
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		wp.Release()
		return nil
	}); err != nil {
		_ = p.Close()
		t.Fatalf("Update #1: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	p2, err := Open(ctx, "logged.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		DisableAutoCheckpoint: true,
		AutoCheckpointPages:   1,
		Logger:                logger,
		Now:                   nowFn,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if handler.countMsg(slog.LevelInfo, "recovery") == 0 {
		t.Errorf("expected Info log for WAL recovery; records=%+v", handler.snapshot())
	}

	// Test reader stall warning (>= 30s) deduped per OldestReaderLSN.
	rtx, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if err := p2.Update(ctx, func(rw PageReadWriter) error {
		wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		wp.Release()
		return nil
	}); err != nil {
		_ = rtx.Close()
		t.Fatalf("Update under reader: %v", err)
	}
	clockMu.Lock()
	curTime = curTime.Add(45 * time.Second)
	clockMu.Unlock()

	_, _ = p2.Checkpoint(ctx, CheckpointPassive)
	_, _ = p2.Checkpoint(ctx, CheckpointPassive)
	_ = rtx.Close()
	if n := handler.countMsg(slog.LevelWarn, "blocked by active reader"); n != 1 {
		t.Errorf("reader stall warn count = %d, want 1 (deduped); records=%+v", n, handler.snapshot())
	}

	// Drain reset under DisableAutoCheckpoint: open two sequential readers at the same snapshotLSN
	// while CheckpointRestart waits to reset the WAL, and verify closing the first resets dedup state.
	rtxSame1, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead same1: %v", err)
	}
	clockMu.Lock()
	curTime = curTime.Add(45 * time.Second)
	clockMu.Unlock()
	rstCtx1, cancel1 := context.WithTimeout(ctx, 15*time.Millisecond)
	_, _ = p2.Checkpoint(rstCtx1, CheckpointRestart)
	cancel1()
	_ = rtxSame1.Close()
	if n := handler.countMsg(slog.LevelWarn, "blocked by active reader"); n != 2 {
		t.Errorf("reader stall warn count for same1 = %d, want 2; records=%+v", n, handler.snapshot())
	}

	rtxSame2, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead same2: %v", err)
	}
	clockMu.Lock()
	curTime = curTime.Add(45 * time.Second)
	clockMu.Unlock()
	rstCtx2, cancel2 := context.WithTimeout(ctx, 15*time.Millisecond)
	_, _ = p2.Checkpoint(rstCtx2, CheckpointRestart)
	cancel2()
	_ = rtxSame2.Close()
	if n := handler.countMsg(slog.LevelWarn, "blocked by active reader"); n != 3 {
		t.Errorf(
			"reader stall warn count after drain+reopen at same LSN = %d, want 3; records=%+v",
			n,
			handler.snapshot(),
		)
	}

	// Test latched 80% and 95% encrypted nonce budget warnings (each fires once).
	threshold80 := page.MaxEncryptedPageWrites * 80 / 100
	threshold95 := page.MaxEncryptedPageWrites * 95 / 100
	p2.cipher.AdvanceWrites(threshold80 + 10)
	for range 2 {
		if err := p2.Update(ctx, func(rw PageReadWriter) error {
			wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			wp.Release()
			return nil
		}); err != nil {
			t.Fatalf("Update at 80%%: %v", err)
		}
	}
	if n := handler.countMsg(slog.LevelWarn, "80%"); n != 1 {
		t.Errorf("80%% nonce warn count = %d, want 1 (latched); records=%+v", n, handler.snapshot())
	}
	p2.cipher.AdvanceWrites(threshold95 + 10)
	for range 2 {
		if err := p2.Update(ctx, func(rw PageReadWriter) error {
			wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			wp.Release()
			return nil
		}); err != nil {
			t.Fatalf("Update at 95%%: %v", err)
		}
	}
	if n := handler.countMsg(slog.LevelWarn, "95%"); n != 1 {
		t.Errorf("95%% nonce warn count = %d, want 1 (latched); records=%+v", n, handler.snapshot())
	}

	// ReplaceFromVacuumTemp resets 80%/95% nonce warning latches after salt rotation.
	pTmp, err := Open(ctx, "logged.db.vacuum-tmp", Options{
		FS:                    fs,
		EncryptionKey:         key,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open vacuum-tmp: %v", err)
	}
	if err := pTmp.Close(); err != nil {
		t.Fatalf("Close vacuum-tmp: %v", err)
	}
	if err := p2.ReplaceFromVacuumTemp(ctx, "logged.db.vacuum-tmp"); err != nil {
		t.Fatalf("ReplaceFromVacuumTemp: %v", err)
	}
	p2.cipher.AdvanceWrites(threshold80 + 10)
	if err := p2.Update(ctx, func(rw PageReadWriter) error {
		wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		wp.Release()
		return nil
	}); err != nil {
		t.Fatalf("Update post-vacuum 80%%: %v", err)
	}
	if n := handler.countMsg(slog.LevelWarn, "80%"); n != 2 {
		t.Errorf("post-vacuum 80%% nonce warn count = %d, want 2; records=%+v", n, handler.snapshot())
	}

	// Test MaxWALSize backpressure warning.
	pCap, err := Open(ctx, "walcap.db", Options{
		FS:                    vfs.NewMemFS(),
		MaxWALSizeBytes:       WALHeaderSize + WALFrameHeaderSize,
		DisableAutoCheckpoint: true,
		Logger:                logger,
	})
	if err != nil {
		t.Fatalf("Open walcap: %v", err)
	}
	defer func() { _ = pCap.Close() }()
	pinCap, err := pCap.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead walcap: %v", err)
	}
	err = pCap.Update(ctx, func(rw PageReadWriter) error {
		wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		wp.Release()
		return nil
	})
	_ = pinCap.Close()
	if !errors.Is(err, ErrWALSizeLimitExceeded) {
		t.Fatalf("Update err = %v, want ErrWALSizeLimitExceeded", err)
	}
	if n := handler.countMsg(slog.LevelWarn, "wal size limit"); n == 0 {
		t.Errorf("expected MaxWALSize Warn log; records=%+v", handler.snapshot())
	}
}

func TestCommitTrace_SavepointRollbackErrorReportsDirtyPages(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	var got []CommitTraceInfo
	p, err := Open(ctx, "sperr.db", Options{
		FS:                    fs,
		CacheSizeBytes:        int64(MinCacheFrames) * int64(page.PageSize),
		DisableAutoCheckpoint: true,
		CommitTrace: func(info CommitTraceInfo) {
			got = append(got, info)
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	// Allocate one unspilled dirty page BEFORE savepoint so firstDirtyGen holds it while txSlots is empty.
	wpPre, aerr := wtx.AllocPage(ctx, page.KindTableLeaf)
	if aerr != nil {
		_ = wtx.Rollback()
		t.Fatalf("AllocPage pre-sp: %v", aerr)
	}
	wpPre.Release()
	if err := wtx.Savepoint(ctx, "sp1"); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("Savepoint: %v", err)
	}
	// Spill > 256 KiB after savepoint so walWriteBuf flushes to walFile and triggers Truncate on RollbackTo.
	for range MinCacheFrames * 4 {
		wp, aerr := wtx.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			_ = wtx.Rollback()
			t.Fatalf("AllocPage: %v", aerr)
		}
		wp.Release()
	}
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
	if err := wtx.RollbackTo(ctx, "sp1"); err == nil {
		t.Fatal("expected RollbackTo truncate fault")
	}
	if len(got) != 1 || got[0].Committed || got[0].DirtyPages == 0 || got[0].Err == nil {
		t.Fatalf("expected CommitTrace rollback error with DirtyPages > 0; got=%+v", got)
	}
}
