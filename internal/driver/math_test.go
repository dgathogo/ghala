package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: the math.* scalar functions execute end-to-end through the driver.

func TestDriver_MathFunctions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "math.zdb")

	db, err := sql.Open("zenith", dbPath)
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
