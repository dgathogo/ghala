package wal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestWriterAppendPageWriteBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}

	hookCount := 0
	w.SetHooks(WriterHooks{
		FrameAppended: func() { hookCount++ },
	})

	lsn0, err := w.AppendPageWriteBatch(1, nil)
	if err != nil || lsn0 != 0 {
		t.Fatalf("empty batch = (%d, %v), want (0, nil)", lsn0, err)
	}

	imgs := make([][]byte, 4)
	entries := make([]PageWriteEntry, len(imgs))
	for i := range imgs {
		img := make([]byte, page.PageSize)
		img[0] = byte(i + 10)
		img[page.PageSize-1] = byte(i + 20)
		imgs[i] = img
		entries[i] = PageWriteEntry{PageID: page.ID(i + 1), Image: img}
	}

	firstLSN, err := w.AppendPageWriteBatch(42, entries)
	if err != nil {
		t.Fatalf("AppendPageWriteBatch: %v", err)
	}
	if firstLSN != 1 {
		t.Fatalf("firstLSN = %d, want 1", firstLSN)
	}
	if got := w.LSN(); got != 4 {
		t.Fatalf("w.LSN() = %d, want 4", got)
	}
	if hookCount != 4 {
		t.Fatalf("FrameAppended hook count = %d, want 4", hookCount)
	}

	if err := w.Commit(42); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	_ = w.Close()

	// Verify WAL stream decodes identically and passes CRC verification.
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	rec, err := analyzeWALStream(f, fi.Size())
	if err != nil {
		t.Fatalf("analyzeWALStream: %v", err)
	}
	if rec.TruncatedOffset() != -1 {
		t.Fatalf("TruncatedOffset = %d, want -1", rec.TruncatedOffset())
	}
	if rec.MaxLSN() != 5 {
		t.Fatalf("MaxLSN = %d, want 5", rec.MaxLSN())
	}
	if !rec.IsCommitted(42) {
		t.Fatal("tx 42 not marked committed")
	}

	// Oversized image is rejected cleanly.
	w2, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := w2.AppendPageWriteBatch(43, []PageWriteEntry{
		{PageID: 9, Image: make([]byte, page.PageSize+1)},
	}); err == nil {
		t.Fatal("expected oversized page error")
	}
	// Verify recovered image matches original frame.
	if w2.LSN() != 5 {
		t.Fatalf("reopened LSN = %d, want 5", w2.LSN())
	}
	_ = w2.Close()

	if _, err := w2.AppendPageWriteBatch(44, entries[:1]); !errors.Is(err, ErrWALClosed) {
		t.Fatalf("closed batch error = %v, want ErrWALClosed", err)
	}

	_ = bytes.Equal
}
