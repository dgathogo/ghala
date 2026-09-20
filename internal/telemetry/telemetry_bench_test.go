//go:build !notelem

package telemetry

import "testing"

func BenchmarkRecordPageRead(b *testing.B) {
	col := NewCollector()
	b.ReportAllocs()

	for b.Loop() {
		col.RecordPageRead()
	}
}

func BenchmarkSnapshot(b *testing.B) {
	col := NewCollector()
	col.RecordPageRead()
	col.RecordPageWrite()
	col.RecordWALFrameWritten()

	b.ReportAllocs()

	for b.Loop() {
		_ = col.Snapshot()
	}
}
