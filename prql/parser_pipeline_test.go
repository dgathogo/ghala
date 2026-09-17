package prql

import (
	"errors"
	"testing"
)

// Tests implementation of SPEC.md Section 6:
// "PRQL Surface, Lexer, Parser & Query Interface"
// Pipelined queries: from, filter, select, derive, sort, take, join

func TestParsePipelineBasic(t *testing.T) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if stmt.Source != "users" {
		t.Errorf("got source %q, want 'users'", stmt.Source)
	}
	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
	}

	// Transform 0: Filter
	filter, ok := stmt.Transforms[0].(*FilterTransform)
	if !ok {
		t.Fatalf("expected FilterTransform, got %T", stmt.Transforms[0])
	}
	bin, ok := filter.Predicate.(*BinaryExpr)
	if !ok || bin.Op != TokenEq {
		t.Errorf("expected == predicate, got %v", filter.Predicate)
	}

	// Transform 1: Select
	sel, ok := stmt.Transforms[1].(*SelectTransform)
	if !ok {
		t.Fatalf("expected SelectTransform, got %T", stmt.Transforms[1])
	}
	if len(sel.Fields) != 3 {
		t.Errorf("expected 3 select fields, got %d", len(sel.Fields))
	}

	// Transform 2: Take
	take, ok := stmt.Transforms[2].(*TakeTransform)
	if !ok {
		t.Fatalf("expected TakeTransform, got %T", stmt.Transforms[2])
	}
	if take.Limit != 10 {
		t.Errorf("expected limit 10, got %d", take.Limit)
	}
}

func TestParsePipelineMultiline(t *testing.T) {
	input := `
from information_schema.tables
filter table_type == "BASE TABLE"
select { table_name }
take 20
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if stmt.Source != "information_schema.tables" {
		t.Errorf("got source %q, want 'information_schema.tables'", stmt.Source)
	}
	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
	}
}

func TestParsePipelineDeriveAndSort(t *testing.T) {
	input := `
from orders
derive { total = price * quantity, discounted = total * 0.9 }
sort { id, -created_at }
take 5
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
	}

	// Derive
	derive, ok := stmt.Transforms[0].(*DeriveTransform)
	if !ok {
		t.Fatalf("expected DeriveTransform, got %T", stmt.Transforms[0])
	}
	if len(derive.Assignments) != 2 {
		t.Fatalf("expected 2 assignments, got %d", len(derive.Assignments))
	}
	if derive.Assignments[0].Name != "total" || derive.Assignments[1].Name != "discounted" {
		t.Errorf("assignments mismatch: %v", derive.Assignments)
	}

	// Sort
	sort, ok := stmt.Transforms[1].(*SortTransform)
	if !ok {
		t.Fatalf("expected SortTransform, got %T", stmt.Transforms[1])
	}
	if len(sort.Fields) != 2 {
		t.Fatalf("expected 2 sort fields, got %d", len(sort.Fields))
	}
	if sort.Fields[0].Desc {
		t.Errorf("expected sort.Fields[0] ASC, got DESC")
	}
	if !sort.Fields[1].Desc {
		t.Errorf("expected sort.Fields[1] DESC, got ASC")
	}
}

func TestParsePipelineSingleItems(t *testing.T) {
	// Single field select and single derive without braces
	input := `from users | select id | derive total = price * 2 | sort -age | take 1`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(stmt.Transforms) != 4 {
		t.Fatalf("expected 4 transforms, got %d", len(stmt.Transforms))
	}

	sel, ok := stmt.Transforms[0].(*SelectTransform)
	if !ok || len(sel.Fields) != 1 {
		t.Fatalf("select transform mismatch: %v", stmt.Transforms[0])
	}

	derive, ok := stmt.Transforms[1].(*DeriveTransform)
	if !ok || len(derive.Assignments) != 1 || derive.Assignments[0].Name != "total" {
		t.Fatalf("derive transform mismatch: %v", stmt.Transforms[1])
	}

	sort, ok := stmt.Transforms[2].(*SortTransform)
	if !ok || len(sort.Fields) != 1 || !sort.Fields[0].Desc {
		t.Fatalf("sort transform mismatch: %v", stmt.Transforms[2])
	}
}

func TestParsePipelineJoin(t *testing.T) {
	input := `
from users
join profiles [on: id == profiles.user_id, side: left]
select { id, name, profiles.bio }
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(stmt.Transforms) != 2 {
		t.Fatalf("expected 2 transforms, got %d", len(stmt.Transforms))
	}

	join, ok := stmt.Transforms[0].(*JoinTransform)
	if !ok {
		t.Fatalf("expected JoinTransform, got %T", stmt.Transforms[0])
	}
	if join.Table != "profiles" {
		t.Errorf("got join table %q, want 'profiles'", join.Table)
	}
	if join.Side != "left" {
		t.Errorf("got join side %q, want 'left'", join.Side)
	}
	if join.On == nil {
		t.Errorf("expected join on predicate, got nil")
	}
}

func TestParsePipelineErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"not starting with from", "filter a == 1"},
		{"missing table name", "from"},
		{"missing filter predicate", "from users | filter"},
		{"unclosed select braces", "from users | select { id, name"},
		{"missing take number", "from users | take"},
		{"invalid take number", "from users | take abc"},
		{"unclosed join bracket", "from users | join profiles [on: id == 1"},
		{"unknown transform", "from users | foobar something"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePipeline(tt.input)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tt.input)
			}
			var parseErr *ParseError
			if !errors.As(err, &parseErr) {
				t.Logf("returned error: %v", err)
			}
		})
	}
}
