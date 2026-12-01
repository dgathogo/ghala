package driver

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// openPKTestDB creates a table with a primary key and seeds three rows.
func openPKTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("ghala", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`create table stations { stationuuid = text primary_key, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(
		`insert stations [ { stationuuid: "a", name: "A" }, { stationuuid: "b", name: "B" }, { stationuuid: "c", name: "C" } ]`,
	); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return db
}

// TestPrimaryKeyIndexLookup pins that a primary-key equality predicate is served
// by an index scan rather than a full table scan.
func TestPrimaryKeyIndexLookup(t *testing.T) {
	db := openPKTestDB(t, filepath.Join(t.TempDir(), "pk.ghala"))

	var plan string
	if err := db.QueryRow(`explain from stations | filter stationuuid == "b"`).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, "IndexScan") {
		t.Errorf("primary-key lookup should use an index scan:\n%s", plan)
	}

	var name string
	if err := db.QueryRow(`from stations | filter stationuuid == "b" | select { name }`).Scan(&name); err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if name != "B" {
		t.Errorf("name = %q, want B", name)
	}
}

// TestPrimaryKeyIndexMaintained pins that the primary-key index tracks inserts
// and deletes, so a lookup never returns a stale row or misses a new one.
func TestPrimaryKeyIndexMaintained(t *testing.T) {
	db := openPKTestDB(t, filepath.Join(t.TempDir(), "pk.ghala"))

	if _, err := db.Exec(`from stations | filter stationuuid == "b" | delete`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var n int
	if err := db.QueryRow(`from stations | filter stationuuid == "b" | aggregate { n = count }`).Scan(&n); err != nil {
		t.Fatalf("count deleted: %v", err)
	}
	if n != 0 {
		t.Errorf("deleted row still found: n=%d", n)
	}

	if _, err := db.Exec(`insert stations [ { stationuuid: "d", name: "D" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var name string
	if err := db.QueryRow(`from stations | filter stationuuid == "d" | select { name }`).Scan(&name); err != nil {
		t.Fatalf("lookup inserted: %v", err)
	}
	if name != "D" {
		t.Errorf("name = %q, want D", name)
	}
}

// TestPrimaryKeyIndexRecovery pins that the primary-key index is rebuilt from
// the catalog on reopen, so a lookup stays an index scan across restarts.
func TestPrimaryKeyIndexRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pk.ghala")

	db, err := sql.Open("ghala", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.Exec(`create table stations { stationuuid = text primary_key, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert stations [ { stationuuid: "a", name: "A" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := sql.Open("ghala", path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	var plan string
	if err := db2.QueryRow(`explain from stations | filter stationuuid == "a"`).Scan(&plan); err != nil {
		t.Fatalf("explain after reopen: %v", err)
	}
	if !strings.Contains(plan, "IndexScan") {
		t.Errorf("primary-key lookup should use an index scan after reopen:\n%s", plan)
	}
	var name string
	if err := db2.QueryRow(`from stations | filter stationuuid == "a" | select { name }`).Scan(&name); err != nil {
		t.Fatalf("lookup after reopen: %v", err)
	}
	if name != "A" {
		t.Errorf("name = %q, want A", name)
	}
}

// TestPrimaryKeyIndexDropRejected pins that the implicit primary-key index
// cannot be dropped: it is not a user index.
func TestPrimaryKeyIndexDropRejected(t *testing.T) {
	db := openPKTestDB(t, filepath.Join(t.TempDir(), "pk.ghala"))

	if _, err := db.Exec(`drop index pk_stations`); err == nil {
		t.Fatal("drop index pk_stations = nil error, want a rejection")
	}
}

// TestPrimaryKeyIndexComposite pins that a composite primary key is served by an
// index scan on its leading column.
func TestPrimaryKeyIndexComposite(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "pk.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(
		`create table station_tags { stationuuid = text, tag = text, primary key {stationuuid, tag} }`,
	); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(
		`insert station_tags [ { stationuuid: "s1", tag: "jazz" }, { stationuuid: "s1", tag: "rock" }, { stationuuid: "s2", tag: "pop" } ]`,
	); err != nil {
		t.Fatalf("insert: %v", err)
	}

	var plan string
	if err := db.QueryRow(`explain from station_tags | filter stationuuid == "s1"`).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, "IndexScan") {
		t.Errorf("composite primary-key prefix lookup should use an index scan:\n%s", plan)
	}

	var n int
	if err := db.QueryRow(
		`from station_tags | filter stationuuid == "s1" | aggregate { n = count }`,
	).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf("n = %d, want 2", n)
	}
}

// TestPrimaryKeyIndexDropTable pins that dropping a table drops its implicit
// primary-key index, so the table can be recreated.
func TestPrimaryKeyIndexDropTable(t *testing.T) {
	db := openPKTestDB(t, filepath.Join(t.TempDir(), "pk.ghala"))

	if _, err := db.Exec(`drop table stations`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := db.Exec(`create table stations { stationuuid = text primary_key, name = text }`); err != nil {
		t.Fatalf("recreate table: %v", err)
	}
}

// TestPrimaryKeyIndexNameNotReservedForUserIndex pins that the reserved-name
// check is scoped to the implicit index: a user index that shares the name on a
// table without a primary key can still be dropped.
func TestPrimaryKeyIndexNameNotReservedForUserIndex(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "pk.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table t { a = text, b = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`create index pk_t on t { a }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	if _, err := db.Exec(`drop index pk_t`); err != nil {
		t.Fatalf("drop user index pk_t: %v", err)
	}
}
