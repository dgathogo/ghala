package telemetry

import (
	"math"
	"reflect"
	"sync"
	"testing"
)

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
	c.RecordWALFrameWritten()
	c.RecordWALFrameReplayed(3)
	c.RecordTxCommitted()
	c.RecordTxAborted()
	c.IncActiveTx()
	c.IncActiveTx()
	c.DecActiveTx()
	c.RecordGroupCommitBatch()
	c.RecordUpdateCallCommitted()
	c.RecordSavepointRollback()
	c.RecordGateBusy()
	c.RecordQuery()
	c.RecordQueryError()
	c.RecordError()

	// The full registry in its declared order: names, kinds, and values must
	// all match exactly, so the virtual table and any Go consumer observe the
	// same stable contract.
	want := []Metric{
		{Name: "pool_hits_total", Value: 2, Kind: KindCounter},
		{Name: "pool_misses_total", Value: 1, Kind: KindCounter},
		{Name: "pages_evicted_total", Value: 1, Kind: KindCounter},
		{Name: "pages_flushed_total", Value: 1, Kind: KindCounter},
		{Name: "wal_frames_written_total", Value: 1, Kind: KindCounter},
		{Name: "wal_frames_replayed_total", Value: 3, Kind: KindCounter},
		{Name: "tx_committed_total", Value: 1, Kind: KindCounter},
		{Name: "tx_aborted_total", Value: 1, Kind: KindCounter},
		{Name: "tx_active", Value: 1, Kind: KindGauge},
		{Name: "tx_group_commit_batches_total", Value: 1, Kind: KindCounter},
		{Name: "tx_update_calls_committed_total", Value: 1, Kind: KindCounter},
		{Name: "tx_savepoint_rollbacks_total", Value: 1, Kind: KindCounter},
		{Name: "gate_busy_total", Value: 1, Kind: KindCounter},
		{Name: "queries_total", Value: 1, Kind: KindCounter},
		{Name: "query_errors_total", Value: 1, Kind: KindCounter},
		{Name: "errors_total", Value: 1, Kind: KindCounter},
	}

	snap := c.Snapshot()
	if !reflect.DeepEqual(snap, want) {
		t.Fatalf("snapshot mismatch:\n got: %+v\nwant: %+v", snap, want)
	}
	if ClampUint64ToInt64(math.MaxUint64) != math.MaxInt64 {
		t.Fatalf(
			"ClampUint64ToInt64(MaxUint64) = %d, want %d",
			ClampUint64ToInt64(math.MaxUint64),
			int64(math.MaxInt64),
		)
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
	c.RecordWALFrameWritten()
	c.RecordWALFrameReplayed(2)
	c.RecordTxCommitted()
	c.RecordTxAborted()
	c.IncActiveTx()
	c.DecActiveTx()
	c.RecordGroupCommitBatch()
	c.RecordUpdateCallCommitted()
	c.RecordSavepointRollback()
	c.RecordGateBusy()
	c.RecordQuery()
	c.RecordQueryError()
	c.RecordError()

	if snap := c.Snapshot(); snap != nil {
		t.Fatalf("nil collector snapshot = %+v, want nil", snap)
	}
	if c.TxCommitted() != 0 || c.TxAborted() != 0 || c.TxActive() != 0 ||
		c.TxGroupCommitBatches() != 0 || c.TxUpdateCallsCommitted() != 0 || c.TxSavepointRollbacks() != 0 ||
		c.GateBusy() != 0 || c.Queries() != 0 || c.QueryErrors() != 0 || c.Errors() != 0 {
		t.Fatal("nil collector getters must all return 0")
	}
}

func TestCollector_ConcurrentRecordingIsExact(t *testing.T) {
	const goroutines = 8
	const iterations = 1000

	c := NewCollector()
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range iterations {
				c.OnPoolHit()
				c.RecordWALFrameWritten()
				c.RecordTxCommitted()
				c.IncActiveTx()
				c.DecActiveTx()
			}
		})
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
