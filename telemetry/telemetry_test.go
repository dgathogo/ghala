//go:build !notelem

package telemetry

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// Tests implementation of SPEC.md Section 9:
// "Local-Only Telemetry & Observability"
// In-process atomic metric counters, TelemetrySnapshot, ResetTelemetry, structured logging via log/slog.

func TestTelemetrySnapshotCollection(t *testing.T) {
	col := NewCollector()

	// Record individual events
	col.RecordPageRead()
	col.RecordPageRead()
	col.RecordPageWrite()
	col.RecordPageEvict()
	col.RecordWALFrameWritten()
	col.RecordWALFrameWritten()
	col.RecordWALFrameWritten()
	col.RecordWALFrameReplayed()
	col.RecordTxCommitted()
	col.RecordTxAborted()
	col.IncActiveTx()
	col.IncActiveTx()
	col.DecActiveTx()
	col.RecordLockConflict()
	col.RecordBTreeSplit()
	col.SetIndexQueuePending(42)
	col.RecordIndexQueueFlushed(10)
	col.RecordError()

	snap := col.Snapshot()

	if snap.PagesReadTotal != 2 {
		t.Errorf("PagesReadTotal got %d, want 2", snap.PagesReadTotal)
	}
	if snap.PagesWrittenTotal != 1 {
		t.Errorf("PagesWrittenTotal got %d, want 1", snap.PagesWrittenTotal)
	}
	if snap.PagesEvictedTotal != 1 {
		t.Errorf("PagesEvictedTotal got %d, want 1", snap.PagesEvictedTotal)
	}
	if snap.WALFramesWrittenTotal != 3 {
		t.Errorf("WALFramesWrittenTotal got %d, want 3", snap.WALFramesWrittenTotal)
	}
	if snap.WALFramesReplayedTotal != 1 {
		t.Errorf("WALFramesReplayedTotal got %d, want 1", snap.WALFramesReplayedTotal)
	}
	if snap.TransactionsCommittedTotal != 1 {
		t.Errorf("TransactionsCommittedTotal got %d, want 1", snap.TransactionsCommittedTotal)
	}
	if snap.TransactionsAbortedTotal != 1 {
		t.Errorf("TransactionsAbortedTotal got %d, want 1", snap.TransactionsAbortedTotal)
	}
	if snap.TransactionsActive != 1 {
		t.Errorf("TransactionsActive got %d, want 1", snap.TransactionsActive)
	}
	if snap.LockConflictsTotal != 1 {
		t.Errorf("LockConflictsTotal got %d, want 1", snap.LockConflictsTotal)
	}
	if snap.BTreeNodeSplitsTotal != 1 {
		t.Errorf("BTreeNodeSplitsTotal got %d, want 1", snap.BTreeNodeSplitsTotal)
	}
	if snap.IndexQueuePending != 42 {
		t.Errorf("IndexQueuePending got %d, want 42", snap.IndexQueuePending)
	}
	if snap.IndexQueueFlushedTotal != 10 {
		t.Errorf("IndexQueueFlushedTotal got %d, want 10", snap.IndexQueueFlushedTotal)
	}
	if snap.ErrorsTotal != 1 {
		t.Errorf("ErrorsTotal got %d, want 1", snap.ErrorsTotal)
	}
	if snap.GoroutinesActive == 0 {
		t.Errorf("GoroutinesActive should be > 0, got %d", snap.GoroutinesActive)
	}
}

func TestTelemetryReset(t *testing.T) {
	col := NewCollector()

	col.RecordPageRead()
	col.RecordPageWrite()
	col.RecordError()

	if snap := col.Snapshot(); snap.PagesReadTotal != 1 {
		t.Fatalf("expected 1 page read before reset, got %d", snap.PagesReadTotal)
	}

	col.Reset()

	snap := col.Snapshot()
	if snap.PagesReadTotal != 0 || snap.PagesWrittenTotal != 0 || snap.ErrorsTotal != 0 {
		t.Errorf("expected all counters 0 after reset, got %+v", snap)
	}
}

func TestTelemetryConcurrentAccess(t *testing.T) {
	col := NewCollector()
	const goroutines = 10
	const iterations = 500

	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				col.RecordPageRead()
				col.RecordPageWrite()
				col.RecordWALFrameWritten()
				col.IncActiveTx()
				col.DecActiveTx()
				_ = col.Snapshot()
			}
		}()
	}
	wg.Wait()

	snap := col.Snapshot()
	if snap.PagesReadTotal != uint64(goroutines*iterations) {
		t.Errorf("PagesReadTotal got %d, want %d", snap.PagesReadTotal, goroutines*iterations)
	}
	if snap.TransactionsActive != 0 {
		t.Errorf("TransactionsActive got %d, want 0", snap.TransactionsActive)
	}
}

func TestStructuredLogging(t *testing.T) {
	var buf bytes.Buffer

	// 1. Writer-based logger
	logger := NewLogger(&buf)
	logger.Info("database started", "version", 1)
	logger.Debug("page read", "page_id", 5)

	out := buf.String()
	if !strings.Contains(out, "database started") || !strings.Contains(out, "version=1") {
		t.Errorf("expected log output, got: %s", out)
	}

	// 2. slog.Logger
	buf.Reset()
	slogHandler := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	slogLogger := slog.New(slogHandler)
	wrapped := NewLogger(slogLogger)
	wrapped.Info("checkpoint completed", "lsn", 1000)

	out2 := buf.String()
	if !strings.Contains(out2, "checkpoint completed") || !strings.Contains(out2, "lsn=1000") {
		t.Errorf("expected slog output, got: %s", out2)
	}

	// 3. Silent logger (nil)
	silent := NewLogger(nil)
	silent.Info("nothing will happen")
	silent.Debug("nothing will happen")
	silent.Error("nothing will happen")
}
