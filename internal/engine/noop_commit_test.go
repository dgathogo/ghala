package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// TestNoOpUpsertWritesNoWALFrame pins the no-op commit skip: an idempotent
// upsert (the row encodes identically) frames no page, so the commit writes no
// WAL frame and applies no barrier. A genuine change still writes frames.
func TestNoOpUpsertWritesNoWALFrame(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "noop.ghala")
	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table settings { key = text primary_key, value = text not_null }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `insert settings [ { key = "theme", value = "dark" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	before := db.walWriter.LSN()
	if _, err := db.Exec(
		ctx,
		`insert settings [ { key = "theme", value = "dark" } ] on conflict key do update { value = excluded.value }`,
	); err != nil {
		t.Fatalf("idempotent upsert: %v", err)
	}
	if after := db.walWriter.LSN(); after != before {
		t.Errorf("idempotent upsert wrote %d WAL frames, want 0", after-before)
	}

	if _, err := db.Exec(
		ctx,
		`insert settings [ { key = "theme", value = "light" } ] on conflict key do update { value = excluded.value }`,
	); err != nil {
		t.Fatalf("changing upsert: %v", err)
	}
	if after := db.walWriter.LSN(); after == before {
		t.Error("changing upsert wrote no WAL frame, want at least one")
	}
}

// TestNoOpUpsertPreservesValue verifies the skipped no-op leaves the stored
// value intact and readable.
func TestNoOpUpsertPreservesValue(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "noop_read.ghala")
	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table settings { key = text primary_key, value = text not_null }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `insert settings [ { key = "theme", value = "dark" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert settings [ { key = "theme", value = "dark" } ] on conflict key do update { value = excluded.value }`,
	); err != nil {
		t.Fatalf("idempotent upsert: %v", err)
	}

	plan, err := db.Query(ctx, `from settings | filter key == "theme" | select { value }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if v := tup.Values[0].(string); v != "dark" {
		t.Errorf("value = %q, want %q", v, "dark")
	}
}
