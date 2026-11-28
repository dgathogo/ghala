package driver

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/engine"
)

func TestDriver_OuterJoins(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "joins.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create users: %v", err)
	}
	if _, err := db.Exec(
		`create table orders { id = int primary_key, user_id = int, item = text }`,
	); err != nil {
		t.Fatalf("create orders: %v", err)
	}
	if _, err := db.Exec(`insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := db.Exec(`insert orders [
		{ id: 10, user_id: 1, item: "book" },
		{ id: 11, user_id: 9, item: "orphan" }
	]`); err != nil {
		t.Fatalf("insert orders: %v", err)
	}

	// RIGHT join: every order appears; the orphan has NULL user columns.
	rows, err := db.Query(`
from users
join side:right orders (id == orders.user_id)
filter orders.item == "orphan"
select { name, orders.item }
`)
	if err != nil {
		t.Fatalf("right join: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("right join: no orphan row")
	}
	var name sql.NullString
	var item string
	if err := rows.Scan(&name, &item); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if name.Valid {
		t.Fatalf("orphan name = %q, want NULL", name.String)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	// FULL join: both unmatched rows appear (Bob with no order, the orphan).
	var count int
	if err := db.QueryRow(`
from users
join side:full orders (id == orders.user_id)
aggregate { n = count this }
`).Scan(&count); err != nil {
		t.Fatalf("full join: %v", err)
	}
	if count != 3 {
		t.Fatalf("full join count = %d, want 3", count)
	}
}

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

func TestDriver_AdminSentinelIdentity(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sentinels.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int, name = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// commit/rollback without an open transaction.
	if _, err := db.Exec("commit"); !errors.Is(err, engine.ErrNoTransaction) {
		t.Fatalf("commit without transaction = %v, want ErrNoTransaction", err)
	}
	if _, err := db.Exec("rollback"); !errors.Is(err, engine.ErrNoTransaction) {
		t.Fatalf("rollback without transaction = %v, want ErrNoTransaction", err)
	}

	// A mutation targeting an unknown column.
	_, err = db.Exec(`from users | filter id == 1 | update { nope = 1 }`)
	if !errors.Is(err, engine.ErrColumnNotFound) {
		t.Fatalf("update unknown column = %v, want ErrColumnNotFound", err)
	}
}
