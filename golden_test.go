package zenith

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

type readmeAddress struct {
	Street string `zenithdb:"street"`
	Zip    int64  `zenithdb:"zip"`
}

type readmeUser struct {
	ID       int64         `zenithdb:"id"`
	Name     string        `zenithdb:"name"`
	Location readmeAddress `zenithdb:"location"`
}

// TestGoldenE2E_ReadmeWorkflow tests the exact README flow end-to-end:
// 1. DDL: create enum UserRole, create type Address, create table users
// 2. Insert: positional param, dotted composite fields, enum validation
// 3. Strict enums: invalid enum rejected with ErrInvalidEnumLabel
// 4. Query: PRQL pipeline with dot-notation filter, composite select
// 5. ScanStruct: scan directly into tagged nested struct
// 6. Persistence: close and reopen with rows intact
func TestGoldenE2E_ReadmeWorkflow(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "readme_golden.zdb")

	// 1. Open database and execute DDL
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
create enum UserRole { admin = 0, member = 1, guest = 2 }

create type Address {
  street = text,
  zip = int
}

create table users {
  id = int primary_key,
  name = text not_null,
  role = UserRole,
  location = Address
}
`)
	if err != nil {
		t.Fatalf("DDL execution failed: %v", err)
	}

	ctx := context.Background()

	// 2. Insert record using positional parameters and dotted syntax
	_, err = db.ExecContext(ctx, `
insert users [
  { id = $1, name = "Jane Doe", role = "admin", location.street = "123 Main St", location.zip = 95110 }
]
`, 1)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// 3. Strict enum validation: inserting non-declared variant must fail
	_, err = db.ExecContext(ctx, `
insert users [
  { id = 2, name = "Bad Variant", role = "superadmin", location.street = "456 Side St", location.zip = 95110 }
]
`)
	if !errors.Is(err, ErrInvalidEnumLabel) {
		t.Fatalf("expected ErrInvalidEnumLabel, got: %v", err)
	}

	// 4. Query fields using PRQL pipeline with dot notation
	rows, err := db.QueryContext(ctx, `
from users
filter location.zip == $1
select { id, name, location.street, location.zip }
sort { id }
take 10
`, 95110)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	// 5. Scan into nested Go struct using ScanStruct
	if !rows.Next() {
		t.Fatal("expected at least one row in query output")
	}
	var u readmeUser
	if err := ScanStruct(rows, &u); err != nil {
		t.Fatalf("ScanStruct failed: %v", err)
	}
	if u.ID != 1 || u.Name != "Jane Doe" {
		t.Errorf("scanned scalar mismatch: %+v", u)
	}
	if u.Location.Street != "123 Main St" || u.Location.Zip != 95110 {
		t.Errorf("scanned location mismatch: %+v", u.Location)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows iteration failed: %v", err)
	}
	_ = rows.Close()

	// 6. Close database and verify rows survive reopen
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	var reopenedID int64
	var reopenedName string
	err = db2.QueryRowContext(ctx, `from users | filter id == 1 | select { id, name }`).Scan(&reopenedID, &reopenedName)
	if err != nil {
		t.Fatalf("query row on reopened DB failed: %v", err)
	}
	if reopenedID != 1 || reopenedName != "Jane Doe" {
		t.Errorf("reopened row mismatch: id=%d, name=%s", reopenedID, reopenedName)
	}
}
