package wal

// Contract tests for writer hooks.
//
// Semantics under test:
//   - The writer is the single choke point for durable log events, so hooks
//     fire exactly once per successful AppendFrame, Commit, and Abort —
//     regardless of which package issued the call.
//   - Hooks observe successes only: a failed append reports nothing.
//   - A writer without hooks behaves exactly as before.

import (
	"path/filepath"
	"testing"
)

type hookRecorder struct {
	frames, commits, aborts int
}

func TestWriterHooks_FireOnSuccess(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(filepath.Join(dir, "hooks.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	var rec hookRecorder
	w.SetHooks(WriterHooks{
		FrameAppended: func() { rec.frames++ },
		Committed:     func() { rec.commits++ },
		Aborted:       func() { rec.aborts++ },
	})

	if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 4), []byte("data")); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	if _, err := w.AppendFrame(NewFrame(0, 2, 2, FrameTypePageWrite, 4), []byte("data")); err != nil {
		t.Fatalf("second AppendFrame: %v", err)
	}
	if err := w.Commit(1); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Abort(2); err != nil {
		t.Fatalf("Abort: %v", err)
	}

	if rec.frames != 2 || rec.commits != 1 || rec.aborts != 1 {
		t.Fatalf("hook counts: frames=%d commits=%d aborts=%d, want 2/1/1", rec.frames, rec.commits, rec.aborts)
	}
}

func TestWriterHooks_NilHooksAreNoOp(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenWriter(filepath.Join(dir, "nohooks.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	// No SetHooks call: the writer must operate exactly as before.
	if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 4), []byte("data")); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	if err := w.Commit(1); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Abort(2); err != nil {
		t.Fatalf("Abort: %v", err)
	}
}
