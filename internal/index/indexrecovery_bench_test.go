package index

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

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
