package telemetry

import (
	"math"
	"sync"
	"testing"
)

func TestCollector_Contract(t *testing.T) {
	c := NewCollector()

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

	if c.TxCommitted() != 1 || c.TxAborted() != 1 || c.TxActive() != 1 ||
		c.TxGroupCommitBatches() != 1 || c.TxUpdateCallsCommitted() != 1 ||
		c.TxSavepointRollbacks() != 1 || c.GateBusy() != 1 ||
		c.Queries() != 1 || c.QueryErrors() != 1 {
		t.Fatalf("counter mismatch: %+v", c)
	}
	if ClampUint64ToInt64(math.MaxUint64) != math.MaxInt64 {
		t.Fatalf(
			"ClampUint64ToInt64(MaxUint64) = %d, want %d",
			ClampUint64ToInt64(math.MaxUint64),
			int64(math.MaxInt64),
		)
	}
}

func TestNilCollector_IsDisabled(t *testing.T) {
	var c *Collector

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

	if c.TxCommitted() != 0 || c.TxAborted() != 0 || c.TxActive() != 0 ||
		c.TxGroupCommitBatches() != 0 || c.TxUpdateCallsCommitted() != 0 || c.TxSavepointRollbacks() != 0 ||
		c.GateBusy() != 0 || c.Queries() != 0 || c.QueryErrors() != 0 {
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
				c.RecordTxCommitted()
				c.RecordQuery()
				c.IncActiveTx()
				c.DecActiveTx()
			}
		})
	}
	wg.Wait()

	want := uint64(goroutines * iterations)
	if got := c.TxCommitted(); got != want {
		t.Errorf("TxCommitted = %d, want %d", got, want)
	}
	if got := c.Queries(); got != want {
		t.Errorf("Queries = %d, want %d", got, want)
	}
	if got := c.TxActive(); got != 0 {
		t.Errorf("TxActive = %d after balanced inc/dec, want 0", got)
	}
}
