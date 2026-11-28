package wal

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract: Frame.Encode rejects payloads whose length disagrees with
// payloadLength instead of panicking or producing a corrupt CRC.
func TestFrame_EncodeRejectsPayloadLengthMismatch(t *testing.T) {
	f := NewFrame(1, 1, 10, FrameTypePageWrite, 4)
	buf := make([]byte, MaxWALFrameSize)
	if err := f.Encode(buf, []byte{1, 2}); !errors.Is(err, ErrInvalidFrameSize) {
		t.Fatalf("short payload err = %v, want ErrInvalidFrameSize", err)
	}
	if err := f.Encode(buf, []byte{1, 2, 3, 4, 5, 6}); !errors.Is(err, ErrInvalidFrameSize) {
		t.Fatalf("long payload err = %v, want ErrInvalidFrameSize", err)
	}
}

// Contract: concurrent Sync / ApplyCommitBarrier and Close never race on the
// underlying file descriptor.
func TestWriter_ConcurrentSyncAndCloseNoRace(t *testing.T) {
	w, err := OpenWriter(filepath.Join(t.TempDir(), "race.wal"))
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	img := make([]byte, page.PageSize)
	if _, err := w.AppendPageWrite(1, 10, img); err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 10 {
			_ = w.Sync()
		}
	})
	wg.Go(func() {
		_ = w.Close()
	})
	wg.Wait()
}

// Contract: Recovery.Redo stops cleanly on a short PageWrite frame instead of
// failing with storage.ErrInvalidPageSize.
func TestRecovery_RedoStopsOnShortPageWrite(t *testing.T) {
	var walBuf []byte
	f := NewFrame(1, 1, 10, FrameTypePageWrite, 16)
	fb := make([]byte, f.TotalSize())
	if err := f.Encode(fb, make([]byte, 16)); err != nil {
		t.Fatalf("encode short page frame: %v", err)
	}
	walBuf = append(walBuf, fb...)

	cf := NewFrame(2, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	cb := make([]byte, cf.TotalSize())
	if err := cf.Encode(cb, nil); err != nil {
		t.Fatalf("encode commit mark: %v", err)
	}
	walBuf = append(walBuf, cb...)

	io := storage.NewMemIO()
	n, err := Replay(walBuf, io)
	if err != nil {
		t.Fatalf("Replay err = %v, want nil (clean stop on invalid frame)", err)
	}
	if n != 0 {
		t.Fatalf("replayed = %d, want 0", n)
	}
}
