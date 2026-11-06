package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: right and full outer joins execute end-to-end through the driver.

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
