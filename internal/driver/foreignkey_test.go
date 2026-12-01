package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// End-to-end foreign-key test mirroring Skiza's playlists/playlist_items shape:
// a child row references a parent with ON DELETE CASCADE, and deleting the
// parent removes its children. The constraint must survive a reopen, which
// exercises catalog persistence and recovery.

func TestForeignKeyCascadeEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fk.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	if _, err := db.Exec(`
create table playlists {
  id = int primary_key,
  name = text not_null,
  created_at = timestamp default date.now
}
create table playlist_items {
  id = int primary_key,
  playlist_id = int not_null references playlists(id) on delete cascade,
  stationuuid = text not_null,
  position = int not_null
}
`); err != nil {
		t.Fatalf("exec DDL: %v", err)
	}

	if _, err := db.Exec(`insert playlists [ { id: 1, name: "Focus" }, { id: 2, name: "Chill" } ]`); err != nil {
		t.Fatalf("insert playlists: %v", err)
	}
	if _, err := db.Exec(`insert playlist_items [
		{ id: 10, playlist_id: 1, stationuuid: "a", position: 0 },
		{ id: 11, playlist_id: 1, stationuuid: "b", position: 1 },
		{ id: 12, playlist_id: 2, stationuuid: "c", position: 0 }
	]`); err != nil {
		t.Fatalf("insert playlist_items: %v", err)
	}

	// Reopen: the constraint must be reloaded from the catalog.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db, err = sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`from playlists | filter id == 1 | delete`); err != nil {
		t.Fatalf("delete playlist: %v", err)
	}

	rows, err := db.Query(`from playlist_items | sort { id } | select { id }`)
	if err != nil {
		t.Fatalf("query items: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(ids) != 1 || ids[0] != 12 {
		t.Errorf("remaining playlist_items ids = %v, want [12]", ids)
	}
}

func TestForeignKeyRestrictEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fk_restrict.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
create table playlists { id = int primary_key }
create table playlist_items {
  id = int primary_key,
  playlist_id = int not_null references playlists(id) on delete restrict
}
`); err != nil {
		t.Fatalf("exec DDL: %v", err)
	}
	if _, err := db.Exec(`insert playlists [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert playlists: %v", err)
	}
	if _, err := db.Exec(`insert playlist_items [ { id: 10, playlist_id: 1 } ]`); err != nil {
		t.Fatalf("insert playlist_items: %v", err)
	}

	if _, err := db.Exec(`from playlists | filter id == 1 | delete`); err == nil {
		t.Fatal("expected the restrict delete to fail")
	}

	// The parent survives the rejected delete.
	var count int
	if err := db.QueryRow(`from playlists | aggregate { n = count this }`).Scan(&count); err != nil {
		t.Fatalf("count playlists: %v", err)
	}
	if count != 1 {
		t.Errorf("playlists count = %d, want 1", count)
	}
}
