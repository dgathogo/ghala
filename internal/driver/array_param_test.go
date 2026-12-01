package driver

import (
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"testing"
)

// Contract: a Go slice parameter binds as an array, so `in $1` accepts a
// []string (or []any, []int, …) without the caller building an IN list by hand.
// A byte slice stays a blob.

func TestDriver_ArrayParamIn(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "array_param.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, row := range []struct {
		id   int64
		name string
	}{{1, "alpha"}, {2, "beta"}, {3, "gamma"}} {
		if _, err := db.Exec(
			`insert stations [ { id = $1, name = $2 } ]`, row.id, row.name,
		); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	tests := []struct {
		name   string
		filter string
		param  any
		expect []string
	}{
		{"[]string", "name | in $1", []string{"alpha", "gamma"}, []string{"alpha", "gamma"}},
		{"[]any", "name | in $1", []any{"beta"}, []string{"beta"}},
		{"[]int64", "id | in $1", []int64{1, 3}, []string{"alpha", "gamma"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := db.Query(
				`from stations | filter (`+tt.filter+`) | select { name } | sort { name }`,
				tt.param,
			)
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
			if len(got) != len(tt.expect) {
				t.Fatalf("got %v, want %v", got, tt.expect)
			}
			for i := range got {
				if got[i] != tt.expect[i] {
					t.Errorf("row %d = %q, want %q", i, got[i], tt.expect[i])
				}
			}
		})
	}
}

// TestDriver_ArrayParamJSON checks that a []string parameter also binds to a
// json column as a JSON array.
func TestDriver_ArrayParamJSON(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "array_json.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table docs { id = int primary_key, tags = json }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(
		`insert docs [ { id = $1, tags = $2 } ]`, int64(1), []string{"a", "b"},
	); err != nil {
		t.Fatalf("insert []string json param: %v", err)
	}

	var got string
	if err := db.QueryRow(`from docs | filter id == 1 | select { tags }`).Scan(&got); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got != `["a", "b"]` {
		t.Errorf("scanned json = %s, want [\"a\", \"b\"]", got)
	}
}

// TestCheckNamedValue_Slices pins the normalization: a non-byte slice becomes
// []any, while a byte slice stays a blob.
func TestCheckNamedValue_Slices(t *testing.T) {
	c := &Conn{}

	nv := driver.NamedValue{Value: []string{"a", "b"}}
	if err := c.CheckNamedValue(&nv); err != nil {
		t.Fatalf("CheckNamedValue([]string): %v", err)
	}
	items, ok := nv.Value.([]any)
	if !ok || len(items) != 2 || items[0] != "a" || items[1] != "b" {
		t.Errorf("[]string normalized to %#v, want []any{\"a\", \"b\"}", nv.Value)
	}

	nv = driver.NamedValue{Value: []int{1, 2}}
	if err := c.CheckNamedValue(&nv); err != nil {
		t.Fatalf("CheckNamedValue([]int): %v", err)
	}
	if items, ok := nv.Value.([]any); !ok || len(items) != 2 {
		t.Errorf("[]int normalized to %#v, want a two-element []any", nv.Value)
	}

	blob := []byte{0x01, 0x02}
	nv = driver.NamedValue{Value: blob}
	if err := c.CheckNamedValue(&nv); err != nil {
		t.Fatalf("CheckNamedValue([]byte): %v", err)
	}
	if _, ok := nv.Value.([]byte); !ok {
		t.Errorf("[]byte normalized to %#v, want a byte slice", nv.Value)
	}
}
