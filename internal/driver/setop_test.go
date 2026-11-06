package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: append, remove, and intersect execute end-to-end through the driver.

func TestDriver_SetOperations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "setop.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table a { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if _, err := db.Exec(`create table b { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if _, err := db.Exec(`insert a [ { id: 1, name: "x" }, { id: 2, name: "y" } ]`); err != nil {
		t.Fatalf("insert a: %v", err)
	}
	if _, err := db.Exec(`insert b [ { id: 2, name: "y" }, { id: 3, name: "z" } ]`); err != nil {
		t.Fatalf("insert b: %v", err)
	}

	var n int
	if err := db.QueryRow(`from a | append b | aggregate { n = count this }`).Scan(&n); err != nil {
		t.Fatalf("append: %v", err)
	}
	if n != 4 {
		t.Fatalf("append count = %d, want 4", n)
	}

	if err := db.QueryRow(`from a | remove b | aggregate { n = count this }`).Scan(&n); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if n != 1 {
		t.Fatalf("remove count = %d, want 1", n)
	}

	if err := db.QueryRow(
		`from a | intersect b | aggregate { n = count this }`,
	).Scan(&n); err != nil {
		t.Fatalf("intersect: %v", err)
	}
	if n != 1 {
		t.Fatalf("intersect count = %d, want 1", n)
	}
}
