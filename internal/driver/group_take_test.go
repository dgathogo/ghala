package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// End-to-end `group <keys> (take N)`: the PRQL idiom for deduplication
// (`take 1`) and first-N-per-group. The output keeps the full input frame.

func TestGroupTakeEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "group_take.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table events { id = int primary_key, tag = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert events [
		{ id: 1, tag: "a" },
		{ id: 2, tag: "b" },
		{ id: 3, tag: "a" },
		{ id: 4, tag: "a" },
		{ id: 5, tag: "b" },
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	t.Run("first per group keeps the full frame", func(t *testing.T) {
		rows, err := db.Query(`from events | group {tag} (take 1)`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer func() { _ = rows.Close() }()

		got := map[string]int64{}
		for rows.Next() {
			var id int64
			var tag string
			if err := rows.Scan(&id, &tag); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got[tag] = id
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		// First-seen row per tag: a → 1, b → 2.
		want := map[string]int64{"a": 1, "b": 2}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("first id for tag %q = %d, want %d", k, got[k], v)
			}
		}
	})

	t.Run("distinct projection", func(t *testing.T) {
		rows, err := db.Query(`from events | select {tag} | group {tag} (take 1)`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer func() { _ = rows.Close() }()

		var tags []string
		for rows.Next() {
			var tag string
			if err := rows.Scan(&tag); err != nil {
				t.Fatalf("scan: %v", err)
			}
			tags = append(tags, tag)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		if len(tags) != 2 {
			t.Fatalf("distinct tags = %v, want 2", tags)
		}
	})

	t.Run("first two per group", func(t *testing.T) {
		rows, err := db.Query(`from events | group {tag} (take 2)`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer func() { _ = rows.Close() }()

		counts := map[string]int{}
		for rows.Next() {
			var id int64
			var tag string
			if err := rows.Scan(&id, &tag); err != nil {
				t.Fatalf("scan: %v", err)
			}
			counts[tag]++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		// a has three rows (keep two), b has two (keep two).
		if counts["a"] != 2 || counts["b"] != 2 {
			t.Fatalf("counts = %v, want a:2 b:2", counts)
		}
	})
}
