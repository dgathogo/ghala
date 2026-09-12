package page

import (
	"testing"
)

func BenchmarkIndexRecovery_Replay(b *testing.B) {
	// Build a WAL with 100 committed index inserts
	changes := make([]IndexChange, 100)
	total := 0
	for i := range 100 {
		key := make([]byte, 4)
		key[3] = byte(i)
		changes[i] = IndexChange{Op: IndexOpInsert, Key: key, RowID: NewRowID(ID(i), 0)}
		total += WALFrameHeaderSize + changes[i].EncodedSize()
	}
	total += WALFrameHeaderSize // commit mark

	buf := make([]byte, total)
	offset := 0
	for _, ic := range changes {
		payload := make([]byte, ic.EncodedSize())
		_ = ic.Encode(payload)
		frame := NewWALFrame(0, 1, InvalidPageIDMarker, FrameTypeIndexChange, len(payload))
		_ = frame.Encode(buf[offset:], payload)
		offset += frame.TotalSize()
	}
	commitFrame := NewWALFrame(0, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	_ = commitFrame.Encode(buf[offset:], nil)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		tree := NewBTreePage(PageTypeBTreeLeaf)
		b.StartTimer()

		_, err := ReplayIndexChanges(buf, tree)
		if err != nil {
			b.Fatal(err)
		}
	}
}
