package engine

// Contract tests for per-database metrics wiring.
//
// Semantics under test:
//   - Each Database owns an independent collector; Metrics reports this
//     database's operations only.
//   - The WAL writer is the single choke point for durable events: every
//     successful commit mark (autocommit or explicit) increments
//     tx_committed_total, every abort increments tx_aborted_total, and every
//     appended frame increments wal_frames_written_total.
//   - tx_active tracks open write transactions.
//   - A writer that cannot take the gate within the busy timeout is counted
//     in gate_busy_total.
//   - information_schema.telemetry renders the live registry — values change
//     between queries and always match Metrics.
//   - The flush admin statement writes every dirty page whose WAL frame is
//     durable and fsyncs the base file; pages the durability tripwire holds
//     back are refused, not fatal.

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/telemetry"
)

func metricValue(t *testing.T, metrics []telemetry.Metric, name string) int64 {
	t.Helper()
	for _, m := range metrics {
		if m.Name == name {
			return m.Value
		}
	}
	t.Fatalf("metric %q missing from %+v", name, metrics)
	return 0
}

func TestMetrics_PerDatabaseWiring(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "metrics.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// DDL and autocommit DML each write a durable commit mark.
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, "insert t [ { id: 1 } ]"); err != nil {
		t.Fatalf("insert: %v", err)
	}

	metrics := db.Metrics()
	if got := metricValue(t, metrics, "tx_committed_total"); got < 2 {
		t.Fatalf("tx_committed_total = %d after DDL + autocommit insert, want >= 2", got)
	}
	if got := metricValue(t, metrics, "wal_frames_written_total"); got < 1 {
		t.Fatalf("wal_frames_written_total = %d after insert, want >= 1", got)
	}

	// An explicit transaction increments the active gauge, and its rollback
	// counts as an abort.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, "insert t [ { id: 2 } ]"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if got := metricValue(t, db.Metrics(), "tx_active"); got != 1 {
		t.Fatalf("tx_active inside open transaction = %d, want 1", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := metricValue(t, db.Metrics(), "tx_aborted_total"); got != 1 {
		t.Fatalf("tx_aborted_total = %d after rollback, want 1", got)
	}
	if got := metricValue(t, db.Metrics(), "tx_active"); got != 0 {
		t.Fatalf("tx_active after rollback = %d, want 0", got)
	}
}

func TestMetrics_TelemetryTableIsLive(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	aborted := func() int64 {
		plan, err := db.Query(ctx,
			`from information_schema.telemetry | filter metric_name == "tx_aborted_total" | select { value }`)
		if err != nil {
			t.Fatalf("telemetry query: %v", err)
		}
		defer func() { _ = plan.Close() }()
		tup, err := plan.Next(ctx)
		if err != nil {
			t.Fatalf("telemetry row: %v", err)
		}
		v, ok := tup.Values[0].(int64)
		if !ok {
			t.Fatalf("telemetry value type %T, want int64", tup.Values[0])
		}
		if _, err := plan.Next(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("expected end of stream, got %v", err)
		}
		return v
	}

	if got := aborted(); got != 0 {
		t.Fatalf("tx_aborted_total via virtual table = %d, want 0", got)
	}

	// Rollback one transaction: the virtual table must reflect the new value
	// on the next query — it is rendered live, never cached.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := aborted(); got != 1 {
		t.Fatalf("tx_aborted_total via virtual table after rollback = %d, want 1 (table must not be cached)", got)
	}
}

func TestMetrics_GateBusyCounted(t *testing.T) {
	dir := t.TempDir()
	db, err := GetOrCreateWithOptions(filepath.Join(dir, "busy.db"), Options{BusyTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	txA, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	if _, err := db.BeginTx(ctx); !errors.Is(err, ErrDatabaseBusy) {
		t.Fatalf("second BeginTx = %v, want ErrDatabaseBusy", err)
	}
	if got := metricValue(t, db.Metrics(), "gate_busy_total"); got != 1 {
		t.Fatalf("gate_busy_total = %d after busy timeout, want 1", got)
	}
}

func TestMetrics_FlushAdminStatement(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "flush.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, "insert t [ { id: 1 } ]"); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// The autocommit insert leaves framed pages dirty in the pool with durable
	// WAL coverage: flush must write them and fsync.
	before := metricValue(t, db.Metrics(), "pages_flushed_total")
	if _, err := db.Exec(ctx, "flush"); err != nil {
		t.Fatalf("flush: %v", err)
	}
	after := metricValue(t, db.Metrics(), "pages_flushed_total")
	if after <= before {
		t.Fatalf("pages_flushed_total %d -> %d after flush, want an increase", before, after)
	}

	// Inside an open transaction the touched pages are not yet durable: flush
	// must skip them (counting refusals) instead of failing.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, "insert t [ { id: 2 } ]"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if _, err := db.Exec(ctx, "flush"); err != nil {
		t.Fatalf("flush during open transaction = %v, want nil (refusals are skipped)", err)
	}
	if got := metricValue(t, db.Metrics(), "flush_refusals_total"); got < 1 {
		t.Fatalf("flush_refusals_total = %d after flush during open tx, want >= 1", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}
