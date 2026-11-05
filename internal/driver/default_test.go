package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// Contract: a column default fills an omitted column on insert. `date.now`
// defaults to the current instant; a literal default stores the constant. An
// explicit value overrides the default, and the default survives a reopen.

func TestDriver_ColumnDefaults(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "defaults.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if _, err := db.Exec(`create table favorites {
		stationuuid = text primary_key,
		added_at = timestamp default date.now,
		reason = text default '',
		count = int default 0
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}

	before := time.Now().Add(-time.Second)
	if _, err := db.Exec(`insert favorites [ { stationuuid = "s1" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	var (
		addedAt time.Time
		reason  string
		count   int64
	)
	if err := db.QueryRow(
		`from favorites | filter stationuuid == "s1" | select { added_at, reason, count }`,
	).Scan(&addedAt, &reason, &count); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if addedAt.Before(before) || addedAt.After(time.Now().Add(time.Second)) {
		t.Errorf("added_at = %v, want near now", addedAt)
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}
	if count != 0 {
		t.Errorf("count = %d, want 0", count)
	}

	// An explicit value overrides the default.
	if _, err := db.Exec(
		`insert favorites [ { stationuuid = "s2", reason = "blocked", count = 7 } ]`,
	); err != nil {
		t.Fatalf("insert explicit: %v", err)
	}
	if err := db.QueryRow(
		`from favorites | filter stationuuid == "s2" | select { reason, count }`,
	).Scan(&reason, &count); err != nil {
		t.Fatalf("scan explicit: %v", err)
	}
	if reason != "blocked" || count != 7 {
		t.Errorf("explicit row = {%q, %d}, want {blocked, 7}", reason, count)
	}

	// The default survives a reopen.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db, err = sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`insert favorites [ { stationuuid = "s3" } ]`); err != nil {
		t.Fatalf("insert after reopen: %v", err)
	}
	if err := db.QueryRow(
		`from favorites | filter stationuuid == "s3" | select { reason, count }`,
	).Scan(&reason, &count); err != nil {
		t.Fatalf("scan after reopen: %v", err)
	}
	if reason != "" || count != 0 {
		t.Errorf("after reopen = {%q, %d}, want {\"\", 0}", reason, count)
	}
}
