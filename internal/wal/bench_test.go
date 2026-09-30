package wal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func BenchmarkWALFrame_Encode(b *testing.B) {
	payload := make([]byte, 512)
	frame := NewFrame(1, 1, 1, FrameTypePageWrite, len(payload))
	buf := make([]byte, frame.TotalSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := frame.Encode(buf, payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALFrame_Decode(b *testing.B) {
	payload := make([]byte, 512)
	frame := NewFrame(1, 1, 1, FrameTypePageWrite, len(payload))
	buf := make([]byte, frame.TotalSize())
	_ = frame.Encode(buf, payload)

	var decoded Frame
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALFrame_EncodeCommitMark(b *testing.B) {
	frame := NewFrame(1, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	buf := make([]byte, frame.TotalSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := frame.Encode(buf, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALWriter_AppendFrame(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	payload := make([]byte, 512)
	frame := NewFrame(0, 1, 1, FrameTypePageWrite, len(payload))

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if _, err := w.AppendFrame(frame, payload); err != nil {
			b.Fatal(err)
		}
		// Bound the WAL file: appending ~530 B per iteration would otherwise
		// write roughly a gigabyte over a full run.
		i++
		if i%100_000 == 0 {
			b.StopTimer()
			if err := w.Truncate(0); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
}

func BenchmarkWALWriter_Commit(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := w.Commit(1); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALRecovery_Analyze(b *testing.B) {
	// Build a WAL buffer with 100 frames (50 page writes + 50 commits)
	buf := make([]byte, 100*WALFrameHeaderSize)
	offset := 0
	for i := range 100 {
		var frame *Frame
		if i%2 == 0 {
			frame = NewFrame(uint32(i+1), 1, 1, FrameTypePageWrite, 0)
		} else {
			frame = NewFrame(uint32(i+1), 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
		}
		_ = frame.Encode(buf[offset:], nil)
		offset += WALFrameHeaderSize
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = AnalyzeWAL(buf)
	}
}

func BenchmarkWALRecovery_ShouldReplay(b *testing.B) {
	frame := NewFrame(100, 10, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = rec.ShouldReplay(frame, 50)
	}
}

// BenchmarkCheckpointer_ShouldCheckpoint measures the frame-delta check that
// gates a passive checkpoint (WAL LSN minus the last checkpoint LSN against the
// threshold), without running the checkpoint itself.
func BenchmarkCheckpointer_ShouldCheckpoint(b *testing.B) {
	cp, w, _, _, _ := newBenchCheckpointer(b)

	for range 10 {
		_, _ = w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = cp.ShouldCheckpoint()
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
