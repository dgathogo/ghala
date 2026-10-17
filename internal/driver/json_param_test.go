package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: json columns accept Go values as parameters — a map[string]any,
// a []any slice, or a JSON text string — and scan back into a string
// destination as JSON text.

func TestDriver_JSONParamAndScan(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "json_param.zdb")

	db, err := sql.Open("zenith", dbPath)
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
