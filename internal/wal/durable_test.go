package wal

import (
	"os"
	"path/filepath"
	"testing"
)

// Contract tests for durable-LSN tracking:
//
// - DurableLSN reports the highest LSN known to be durable. Appending frames
//   never advances it; Sync always does, and Commit does when a commit barrier
//   is configured (with no barrier, durability is deferred to the next Sync).
// - A writer reopened over an existing WAL reports the recovered maximum LSN
//   as durable: the previous session fsynced every frame it left behind (torn
//   tails are truncated at open), so the surviving frames are durable.

func TestWriter_DurableLSNAdvancesOnlyOnSync(t *testing.T) {
	w, err := OpenWriter(filepath.Join(t.TempDir(), "durable.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Configure a commit barrier so Commit is expected to advance the watermark.
	w.SetCommitSync(func(*os.File) error { return nil })

	if got := w.DurableLSN(); got != 0 {
		t.Fatalf("fresh writer DurableLSN = %d, want 0", got)
	}

	if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	if got := w.DurableLSN(); got != 0 {
		t.Fatalf("DurableLSN after append = %d, want 0 (append is not durable)", got)
	}
	if got := w.LSN(); got != 1 {
		t.Fatalf("LSN after append = %d, want 1", got)
	}

	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := w.DurableLSN(); got != 1 {
		t.Fatalf("DurableLSN after sync = %d, want 1", got)
	}

	for range 2 {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame: %v", err)
		}
	}
	if got := w.DurableLSN(); got != 1 {
		t.Fatalf("DurableLSN after two appends = %d, want 1", got)
	}

	if err := w.Commit(7); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := w.DurableLSN(); got != 4 {
		t.Fatalf("DurableLSN after commit = %d, want 4 (two frames + commit mark)", got)
	}
}

func TestWriter_DurableLSNAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	for range 3 {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame: %v", err)
		}
	}
	if err := w.Commit(1); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("reopen OpenWriter: %v", err)
	}
	defer func() { _ = w2.Close() }()

	// The surviving frames were fsynced by the previous session, so the
	// recovered maximum LSN is durable.
	if got, want := w2.DurableLSN(), w2.LSN(); got != want {
		t.Fatalf("reopened DurableLSN = %d, want %d", got, want)
	}
}
