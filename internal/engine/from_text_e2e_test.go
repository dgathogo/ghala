package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Contract: from_text and read_csv materialize CSV as a relation through the
// ordinary query path, with inferred column types.

func TestFromTextCSV_E2E(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	plan, err := db.Query(ctx, `
from_text format:csv "id,name\n1,ada\n2,bob\n3,cy"
filter id > 1
sort { id }
select { name }
`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var names []string
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		names = append(names, tup.Values[0].(string))
	}
	if len(names) != 2 || names[0] != "bob" || names[1] != "cy" {
		t.Errorf("names = %v, want [bob cy]", names)
	}
}

func TestReadCSV_E2E(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stations.csv")
	if err := os.WriteFile(path, []byte("id,name\n1,ada\n2,bob\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	query := `read_csv "` + path + `" | sort { id } | select { name }`
	got := readNames(t, ctx, db, query)
	if len(got) != 2 || got[0] != "ada" || got[1] != "bob" {
		t.Fatalf("names = %v, want [ada bob]", got)
	}

	// read_csv pipelines are not cached: a change to the file is reflected.
	if err := os.WriteFile(path, []byte("id,name\n1,ada\n2,bob\n3,cy\n"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got = readNames(t, ctx, db, query)
	if len(got) != 3 || got[2] != "cy" {
		t.Errorf("names after file change = %v, want [ada bob cy]", got)
	}
}

func readNames(t *testing.T, ctx context.Context, db *Database, query string) []string {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var names []string
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		names = append(names, tup.Values[0].(string))
	}
	return names
}
