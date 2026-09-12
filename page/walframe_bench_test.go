package page

import (
	"testing"
)

func BenchmarkWALFrame_Encode(b *testing.B) {
	payload := make([]byte, 512)
	frame := NewWALFrame(1, 1, 1, FrameTypePageWrite, len(payload))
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
	frame := NewWALFrame(1, 1, 1, FrameTypePageWrite, len(payload))
	buf := make([]byte, frame.TotalSize())
	_ = frame.Encode(buf, payload)

	var decoded WALFrame
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALFrame_EncodeCommitMark(b *testing.B) {
	frame := NewWALFrame(1, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	buf := make([]byte, frame.TotalSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := frame.Encode(buf, nil); err != nil {
			b.Fatal(err)
		}
	}
}
