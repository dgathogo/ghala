package telemetry

// Contract tests for the engine metrics collector.
//
// Semantics under test:
//   - Metrics are declared once in a fixed registry. Snapshot derives its
//     output entirely from that registry, so metric names, kinds, and ordering
//     are stable and cannot drift from the counters they report.
//   - Counters are monotonic; tx_active is a gauge tracking balanced inc/dec.
//   - A nil Collector is a disabled collector: every recorder is a no-op and
//     Snapshot reports nothing. The nil collector replaces the former
//     notelem build tag as the zero-overhead mode.
//   - Recording is safe from concurrent goroutines; totals are exact.

import (
	"reflect"
	"sync"
	"testing"
)

// metricByName fetches one metric from a snapshot or fails the test.
func metricByName(t *testing.T, snap []Metric, name string) Metric {
	t.Helper()
	for _, m := range snap {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("metric %q not in snapshot %+v", name, snap)
	return Metric{}
}

func TestSnapshot_RegistryContract(t *testing.T) {
	c := NewCollector()

	c.OnPoolHit()
	c.OnPoolHit()
	c.OnPoolMiss()
	c.OnPageEvict()
	c.OnPageFlush()
	c.OnFlushRefusal()
	c.RecordWALFrameWritten()
	c.RecordWALFrameReplayed(3)
	c.RecordTxCommitted()
	c.RecordTxAborted()
	c.IncActiveTx()
	c.IncActiveTx()
	c.DecActiveTx()
	c.RecordGateBusy()
	c.RecordError()

	// The full registry in its declared order: names, kinds, and values must
	// all match exactly, so the virtual table and any Go consumer observe the
	// same stable contract.
	want := []Metric{
		{Name: "pool_hits_total", Value: 2, Kind: KindCounter},
		{Name: "pool_misses_total", Value: 1, Kind: KindCounter},
		{Name: "pages_evicted_total", Value: 1, Kind: KindCounter},
		{Name: "pages_flushed_total", Value: 1, Kind: KindCounter},
		{Name: "flush_refusals_total", Value: 1, Kind: KindCounter},
		{Name: "wal_frames_written_total", Value: 1, Kind: KindCounter},
		{Name: "wal_frames_replayed_total", Value: 3, Kind: KindCounter},
		{Name: "tx_committed_total", Value: 1, Kind: KindCounter},
		{Name: "tx_aborted_total", Value: 1, Kind: KindCounter},
		{Name: "tx_active", Value: 1, Kind: KindGauge},
		{Name: "gate_busy_total", Value: 1, Kind: KindCounter},
		{Name: "errors_total", Value: 1, Kind: KindCounter},
	}

	snap := c.Snapshot()
	if !reflect.DeepEqual(snap, want) {
		t.Fatalf("snapshot mismatch:\n got: %+v\nwant: %+v", snap, want)
	}
}

func TestSnapshot_EmptyCollectorReportsZeroes(t *testing.T) {
	c := NewCollector()

	snap := c.Snapshot()
	if len(snap) == 0 {
		t.Fatal("snapshot of a fresh collector is empty; the registry must always report every metric")
	}
	for _, m := range snap {
		if m.Value != 0 {
			t.Errorf("fresh collector metric %q = %d, want 0", m.Name, m.Value)
		}
		if m.Kind != KindCounter && m.Kind != KindGauge {
			t.Errorf("metric %q has unknown kind %q", m.Name, m.Kind)
		}
	}
}

func TestNilCollector_IsDisabled(t *testing.T) {
	var c *Collector

	// Every recorder must tolerate a nil receiver: a disabled collector is
	// expressed as a nil pointer, not a build tag.
	c.OnPoolHit()
	c.OnPoolMiss()
	c.OnPageEvict()
	c.OnPageFlush()
	c.OnFlushRefusal()
	c.RecordWALFrameWritten()
	c.RecordWALFrameReplayed(2)
	c.RecordTxCommitted()
	c.RecordTxAborted()
	c.IncActiveTx()
	c.DecActiveTx()
	c.RecordGateBusy()
	c.RecordError()

	if snap := c.Snapshot(); snap != nil {
		t.Fatalf("nil collector snapshot = %+v, want nil", snap)
	}
}

func TestCollector_ConcurrentRecordingIsExact(t *testing.T) {
	const goroutines = 8
	const iterations = 1000

	c := NewCollector()
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				c.OnPoolHit()
				c.RecordWALFrameWritten()
				c.RecordTxCommitted()
				c.IncActiveTx()
				c.DecActiveTx()
			}
		}()
	}
	wg.Wait()

	want := int64(goroutines * iterations)
	snap := c.Snapshot()
	for _, name := range []string{"pool_hits_total", "wal_frames_written_total", "tx_committed_total"} {
		if got := metricByName(t, snap, name).Value; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if got := metricByName(t, snap, "tx_active").Value; got != 0 {
		t.Errorf("tx_active = %d after balanced inc/dec, want 0", got)
	}
}

func TestRecordWALFrameReplayed_ZeroAndNegativeAreNoOp(t *testing.T) {
	c := NewCollector()

	c.RecordWALFrameReplayed(0)
	c.RecordWALFrameReplayed(-5)

	if got := metricByName(t, c.Snapshot(), "wal_frames_replayed_total").Value; got != 0 {
		t.Errorf("wal_frames_replayed_total = %d after zero/negative counts, want 0", got)
	}
}
