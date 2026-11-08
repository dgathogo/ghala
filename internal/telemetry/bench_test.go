package telemetry

import "testing"

func BenchmarkSnapshot(b *testing.B) {
	c := NewCollector()
	c.OnPoolHit()
	c.OnPageFlush()

	b.ReportAllocs()
	for b.Loop() {
		_ = c.Snapshot()
	}
}
