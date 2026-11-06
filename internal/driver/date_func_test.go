package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: the date.* scalar functions execute end-to-end through the driver.

func TestDriver_DateFunctions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "datefunc.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert events [
		{ id: 1, at: @2026-01-01T00:00:00Z },
		{ id: 2, at: @2026-03-15T13:45:30Z }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// date.to_text formats a timestamp.
	var text string
	if err := db.QueryRow(
		`from events | filter id == 2 | select { s = date.to_text "%Y-%m-%d" at }`,
	).Scan(&text); err != nil {
		t.Fatalf("to_text: %v", err)
	}
	if text != "2026-03-15" {
		t.Fatalf("to_text = %q, want 2026-03-15", text)
	}

	// date.diff measures between two timestamps.
	var days int64
	if err := db.QueryRow(`
from events
filter id == 1
derive { d = date.diff day at @2026-03-15T00:00:00Z }
select { d }
`).Scan(&days); err != nil {
		t.Fatalf("diff: %v", err)
	}
	if days != 73 {
		t.Fatalf("diff = %d, want 73", days)
	}

	// date.trunc truncates to the month.
	var truncated string
	if err := db.QueryRow(`
from events
filter id == 2
derive { m = date.trunc "month" at }
select { s = date.to_text "%Y-%m-%d" m }
`).Scan(&truncated); err != nil {
		t.Fatalf("trunc: %v", err)
	}
	if truncated != "2026-03-01" {
		t.Fatalf("trunc = %q, want 2026-03-01", truncated)
	}
}
