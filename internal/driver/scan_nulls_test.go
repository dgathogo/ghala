package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

type userWithPointerLoc struct {
	ID       int64        `zenithdb:"id"`
	Location *testAddress `zenithdb:"location"`
}

type userWithNullField struct {
	ID     int64          `zenithdb:"id"`
	Street sql.NullString `zenithdb:"location.street"`
	Zip    sql.NullInt64  `zenithdb:"location.zip"`
}

type userWithUnexported struct {
	ID     int64  `zenithdb:"id"`
	Street string `zenithdb:"location.street"`
	hidden string
}

func TestScanStruct_NullsPointersAndUnexported(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "scan_nulls.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open db error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
create type Address { street = text, zip = int }
create table entries {
  id = int primary_key,
  location = Address
}
`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// 1. Insert row with present composite and row with null composite
	_, err = db.Exec(`
insert entries [
  { id = 1, location.street = "Main St", location.zip = 94105 },
  { id = 2 }
]
`)
	if err != nil {
		t.Fatalf("insert error: %v", err)
	}

	// 2. Scan row 1 into pointer to struct
	var u1 userWithPointerLoc
	err = db.QueryRow(`from entries | filter id == 1 | select { id, location.street, location.zip }`).Scan(
		&u1.ID, &u1.Location, // standard scan
	)
	_ = err // fallback to ScanStruct

	rows1, err := db.Query(`from entries | filter id == 1 | select { id, location.street, location.zip }`)
	if err != nil {
		t.Fatalf("query 1 error: %v", err)
	}
	defer func() { _ = rows1.Close() }()

	if !rows1.Next() {
		t.Fatal("expected row 1")
	}
	if err := ScanStruct(rows1, &u1); err != nil {
		t.Fatalf("ScanStruct u1 error: %v", err)
	}
	if u1.Location == nil || u1.Location.Street != "Main St" {
		t.Fatalf("expected non-nil location, got %+v", u1.Location)
	}

	// 3. Scan row 2 (null composite) with sql.Null* types
	rows2, err := db.Query(`from entries | filter id == 2 | select { id, location.street, location.zip }`)
	if err != nil {
		t.Fatalf("query 2 error: %v", err)
	}
	defer func() { _ = rows2.Close() }()

	if !rows2.Next() {
		t.Fatal("expected row 2")
	}
	var u2 userWithNullField
	if err := ScanStruct(rows2, &u2); err != nil {
		t.Fatalf("ScanStruct u2 error: %v", err)
	}
	if u2.Street.Valid || u2.Zip.Valid {
		t.Errorf("expected null fields for row 2, got street=%+v zip=%+v", u2.Street, u2.Zip)
	}

	// 4. Unexported fields are ignored silently
	rows3, err := db.Query(`from entries | filter id == 1 | select { id, location.street }`)
	if err != nil {
		t.Fatalf("query 3 error: %v", err)
	}
	defer func() { _ = rows3.Close() }()

	if !rows3.Next() {
		t.Fatal("expected row 1 again")
	}
	var u3 userWithUnexported
	if err := ScanStruct(rows3, &u3); err != nil {
		t.Fatalf("ScanStruct u3 with unexported field error: %v", err)
	}
	if u3.Street != "Main St" || u3.hidden != "" {
		t.Errorf("expected Street='Main St' and empty hidden, got street=%q hidden=%q", u3.Street, u3.hidden)
	}
}
