package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// importRows drains a query into a copy of each row's values.
func importRows(t *testing.T, ctx context.Context, db *Database, query string) [][]any {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()

	var out [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		out = append(out, append([]any(nil), tup.Values...))
	}
	return out
}

func mustImport(t *testing.T, ctx context.Context, db *Database, query string) int64 {
	t.Helper()
	n, err := db.Exec(ctx, query)
	if err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
	return n
}

func TestImportFromCSV_E2E(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stations.csv")
	content := "id,name,active\n1,ada,true\n2,bob,false\n3,cy,true\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if n := mustImport(t, ctx, db, `create table stations from_csv "`+path+`"`); n != 3 {
		t.Errorf("rows affected = %d, want 3", n)
	}

	rows := importRows(t, ctx, db, `from stations | sort { id }`)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if rows[0][0] != int64(1) || rows[0][1] != "ada" || rows[0][2] != true {
		t.Errorf("row 0 = %v, want [1 ada true]", rows[0])
	}
	if rows[2][1] != "cy" {
		t.Errorf("row 2 = %v, want cy", rows[2])
	}

	// The imported table is an ordinary table: it supports aggregation.
	if got := importRows(t, ctx, db, `from stations | aggregate { n = count this }`); len(got) != 1 ||
		got[0][0] != int64(3) {
		t.Errorf("count = %v, want 3", got)
	}
}

func TestImportFromText_SeparatorAndHeader(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	mustImport(t, ctx, db, `create table tsv from_text format:csv "1;a\n2;b" sep:";" header:false`)

	rows := importRows(t, ctx, db, `from tsv | sort { col_1 }`)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0][0] != int64(1) || rows[0][1] != "a" {
		t.Errorf("row 0 = %v, want [1 a]", rows[0])
	}
}

func TestImport_PersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "persist.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	mustImport(t, ctx, db, `create table seed from_text format:csv "id,name\n1,ada\n2,bob"`)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	rows := importRows(t, ctx, db2, `from seed | sort { id }`)
	if len(rows) != 2 || rows[0][1] != "ada" || rows[1][1] != "bob" {
		t.Errorf("rows after reopen = %v, want [1 ada] [2 bob]", rows)
	}
}

func TestImport_MemoryMode(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if n := mustImport(t, ctx, db, `create table m from_text format:csv "id\n1\n2"`); n != 2 {
		t.Errorf("rows affected = %d, want 2", n)
	}
	rows := importRows(t, ctx, db, `from m | sort { id }`)
	if len(rows) != 2 || rows[0][0] != int64(1) || rows[1][0] != int64(2) {
		t.Errorf("rows = %v, want [1] [2]", rows)
	}
}

func TestImport_ExistingTable(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	mustImport(t, ctx, db, `create table t from_text format:csv "id\n1"`)

	// A second import without `if not exists` fails and changes nothing.
	if _, err := db.Exec(ctx, `create table t from_text format:csv "id\n2"`); err == nil {
		t.Fatal("expected an error importing into an existing table")
	}
	// With `if not exists` it is a no-op: the original row survives.
	if n := mustImport(t, ctx, db, `create table if not exists t from_text format:csv "id\n9"`); n != 0 {
		t.Errorf("no-op affected = %d, want 0", n)
	}
	rows := importRows(t, ctx, db, `from t`)
	if len(rows) != 1 || rows[0][0] != int64(1) {
		t.Errorf("rows = %v, want a single [1]", rows)
	}
}

func TestImport_HeaderOnlyCreatesEmptyTable(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if n := mustImport(t, ctx, db, `create table empty from_text format:csv "id,name"`); n != 0 {
		t.Errorf("rows affected = %d, want 0", n)
	}
	if rows := importRows(t, ctx, db, `from empty`); len(rows) != 0 {
		t.Errorf("rows = %v, want none", rows)
	}
}

func TestImport_InvalidSourceLeavesNoTable(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Ragged rows are rejected by the CSV parser.
	_, err = db.Exec(ctx, `create table bad from_text format:csv "a,b\n1,2,3"`)
	if !errors.Is(err, ErrImportSource) {
		t.Fatalf("ragged CSV err = %v, want ErrImportSource", err)
	}
	// A missing file is rejected.
	_, err = db.Exec(ctx, `create table gone from_csv "`+filepath.Join(t.TempDir(), "nope.csv")+`"`)
	if !errors.Is(err, ErrImportSource) {
		t.Fatalf("missing file err = %v, want ErrImportSource", err)
	}
	// Neither failed import created a table.
	if _, err := db.Query(ctx, `from bad`); err == nil {
		t.Error("table `bad` must not exist after a failed import")
	}
	if _, err := db.Query(ctx, `from gone`); err == nil {
		t.Error("table `gone` must not exist after a failed import")
	}
}

func TestImport_LargeRowUsesOverflow(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "import.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// A cell past the page row cap is stored across overflow pages rather than
	// failing the load.
	big := strings.Repeat("x", 9000)
	query := `create table big from_text format:csv "id,blob\n1,` + big + `"`
	if _, err := db.Exec(ctx, query); err != nil {
		t.Fatalf("import large row: %v", err)
	}
	rows := importRows(t, ctx, db, `from big`)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if got, ok := rows[0][1].(string); !ok || got != big {
		t.Errorf("blob did not round-trip (len %d, want %d)", len(got), len(big))
	}
}
