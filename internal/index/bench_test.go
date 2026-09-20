package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkFlushTrigger_FlushIndexes(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		ft := NewFlushTrigger(q, tree)
		// Rebuild committed queue with 100 inserts
		for i := range 100 {
			key := make([]byte, 4)
			key[3] = byte(i)
			_ = q.EnqueueInsert(key, page.NewRowID(page.ID(i), 0))
		}
		_ = q.Commit(1)
		b.StartTimer()

		if err := ft.FlushIndexes(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexChange_Encode(b *testing.B) {
	ic := Change{Op: IndexOpInsert, Key: []byte("user:benchmark-key"), RowID: page.NewRowID(1, 0)}
	buf := make([]byte, ic.EncodedSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ic.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeferredQueue_Enqueue(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench_enqueue.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)
	key := []byte("user:benchmark-key")
	rowID := page.NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := q.EnqueueInsert(key, rowID); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeferredQueue_Enqueue100Batch(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench_batch.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	var q *DeferredIndexQueue
	key := []byte("user:benchmark-key")
	rowID := page.NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		q = NewDeferredIndexQueue(w)
		b.StartTimer()

		for range 100 {
			if err := q.EnqueueInsert(key, rowID); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkIndexRecovery_Replay(b *testing.B) {
	// Build a WAL with 100 committed index inserts
	changes := make([]Change, 100)
	total := 0
	for i := range 100 {
		key := make([]byte, 4)
		key[3] = byte(i)
		changes[i] = Change{Op: IndexOpInsert, Key: key, RowID: page.NewRowID(page.ID(i), 0)}
		total += wal.WALFrameHeaderSize + changes[i].EncodedSize()
	}
	total += wal.WALFrameHeaderSize // commit mark

	buf := make([]byte, total)
	offset := 0
	for _, ic := range changes {
		payload := make([]byte, ic.EncodedSize())
		_ = ic.Encode(payload)
		frame := wal.NewFrame(0, 1, wal.InvalidPageIDMarker, wal.FrameTypeIndexChange, len(payload))
		_ = frame.Encode(buf[offset:], payload)
		offset += frame.TotalSize()
	}
	commitFrame := wal.NewFrame(0, 1, wal.InvalidPageIDMarker, wal.FrameTypeCommitMark, 0)
	_ = commitFrame.Encode(buf[offset:], nil)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		b.StartTimer()

		_, err := ReplayIndexChanges(buf, tree)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadYourWrites_Lookup(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)
	key := []byte("user:benchmark-key")
	_ = q.EnqueueInsert(key, page.NewRowID(1, 0))
	_ = q.Commit(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = q.Lookup(key, 0, false)
	}
}

func BenchmarkUniqueConstraint_CheckInsert(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)
	uc := NewUniqueConstraint(q)
	key := []byte("user:benchmark-key")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := uc.CheckInsert(key, false, 0, false); err != nil {
			b.Fatal(err)
		}
	}
}
