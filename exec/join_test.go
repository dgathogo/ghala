package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"zenithdb/prql"
)

// Tests implementation of SPEC.md Section 6:
// "PRQL Surface, Lexer, Parser & Query Interface"
// Nested Loop Joins: INNER JOIN and LEFT JOIN execution

func TestInnerJoin(t *testing.T) {
	cat := newMockCatalog()
	input := `
from users
join orders [on: id == orders.user_id]
select { id, name, orders.price }
sort { id }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		results = append(results, tuple)
	}

	// Users 1, 2, 3 have orders. User 4 (Diana) has none -> excluded in INNER join.
	if len(results) != 3 {
		t.Fatalf("expected 3 results for inner join, got %d", len(results))
	}

	if results[0].Values[0] != int64(1) || results[0].Values[1] != "Alice" || results[0].Values[2] != 25.5 {
		t.Errorf("result 0 mismatch: %v", results[0].Values)
	}
	if results[1].Values[0] != int64(2) || results[1].Values[1] != "Bob" || results[1].Values[2] != 10.0 {
		t.Errorf("result 1 mismatch: %v", results[1].Values)
	}
	if results[2].Values[0] != int64(3) || results[2].Values[1] != "Charlie" || results[2].Values[2] != 50.0 {
		t.Errorf("result 2 mismatch: %v", results[2].Values)
	}
}

func TestLeftJoin(t *testing.T) {
	cat := newMockCatalog()
	input := `
from users
join orders [on: id == orders.user_id, side: left]
select { id, name, orders.price }
sort { id }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, cat, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		results = append(results, tuple)
	}

	// All 4 users must be present; Diana (id 4) must have nil for orders.price.
	if len(results) != 4 {
		t.Fatalf("expected 4 results for left join, got %d", len(results))
	}

	if results[3].Values[0] != int64(4) || results[3].Values[1] != "Diana" || results[3].Values[2] != nil {
		t.Errorf("result 3 (Diana) mismatch in left join: %v", results[3].Values)
	}
}

func TestJoinErrors(t *testing.T) {
	cat := newMockCatalog()

	// Missing ON condition
	stmt, _ := prql.ParsePipeline("from users | join orders [side: inner]")
	_, err := BuildPlan(stmt, cat, nil)
	if err == nil {
		t.Error("expected error for join without on condition")
	}

	// Unknown join table
	stmt, _ = prql.ParsePipeline("from users | join non_existent [on: id == 1]")
	_, err = BuildPlan(stmt, cat, nil)
	if err == nil {
		t.Error("expected error for join with non-existent table")
	}
}
