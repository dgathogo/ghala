package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// End-to-end INSERT … SELECT: `from source | … | insert target` inserts the
// pipeline's rows into target, mapping source columns to target columns by name.

func TestInsertSelectEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "insert_select.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
create table stations { id = int primary_key, name = text not_null, country = text }
create table favorites { id = int primary_key, name = text not_null }
`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	if _, err := db.Exec(`insert stations [
		{ id: 1, name: "Alpha", country: "US" },
		{ id: 2, name: "Beta", country: "GB" },
		{ id: 3, name: "Gamma", country: "US" }
	]`); err != nil {
		t.Fatalf("insert stations: %v", err)
	}

	// Copy the US stations into favorites.
	if _, err := db.Exec(`
from stations
filter country == "US"
select { id, name }
insert favorites
`); err != nil {
		t.Fatalf("insert select: %v", err)
	}

	var count int
	if err := db.QueryRow(`from favorites | aggregate { n = count this }`).Scan(&count); err != nil {
		t.Fatalf("count favorites: %v", err)
	}
	if count != 2 {
		t.Errorf("favorites count = %d, want 2", count)
	}

	// The Skiza AddToPlaylist shape: compute the next position and insert it.
	if _, err := db.Exec(`
create table playlist_items {
  id = int primary_key autoincrement,
  playlist_id = int not_null,
  stationuuid = text not_null,
  position = int not_null
}
`); err != nil {
		t.Fatalf("create playlist_items: %v", err)
	}
	if _, err := db.Exec(`insert playlist_items [
		{ playlist_id: 1, stationuuid: "a", position: 0 },
		{ playlist_id: 1, stationuuid: "b", position: 1 }
	]`); err != nil {
		t.Fatalf("seed playlist_items: %v", err)
	}

	if _, err := db.Exec(`
from playlist_items
filter playlist_id == 1
aggregate { next = max position }
derive { playlist_id = 1, stationuuid = "c", position = next + 1 }
select { playlist_id, stationuuid, position }
insert playlist_items
`); err != nil {
		t.Fatalf("insert select next position: %v", err)
	}

	var pos int
	if err := db.QueryRow(
		`from playlist_items | filter stationuuid == "c" | select { position }`,
	).Scan(&pos); err != nil {
		t.Fatalf("query new position: %v", err)
	}
	if pos != 2 {
		t.Errorf("new position = %d, want 2", pos)
	}
}

func TestInsertSelectConflictDoNothing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "insert_select_conflict.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
create table src { id = int primary_key, name = text }
create table dst { id = int primary_key, name = text }
`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	if _, err := db.Exec(`insert src [ { id: 1, name: "a" }, { id: 2, name: "b" } ]`); err != nil {
		t.Fatalf("insert src: %v", err)
	}
	if _, err := db.Exec(`insert dst [ { id: 1, name: "existing" } ]`); err != nil {
		t.Fatalf("insert dst: %v", err)
	}

	if _, err := db.Exec(`from src | insert dst on conflict do nothing`); err != nil {
		t.Fatalf("insert select on conflict: %v", err)
	}

	var count int
	if err := db.QueryRow(`from dst | aggregate { n = count this }`).Scan(&count); err != nil {
		t.Fatalf("count dst: %v", err)
	}
	if count != 2 {
		t.Errorf("dst count = %d, want 2", count)
	}
	var name string
	if err := db.QueryRow(`from dst | filter id == 1 | select { name }`).Scan(&name); err != nil {
		t.Fatalf("query id 1: %v", err)
	}
	if name != "existing" {
		t.Errorf("id 1 name = %q, want existing (do nothing keeps the original)", name)
	}
}
