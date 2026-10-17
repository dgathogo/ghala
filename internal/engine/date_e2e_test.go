package engine

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract: a date column works end-to-end. The date-only @ literal inserts
// as a calendar day, filters match by day, the value round-trips across
// close/reopen, ordering works, and a date literal compares against a
// timestamp column as its midnight-UTC instant.

func dateSeed(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table days { id = int primary_key, day = date }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, q := range []string{
		`insert days [ { id = 1, day = @2026-09-14 } ]`,
		`insert days [ { id = 2, day = @2026-09-15 } ]`,
		`insert days [ { id = 3, day = @2026-09-16 } ]`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %q: %v", q, err)
		}
	}
}

func TestDate_InsertAndFilter(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "date.zdb")
	dateSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from days | filter day == @2026-09-15 | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("equality filter ids = %v, want [2]", got)
	}

	plan, err = db.Query(ctx, `from days | filter day < @2026-09-16 | select { id }`)
	if err != nil {
		t.Fatalf("ordering query: %v", err)
	}
	got = collectIDs(t, plan)
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("ordering filter ids = %v, want [1 2]", got)
	}
}

func TestDate_RoundTripsAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "date_roundtrip.zdb")
	dateSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from days | filter id == 2 | select { day }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := tup.Values[0].(encoding.Date)
	if !ok {
		t.Fatalf("date value materialized as %T, want encoding.Date", tup.Values[0])
	}
	if got.Days != 20711 {
		t.Errorf("round-tripped day = %d, want 20711", got.Days)
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestDate_IndexedEquality(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "date_index.zdb")
	dateSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create index days_day on days { day }`); err != nil {
		t.Fatalf("create index on date column: %v", err)
	}
	plan, err := db.Query(ctx, `from days | filter day == @2026-09-15 | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("indexed equality ids = %v, want [2]", got)
	}
}

// A date literal compares against a timestamp column as its midnight-UTC
// instant: the common `filter at == @2026-09-15` pattern keeps working after
// the literal typing split.
func TestDate_LiteralAgainstTimestampColumn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "date_ts.zdb")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, q := range []string{
		`insert events [ { id = 1, at = @2026-09-15 } ]`,
		`insert events [ { id = 2, at = @2026-09-15T12:00:00Z } ]`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %q: %v", q, err)
		}
	}

	plan, err := db.Query(ctx, `from events | filter at == @2026-09-15 | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("date literal vs timestamp column ids = %v, want [1] (midnight only)", got)
	}
}
