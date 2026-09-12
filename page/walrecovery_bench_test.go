package page

import (
	"testing"
)

func BenchmarkWALRecovery_Analyze(b *testing.B) {
	// Build a WAL buffer with 100 frames (50 page writes + 50 commits)
	buf := make([]byte, 100*WALFrameHeaderSize)
	offset := 0
	for i := range 100 {
		var frame *WALFrame
		if i%2 == 0 {
			frame = NewWALFrame(uint32(i+1), 1, 1, FrameTypePageWrite, 0)
		} else {
			frame = NewWALFrame(uint32(i+1), 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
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
	frame := NewWALFrame(100, 10, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = rec.ShouldReplay(frame, 50)
	}
}
