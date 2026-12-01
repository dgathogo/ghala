package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// Contract: time.Time works as a query parameter (bound as an instant) and
// timestamp columns scan into *time.Time. A string parameter naming an
// instant is accepted too.

// TestDriver_DateNow checks that date.now evaluates to the current instant in
// an insert, a derive, and an update.
func TestDriver_DateNow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "date_now.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	before := time.Now().Add(-time.Second)
	if _, err := db.Exec(`insert events [ { id = 1, at = date.now } ]`); err != nil {
		t.Fatalf("insert with date.now: %v", err)
	}

	var got time.Time
	if err := db.QueryRow(`from events | filter id == 1 | select { at }`).Scan(&got); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Errorf("inserted at = %v, want near now", got)
	}

	// date.now in a derive.
	var derived time.Time
	if err := db.QueryRow(
		`from events | filter id == 1 | derive { now = date.now } | select { now }`,
	).Scan(&derived); err != nil {
		t.Fatalf("derive date.now: %v", err)
	}
	if derived.Before(before) {
		t.Errorf("derived now = %v, want near now", derived)
	}

	// date.now in an update.
	if _, err := db.Exec(`from events | filter id == 1 | update { at = date.now }`); err != nil {
		t.Fatalf("update with date.now: %v", err)
	}
}

func TestDriver_TimeParamAndScan(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "time_param.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	at := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`insert events [ { id = $1, at = $2 } ]`, int64(1), at); err != nil {
		t.Fatalf("insert with time.Time param: %v", err)
	}

	var got time.Time
	if err := db.QueryRow(`from events | filter id == 1 | select { at }`).Scan(&got); err != nil {
		t.Fatalf("scan into time.Time: %v", err)
	}
	if !got.Equal(at) {
		t.Errorf("scanned instant = %v, want %v", got, at)
	}

	// Filter by a time.Time parameter: equality by instant.
	var id int64
	if err := db.QueryRow(
		`from events | filter at == $1 | select { id }`, at,
	).Scan(&id); err != nil {
		t.Fatalf("filter by time.Time param: %v", err)
	}
	if id != 1 {
		t.Errorf("filtered id = %d, want 1", id)
	}

	// A string parameter naming an instant filters by the same instant.
	if err := db.QueryRow(
		`from events | filter at == $1 | select { id }`, "2026-09-15T12:00:00Z",
	).Scan(&id); err != nil {
		t.Fatalf("filter by string param: %v", err)
	}
	if id != 1 {
		t.Errorf("string-param filtered id = %d, want 1", id)
	}
}
