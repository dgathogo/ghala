package driver

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

type TestAddress struct {
	Street string `zenithdb:"street"`
	Zip    int64  `zenithdb:"zip"`
}

type TestUser struct {
	ID       int64       `zenithdb:"id"`
	Name     string      `zenithdb:"name"`
	Location TestAddress `zenithdb:"location"`
}

func TestScanStructNested(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "scan.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open db error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
create table users {
  id = int,
  name = text,
  street = text,
  zip = int
}
`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	_, err = db.Exec(`
insert users [
  { id = 1, name = "Alice", street = "742 Evergreen Terr", zip = 97477 }
]
`)
	if err != nil {
		t.Fatalf("insert error: %v", err)
	}

	query := `from users | derive { location.street = street, location.zip = zip } | select { id, name, location.street, location.zip }`
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatal("expected at least one row")
	}

	var u TestUser
	if err := ScanStruct(rows, &u); err != nil {
		t.Fatalf("ScanStruct error: %v", err)
	}

	if u.ID != 1 || u.Name != "Alice" {
		t.Errorf("scanned scalar values mismatch: %+v", u)
	}
	if u.Location.Street != "742 Evergreen Terr" || u.Location.Zip != 97477 {
		t.Errorf("scanned nested struct mismatch: %+v", u.Location)
	}
}

func TestScanStructErrors(t *testing.T) {
	var notPtr TestUser
	err := ScanStruct(nil, &notPtr)
	if err == nil {
		t.Error("expected error for nil rows")
	}

	tmpDir := t.TempDir()
	db, _ := sql.Open("zenith", filepath.Join(tmpDir, "dummy.zdb"))
	defer func() { _ = db.Close() }()

	_, _ = db.Exec(`create table t { a = int }`)
	_, _ = db.Exec(`insert t [ { a = 1 } ]`)
	rows, _ := db.Query(`from t | select { a }`)
	defer func() { _ = rows.Close() }()

	if rows.Next() {
		// Non-pointer
		if err := ScanStruct(rows, notPtr); err == nil {
			t.Error("expected error for non-pointer dest")
		}

		// Nil dest
		if err := ScanStruct(rows, nil); err == nil {
			t.Error("expected error for nil dest")
		}

		// Pointer to non-struct
		var notStruct int
		if err := ScanStruct(rows, &notStruct); err == nil {
			t.Error("expected error for pointer to non-struct")
		}
	}
}

func TestScanStruct_ConcurrentCacheAndPool(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent_scan.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
create table items { id = int, name = text, street = text, zip = int, extra = text }
insert items [ { id = 7, name = "Bob", street = "1 Main", zip = 12345, extra = "ignored" } ]
`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	queries := []string{
		`from items | derive { location.street = street, location.zip = zip } | select { id, name, location.street, location.zip }`,
		`from items | select { id, name, extra }`,
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8*10)
	for g := range 8 {
		wg.Go(func() {
			for i := range 10 {
				q := queries[(g+i)%len(queries)]
				rows, qerr := db.Query(q)
				if qerr != nil {
					errs <- qerr
					return
				}
				if rows.Next() {
					var u TestUser
					if serr := ScanStruct(rows, &u); serr != nil {
						_ = rows.Close()
						errs <- serr
						return
					}
				}
				if cerr := rows.Close(); cerr != nil {
					errs <- cerr
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent ScanStruct failed: %v", e)
	}
}
