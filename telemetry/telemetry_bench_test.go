//go:build !notelem

package telemetry

import "testing"

func BenchmarkRecordPageRead(b *testing.B) {
	col := NewCollector()
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		col.RecordPageRead()
	}
}

func BenchmarkSnapshot(b *testing.B) {
	col := NewCollector()
	col.RecordPageRead()
	col.RecordPageWrite()
	col.RecordWALFrameWritten()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_ = col.Snapshot()
	}
}
