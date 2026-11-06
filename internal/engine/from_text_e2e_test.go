package engine

import (
	"context"
	"testing"
)

// Contract: from_text materializes inline CSV and JSON as a relation through the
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

func TestFromTextJSON_E2E(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	plan, err := db.Query(ctx,
		`from_text format:json "[{\"id\":1,\"name\":\"ada\"},{\"id\":2,\"name\":\"bob\"}]" |
		 filter id == 2 | select { name }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if tup.Values[0] != "bob" {
		t.Errorf("name = %v, want bob", tup.Values[0])
	}
}
