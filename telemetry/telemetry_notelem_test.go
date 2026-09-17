//go:build notelem

package telemetry

import "testing"

func TestTelemetryNoTelemStubs(t *testing.T) {
	col := NewCollector()

	col.RecordPageRead()
	col.RecordPageWrite()
	col.RecordWALFrameWritten()
	col.RecordTxCommitted()
	col.IncActiveTx()
	col.DecActiveTx()
	col.RecordError()
	col.Reset()

	snap := col.Snapshot()
	if snap.PagesReadTotal != 0 || snap.PagesWrittenTotal != 0 {
		t.Errorf("expected zero snapshot under notelem, got %+v", snap)
	}
}
