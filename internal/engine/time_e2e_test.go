package engine

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract: a time-of-day column works end-to-end. The clock @ literal
// inserts as a time of day, filters match by clock time, the value
// round-trips across close/reopen, and ordering works.

func timeSeed(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table shifts { id = int primary_key, start = time }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, q := range []string{
		`insert shifts [ { id = 1, start = @06:00 } ]`,
		`insert shifts [ { id = 2, start = @12:00:00 } ]`,
		`insert shifts [ { id = 3, start = @18:00 } ]`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %q: %v", q, err)
		}
	}
}

func TestTimeOfDay_InsertAndFilter(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "time.zdb")
	timeSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from shifts | filter start == @12:00 | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("equality filter ids = %v, want [2]", got)
	}

	plan, err = db.Query(ctx, `from shifts | filter start < @12:00 | select { id }`)
	if err != nil {
		t.Fatalf("ordering query: %v", err)
	}
	got = collectIDs(t, plan)
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("ordering filter ids = %v, want [1]", got)
	}
}

func TestTimeOfDay_RoundTripsAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "time_roundtrip.zdb")
	timeSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	plan, err := db.Query(ctx, `from shifts | filter id == 2 | select { start }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := tup.Values[0].(encoding.TimeOfDay)
	if !ok {
		t.Fatalf("time value materialized as %T, want encoding.TimeOfDay", tup.Values[0])
	}
	if got.Nanos != 12*3600e9 {
		t.Errorf("round-tripped nanos = %d, want 12*3600e9", got.Nanos)
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestTimeOfDay_IndexedEquality(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "time_index.zdb")
	timeSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create index shifts_start on shifts { start }`); err != nil {
		t.Fatalf("create index on time column: %v", err)
	}
	plan, err := db.Query(ctx, `from shifts | filter start == @12:00 | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := collectIDs(t, plan)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("indexed equality ids = %v, want [2]", got)
	}
}
