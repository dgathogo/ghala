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
// Dot Notation Resolver: nested composite field access in filter and projection.

type Address struct {
	Street string `zenithdb:"street"`
	City   string `zenithdb:"city"`
	Zip    int64  `zenithdb:"zip"`
}

type UserProfile struct {
	Address Address `zenithdb:"address"`
	Score   float64 `zenithdb:"score"`
}

func TestResolveFieldFlattened(t *testing.T) {
	schema := []string{"id", "address.city", "address.zip"}
	tuple := &Tuple{
		Values: []any{int64(1), "San Francisco", int64(94105)},
	}

	val, err := ResolveField(tuple, schema, "address.city")
	if err != nil || val != "San Francisco" {
		t.Fatalf("resolve flattened address.city failed: %v, err: %v", val, err)
	}

	val, err = ResolveField(tuple, schema, "address.zip")
	if err != nil || val != int64(94105) {
		t.Fatalf("resolve flattened address.zip failed: %v, err: %v", val, err)
	}
}

func TestResolveFieldMap(t *testing.T) {
	schema := []string{"id", "location"}
	tuple := &Tuple{
		Values: []any{
			int64(2),
			map[string]any{
				"city": "Paris",
				"zip":  int64(75001),
				"geo": map[string]any{
					"lat": 48.8566,
					"lon": 2.3522,
				},
			},
		},
	}

	val, err := ResolveField(tuple, schema, "location.city")
	if err != nil || val != "Paris" {
		t.Fatalf("resolve map location.city failed: %v, err: %v", val, err)
	}

	val, err = ResolveField(tuple, schema, "location.geo.lat")
	if err != nil || val != 48.8566 {
		t.Fatalf("resolve nested map location.geo.lat failed: %v, err: %v", val, err)
	}
}

func TestResolveFieldStruct(t *testing.T) {
	schema := []string{"id", "profile"}
	tuple := &Tuple{
		Values: []any{
			int64(3),
			UserProfile{
				Address: Address{
					Street: "123 Market St",
					City:   "Austin",
					Zip:    78701,
				},
				Score: 98.5,
			},
		},
	}

	val, err := ResolveField(tuple, schema, "profile.address.city")
	if err != nil || val != "Austin" {
		t.Fatalf("resolve struct profile.address.city failed: %v, err: %v", val, err)
	}

	val, err = ResolveField(tuple, schema, "profile.score")
	if err != nil || val != 98.5 {
		t.Fatalf("resolve struct profile.score failed: %v, err: %v", val, err)
	}
}

func TestPipelineDotNotationEndToEnd(t *testing.T) {
	provider := &MockTableProvider{
		tables: map[string]*TableData{
			"users": {
				Schema: []string{"id", "profile"},
				Rows: [][]any{
					{int64(1), UserProfile{Address: Address{City: "Austin", Zip: 78701}, Score: 95.0}},
					{int64(2), UserProfile{Address: Address{City: "Denver", Zip: 80202}, Score: 80.0}},
					{int64(3), UserProfile{Address: Address{City: "Austin", Zip: 78702}, Score: 70.0}},
				},
			},
		},
	}

	input := `
from users
filter profile.address.city == "Austin" and profile.score >= 80.0
select { id, profile.address.zip }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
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

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Values[0] != int64(1) || results[0].Values[1] != int64(78701) {
		t.Errorf("unexpected tuple values: %v", results[0].Values)
	}
}

func TestResolveFieldErrors(t *testing.T) {
	schema := []string{"id", "location"}
	tuple := &Tuple{
		Values: []any{int64(1), nil},
	}

	// Nil parent
	val, err := ResolveField(tuple, schema, "location.city")
	if err != nil || val != nil {
		t.Errorf("expected nil for nil parent, got %v, err: %v", val, err)
	}

	// Non-existent column
	_, err = ResolveField(tuple, schema, "unknown.field")
	if err == nil {
		t.Error("expected error for non-existent root column")
	}

	// Non-existent subfield in map
	tupleWithMap := &Tuple{
		Values: []any{int64(1), map[string]any{"city": "Tokyo"}},
	}
	val, err = ResolveField(tupleWithMap, schema, "location.non_existent")
	if err != nil || val != nil {
		t.Errorf("expected nil for missing map key, got %v, err: %v", val, err)
	}
}
