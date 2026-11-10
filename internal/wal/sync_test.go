package wal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestWriter_CommitBarrier pins the commit durability contract: Commit applies
// the configured barrier and advances the durable watermark only when a barrier
// is set. A nil barrier (deferred durability) writes the mark but leaves the
// durable watermark behind, so the buffer pool's write-ahead tripwire keeps the
// pages in memory until a checkpoint Sync flushes the log.
func TestWriter_CommitBarrier(t *testing.T) {
	tests := []struct {
		name        string
		barrier     func(*os.File) error
		wantBarrier bool
		wantDurable bool
	}{
		{name: "deferred applies no barrier", barrier: nil, wantBarrier: false, wantDurable: false},
		{
			name:        "configured barrier is applied",
			barrier:     func(*os.File) error { return nil },
			wantBarrier: true,
			wantDurable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.wal")
			w, err := OpenWriter(path)
			if err != nil {
				t.Fatalf("OpenWriter: %v", err)
			}
			defer w.Close()

			var calls int
			if tt.barrier != nil {
				w.SetCommitSync(func(f *os.File) error {
					calls++
					return tt.barrier(f)
				})
			}

			if _, err := w.AppendPageWrite(1, 7, make([]byte, 16)); err != nil {
				t.Fatalf("AppendPageWrite: %v", err)
			}
			if err := w.Commit(1); err != nil {
				t.Fatalf("Commit: %v", err)
			}

			if got := calls > 0; got != tt.wantBarrier {
				t.Errorf("barrier applied = %v, want %v", got, tt.wantBarrier)
			}
			if got := w.DurableLSN() > 0; got != tt.wantDurable {
				t.Errorf("durable watermark advanced = %v, want %v", got, tt.wantDurable)
			}
		})
	}
}

// TestWriter_CommitBarrierError verifies a failing barrier surfaces as an error
// and does not advance the durable watermark.
func TestWriter_CommitBarrierError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	sentinel := errors.New("barrier failed")
	w.SetCommitSync(func(*os.File) error { return sentinel })

	if _, err := w.AppendPageWrite(1, 7, make([]byte, 16)); err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}
	if err := w.Commit(1); !errors.Is(err, sentinel) {
		t.Fatalf("Commit error = %v, want %v", err, sentinel)
	}
	if w.DurableLSN() != 0 {
		t.Errorf("durable watermark = %d after a failed barrier, want 0", w.DurableLSN())
	}
}

// TestWriter_WriteCommitMarkNoBarrier verifies WriteCommitMark assigns an LSN
// and writes the frame without applying the barrier, so a caller can batch the
// barrier across several marks.
func TestWriter_WriteCommitMarkNoBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	var calls int
	w.SetCommitSync(func(*os.File) error { calls++; return nil })

	lsn, err := w.WriteCommitMark(1)
	if err != nil {
		t.Fatalf("WriteCommitMark: %v", err)
	}
	if lsn == 0 {
		t.Fatal("WriteCommitMark returned LSN 0")
	}
	if calls != 0 {
		t.Errorf("WriteCommitMark applied the barrier %d times, want 0", calls)
	}
	if w.DurableLSN() != 0 {
		t.Errorf("durable watermark = %d, want 0 before the barrier", w.DurableLSN())
	}

	if err := w.ApplyCommitBarrier(lsn); err != nil {
		t.Fatalf("ApplyCommitBarrier: %v", err)
	}
	if calls != 1 {
		t.Errorf("ApplyCommitBarrier applied the barrier %d times, want 1", calls)
	}
	if w.DurableLSN() < lsn {
		t.Errorf("durable watermark = %d, want >= %d", w.DurableLSN(), lsn)
	}
}
