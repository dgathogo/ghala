package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestDriver_CaseExpression(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "case.ghala")

	db, err := sql.Open("ghala", dbPath)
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

func TestDriver_CaseInsensitiveSort(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "collation.ghala")

	db, err := sql.Open("ghala", dbPath)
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

func TestDriver_DateFunctions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "datefunc.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table events { id = int primary_key, at = timestamp }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert events [
		{ id: 1, at: @2026-01-01T00:00:00Z },
		{ id: 2, at: @2026-03-15T13:45:30Z }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// date.to_text formats a timestamp.
	var text string
	if err := db.QueryRow(
		`from events | filter id == 2 | select { s = date.to_text "%Y-%m-%d" at }`,
	).Scan(&text); err != nil {
		t.Fatalf("to_text: %v", err)
	}
	if text != "2026-03-15" {
		t.Fatalf("to_text = %q, want 2026-03-15", text)
	}

	// date.diff measures between two timestamps.
	var days int64
	if err := db.QueryRow(`
from events
filter id == 1
derive { d = date.diff day at @2026-03-15T00:00:00Z }
select { d }
`).Scan(&days); err != nil {
		t.Fatalf("diff: %v", err)
	}
	if days != 73 {
		t.Fatalf("diff = %d, want 73", days)
	}

	// date.trunc truncates to the month.
	var truncated string
	if err := db.QueryRow(`
from events
filter id == 2
derive { m = date.trunc "month" at }
select { s = date.to_text "%Y-%m-%d" m }
`).Scan(&truncated); err != nil {
		t.Fatalf("trunc: %v", err)
	}
	if truncated != "2026-03-01" {
		t.Fatalf("trunc = %q, want 2026-03-01", truncated)
	}
}

func TestDriver_MathFunctions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "math.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table nums { id = int primary_key, x = float }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert nums [ { id: 1, x: 9.0 }, { id: 2, x: 3.14159 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	rows, err := db.Query(`
from nums
derive { root = math.sqrt x, rounded = math.round 2 x }
select { id, root, rounded }
sort { id }
`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	var roots []float64
	for rows.Next() {
		var id int64
		var root, rounded float64
		if err := rows.Scan(&id, &root, &rounded); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
		roots = append(roots, root)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(ids) != 2 || roots[0] != 3.0 {
		t.Fatalf("ids = %v, roots = %v; want [1 2] and root[0] = 3", ids, roots)
	}
}

func TestDriver_JSONParamAndScan(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "json_param.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table docs { id = int primary_key, tags = json }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := db.Exec(
		`insert docs [ { id = $1, tags = $2 } ]`, int64(1), []any{"a", "b"},
	); err != nil {
		t.Fatalf("insert with []any param: %v", err)
	}
	if _, err := db.Exec(
		`insert docs [ { id = $2, tags = $1 } ]`, map[string]any{"k": 1}, int64(2),
	); err != nil {
		t.Fatalf("insert with map param: %v", err)
	}
	if _, err := db.Exec(
		`insert docs [ { id = $1, tags = $2 } ]`, int64(3), `{"raw": true}`,
	); err != nil {
		t.Fatalf("insert with string param: %v", err)
	}

	var got string
	if err := db.QueryRow(`from docs | filter id == 1 | select { tags }`).Scan(&got); err != nil {
		t.Fatalf("scan json: %v", err)
	}
	if got != `["a", "b"]` {
		t.Errorf("scanned json = %s, want [\"a\", \"b\"]", got)
	}

	if err := db.QueryRow(`from docs | filter id == 2 | select { tags }`).Scan(&got); err != nil {
		t.Fatalf("scan json: %v", err)
	}
	if got != `{"k": 1}` {
		t.Errorf("scanned json = %s, want {\"k\": 1}", got)
	}
}
