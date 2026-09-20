package wal

import (
	"os"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func BenchmarkCheckpointer_FrameDelta(b *testing.B) {
	_, w, _, _, _ := newBenchCheckpointer(b)

	for range 10 {
		_, _ = w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if w.LSN() == 0 {
			b.Fatal("unexpected zero LSN")
		}
	}
}

func BenchmarkCheckpointer_MaybeCheckpointBelowThreshold(b *testing.B) {
	cp, w, _, _, _ := newBenchCheckpointer(b)

	// Keep the delta below the threshold: 500 frames, checkpoint LSN 0
	for range PassiveFlushThreshold / 2 {
		_, _ = w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ran, err := cp.MaybeCheckpoint(false)
		if err != nil || ran {
			b.Fatalf("ran=%v err=%v", ran, err)
		}
	}
}

func BenchmarkCheckpointer_FullCheckpoint(b *testing.B) {
	cp, _, _, dirty, _ := newBenchCheckpointer(b)

	img := make([]byte, page.PageSize)
	img[0] = 0xEE

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		// Each iteration needs a fresh dirty page (checkpoint clears the set)
		dirty.Mark(page.ID(200)+page.ID(i%64), img)
		b.StartTimer()

		ran, err := cp.MaybeCheckpoint(true)
		if err != nil || !ran {
			b.Fatalf("ran=%v err=%v", ran, err)
		}
	}
}

// newBenchCheckpointer wires a Checkpointer with on-disk files in the bench temp dir.
func newBenchCheckpointer(b *testing.B) (*Checkpointer, *Writer, storage.IO, *mapDirtySource, *storage.Header0) {
	b.Helper()

	dir := b.TempDir()
	w, err := OpenWriter(dir + "/bench.wal")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = w.Close() })

	fm, err := storage.OpenFileManager(dir+"/bench.db", os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fm.Close() })

	header := storage.NewDefaultHeader0()
	buf0 := make([]byte, page.PageSize)
	if err := header.Encode(buf0); err != nil {
		b.Fatal(err)
	}
	if err := fm.WritePage(0, buf0); err != nil {
		b.Fatal(err)
	}

	dirty := newMapDirtySource()
	cp, err := NewCheckpointer(w, fm, dirty, &header)
	if err != nil {
		b.Fatal(err)
	}
	return cp, w, fm, dirty, &header
}
