package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

type userScanTarget struct {
	ID       int64       `zenithdb:"id"`
	Name     string      `zenithdb:"name"`
	Location testAddress `zenithdb:"location"`
}

type testAddress struct {
	Street string `zenithdb:"street"`
	Zip    int64  `zenithdb:"zip"`
}

func TestScanStruct_WholeCompositeScan(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "scan_composite.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open db error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
create type Address { street = text, zip = int }
create table people {
  id = int,
  name = text,
  location = Address
}
`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	_, err = db.Exec(`
insert people [
  { id = 10, name = "Bob", location.street = "100 Broadway", location.zip = 10001 }
]
`)
	if err != nil {
		t.Fatalf("insert error: %v", err)
	}

	query := `from people | select { id, name, location.street, location.zip }`
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatal("expected at least one row")
	}

	var target userScanTarget
	if err := ScanStruct(rows, &target); err != nil {
		t.Fatalf("ScanStruct error: %v", err)
	}

	if target.ID != 10 || target.Name != "Bob" {
		t.Errorf("scanned scalar mismatch: %+v", target)
	}
	if target.Location.Street != "100 Broadway" || target.Location.Zip != 10001 {
		t.Errorf("scanned composite location mismatch: %+v", target.Location)
	}
}
