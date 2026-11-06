package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: a `case` expression executes end-to-end through the driver.

func TestDriver_CaseExpression(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "case.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, age = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(
		`insert users [ { id: 1, age: 15 }, { id: 2, age: 30 }, { id: 3, age: 70 } ]`,
	); err != nil {
		t.Fatalf("insert: %v", err)
	}

	rows, err := db.Query(`
from users
derive { band = case [age < 18 => "minor", age < 65 => "adult", true => "senior"] }
select { id, band }
sort { id }
`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var bands []string
	for rows.Next() {
		var id int64
		var band string
		if err := rows.Scan(&id, &band); err != nil {
			t.Fatalf("scan: %v", err)
		}
		bands = append(bands, band)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := []string{"minor", "adult", "senior"}
	if len(bands) != len(want) {
		t.Fatalf("bands = %v, want %v", bands, want)
	}
	for i := range want {
		if bands[i] != want[i] {
			t.Fatalf("bands = %v, want %v", bands, want)
		}
	}
}
