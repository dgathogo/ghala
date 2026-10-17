package telemetry

import "testing"

func BenchmarkSnapshot(b *testing.B) {
	c := NewCollector()
	c.OnPoolHit()
	c.OnPageFlush()

	for b.Loop() {
		_ = c.Snapshot()
	}
}
