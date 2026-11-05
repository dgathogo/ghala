package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: a case-insensitive ordering is expressed by sorting on
// `text.lower <col>`, so mixed-case names sort alphabetically.

func TestDriver_CaseInsensitiveSort(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "collation.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i, name := range []string{"banana", "Apple", "cherry", "apricot"} {
		if _, err := db.Exec(
			`insert stations [ { id = $1, name = $2 } ]`, int64(i+1), name,
		); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	rows, err := db.Query(`from stations | sort { text.lower name } | select { name }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := []string{"Apple", "apricot", "banana", "cherry"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q", i, got[i], want[i])
		}
	}
}
