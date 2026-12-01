package engine

import (
	"errors"
	"io"
	"path/filepath"
	"testing"
)

// Contract: enums with non-contiguous declared values survive the full stack
// across a close/reopen cycle. Rows store the member's declared 16-bit value;
// labels, index maintenance, and filtered queries keep working after recovery
// rebuilds column metadata from the catalog — the members, not their ordinal
// positions, must round-trip.

func seedNonContiguousEnum(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	ctx := t.Context()
	if _, err := db.Exec(
		ctx,
		`create enum tier { bronze = 3, silver = -2, gold = 300 }`,
	); err != nil {
		t.Fatalf("create enum: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, level = tier }`,
	); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `create index users_level on users { level }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	for _, e := range []string{`insert users [ { id = 1, level = "silver" } ]`, `insert users [ { id = 2, level = "gold" } ]`} {
		if _, err := db.Exec(ctx, e); err != nil {
			t.Fatalf("insert %q: %v", e, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}
}

func TestNonContiguousEnumSurvivesReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "enum_values.ghala")
	seedNonContiguousEnum(t, dbPath)

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = db2.Close() }()
	ctx := t.Context()

	// Pending rows: labels resolve through the recovered catalog members.
	plan, err := db2.Query(ctx, `from users | filter level == "silver" | select { id, level }`)
	if err != nil {
		t.Fatalf("filtered query: %v", err)
	}
	var got []int64
	for {
		tup, err := plan.Next(ctx)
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
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("filtered row ids = %v, want [1] (silver only)", got)
	}

	// The recovered member list carries the declared values, not ordinals.
	et, ok := db2.cat.GetEnumTypeByName("tier")
	if !ok {
		t.Fatal("enum missing after reopen")
	}
	want := []struct {
		name  string
		value int16
	}{{"bronze", 3}, {"silver", -2}, {"gold", 300}}
	for i, w := range want {
		if et.Members[i].Name != w.name || et.Members[i].Value != w.value {
			t.Fatalf("member %d = %+v, want {%s %d}", i, et.Members[i], w.name, w.value)
		}
	}
}
