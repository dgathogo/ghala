package engine

import (
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
)

// Contract: a timestamp column works end-to-end. The @ literal inserts as the
// named instant, filtered queries match by instant (not by string form), the
// value round-trips across close/reopen, and ordering comparisons work.

func timestampSeed(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, q := range []string{
		`insert events [ { id = 1, at = @2026-09-15 } ]`,
		`insert events [ { id = 2, at = @2026-09-15T12:00:00Z } ]`,
		`insert events [ { id = 3, at = @2026-09-16 } ]`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %q: %v", q, err)
		}
	}
}

func TestTimestamp_InsertAndFilter(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ts.zdb")
	timestampSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from events | filter at == @2026-09-15T12:00:00Z | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("equality filter ids = %v, want [2]", got)
	}

	// Date-only literal means midnight UTC: matches only the row inserted
	// with the same date-only literal.
	plan, err = db.Query(ctx, `from events | filter at == @2026-09-15 | select { id }`)
	if err != nil {
		t.Fatalf("date-only query: %v", err)
	}
	got = collectIDs(t, plan)
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("date-only filter ids = %v, want [1]", got)
	}

	// Ordering: everything strictly before the 16th.
	plan, err = db.Query(ctx, `from events | filter at < @2026-09-16 | select { id }`)
	if err != nil {
		t.Fatalf("ordering query: %v", err)
	}
	got = collectIDs(t, plan)
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("ordering filter ids = %v, want [1 2]", got)
	}
}

// The stored value survives close/reopen as the same instant.
func TestTimestamp_RoundTripsAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ts_roundtrip.zdb")
	timestampSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from events | filter id == 2 | select { at }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	// The exec-layer tuple carries the storage value; the driver surface
	// (engine Rows) materializes it as time.Time.
	got, ok := tup.Values[0].(encoding.TimestampTZ)
	if !ok {
		t.Fatalf("timestamp value materialized as %T, want encoding.TimestampTZ", tup.Values[0])
	}
	want := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	if got.Nanos != want.Nanos || got.OffsetMinutes != want.OffsetMinutes {
		t.Errorf("round-tripped instant = %+v, want %+v", got, want)
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A zoneless instant literal is rejected loudly at compile time: the stored
// instant must never depend on the server's zone.
func TestTimestamp_ZonelessLiteralRejected(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, q := range []string{
		`insert events [ { id = 1, at = @2026-09-15T12:00:00 } ]`,
		`from events | filter at == @2026-09-15T12:00:00`,
	} {
		if _, err := db.Exec(ctx, q); err == nil {
			t.Errorf("zoneless instant accepted: %q", q)
		}
	}
}

// A timestamp column can carry a secondary index; equality filters use it and
// stay correct.
func TestTimestamp_IndexedEquality(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ts_index.zdb")
	timestampSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create index events_at on events { at }`); err != nil {
		t.Fatalf("create index on timestamp column: %v", err)
	}
	plan, err := db.Query(ctx, `from events | filter at == @2026-09-15T12:00:00Z | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("indexed equality ids = %v, want [2]", got)
	}
}

func collectIDs(t *testing.T, plan exec.Operator) []int64 {
	t.Helper()
	defer func() { _ = plan.Close() }()
	var got []int64
	for {
		tup, err := plan.Next(t.Context())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if id, ok := tup.Values[0].(int64); ok {
			got = append(got, id)
		}
	}
	return got
}
