package api

import (
	"context"
	"errors"
	"testing"

	"zenithdb/exec"
	"zenithdb/prql"
)

// Tests implementation of SPEC.md Section 7:
// "Programmatic Go Query Builder API"
// Fluent query building directly constructing AST without string parsing.

type mockTableProvider struct {
	tables map[string]exec.TableData
}

func (m *mockTableProvider) GetTable(name string) (*exec.TableData, error) {
	t, ok := m.tables[name]
	if !ok {
		return nil, errors.New("table not found: " + name)
	}
	return &t, nil
}

func newMockCatalog() *mockTableProvider {
	return &mockTableProvider{
		tables: map[string]exec.TableData{
			"users": {
				Schema: []string{"id", "name", "age", "status"},
				Rows: [][]any{
					{int64(1), "Alice", int64(30), "active"},
					{int64(2), "Bob", int64(17), "inactive"},
					{int64(3), "Charlie", int64(25), "active"},
					{int64(4), "Diana", int64(40), "active"},
				},
			},
			"orders": {
				Schema: []string{"id", "price", "quantity"},
				Rows: [][]any{
					{int64(101), 25.5, int64(2)},
					{int64(102), 10.0, int64(5)},
					{int64(103), 50.0, int64(1)},
				},
			},
		},
	}
}

func TestBuilderAST(t *testing.T) {
	query := From("users").
		Filter(Eq("status", "active")).
		Select("id", "name").
		Sort("id").
		Take(10)

	stmt := query.Build()
	if stmt.Source != "users" {
		t.Errorf("got source %q, want 'users'", stmt.Source)
	}
	if len(stmt.Transforms) != 4 {
		t.Fatalf("expected 4 transforms, got %d", len(stmt.Transforms))
	}

	// Transform 0: Filter
	filter, ok := stmt.Transforms[0].(*prql.FilterTransform)
	if !ok {
		t.Fatalf("expected FilterTransform, got %T", stmt.Transforms[0])
	}
	bin, ok := filter.Predicate.(*prql.BinaryExpr)
	if !ok || bin.Op != prql.TokenEq {
		t.Errorf("expected == predicate, got %v", filter.Predicate)
	}

	// Transform 1: Select
	sel, ok := stmt.Transforms[1].(*prql.SelectTransform)
	if !ok || len(sel.Fields) != 2 {
		t.Fatalf("expected SelectTransform with 2 fields, got %v", stmt.Transforms[1])
	}

	// Transform 2: Sort
	sort, ok := stmt.Transforms[2].(*prql.SortTransform)
	if !ok || len(sort.Fields) != 1 {
		t.Fatalf("expected SortTransform, got %v", stmt.Transforms[2])
	}

	// Transform 3: Take
	take, ok := stmt.Transforms[3].(*prql.TakeTransform)
	if !ok || take.Limit != 10 {
		t.Fatalf("expected TakeTransform with limit 10, got %v", stmt.Transforms[3])
	}
}

func TestBuilderExecute(t *testing.T) {
	cat := newMockCatalog()
	ctx := context.Background()

	results, err := From("users").
		Filter(And(Eq("status", "active"), Gte("age", 25))).
		Select("id", "name", "age").
		Sort("-age").
		Take(2).
		Execute(ctx, cat)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}

	// Diana (40), Alice (30)
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].Values[1] != "Diana" || results[0].Values[2] != int64(40) {
		t.Errorf("result 0 mismatch: %v", results[0].Values)
	}
	if results[1].Values[1] != "Alice" || results[1].Values[2] != int64(30) {
		t.Errorf("result 1 mismatch: %v", results[1].Values)
	}
}

func TestBuilderJoin(t *testing.T) {
	cat := newMockCatalog()
	ctx := context.Background()

	results, err := From("users").
		Join("orders", Eq("id", "orders.user_id"), LeftJoin).
		Select("id", "name", "orders.price").
		Sort("id").
		Execute(ctx, cat)
	if err != nil {
		t.Fatalf("join execution error: %v", err)
	}
	if len(results) != 4 {
		t.Fatalf("expected 4 results for left join, got %d", len(results))
	}
}

func TestBuilderDerive(t *testing.T) {
	cat := newMockCatalog()
	ctx := context.Background()

	results, err := From("orders").
		Derive(Assign("total", Mul("price", "quantity"))).
		Filter(Gt("total", 50.0)).
		Select("id", "total").
		Execute(ctx, cat)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}

	// 101: 25.5 * 2 = 51.0
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Values[0] != int64(101) || results[0].Values[1] != 51.0 {
		t.Errorf("result mismatch: %v", results[0].Values)
	}
}

func TestBuilderExprHelpers(t *testing.T) {
	eq := Eq("a", 1)
	neq := Neq("b", "test")
	lt := Lt("c", 2.5)
	lte := Lte("d", 10)
	gt := Gt("e", 5)
	gte := Gte("f", 20)
	andExpr := And(eq, neq)
	orExpr := Or(lt, lte)
	notExpr := Not(gt)
	addExpr := Add("x", 1)
	subExpr := Sub("y", 2)
	divExpr := Div("z", 3)
	paramExpr := Param(1)

	if eq == nil || neq == nil || lt == nil || lte == nil || gt == nil || gte == nil {
		t.Error("comparison expr helper returned nil")
	}
	if andExpr == nil || orExpr == nil || notExpr == nil {
		t.Error("logical expr helper returned nil")
	}
	if addExpr == nil || subExpr == nil || divExpr == nil || paramExpr == nil {
		t.Error("arithmetic/param expr helper returned nil")
	}
}

func TestBuilderOffsetAndDottedCol(t *testing.T) {
	q := From("users").Select("user.location.city").Take(10).Offset(2)
	stmt := q.Build()
	if len(stmt.Transforms) != 2 {
		t.Fatalf("expected 2 transforms, got %d", len(stmt.Transforms))
	}
	take, ok := stmt.Transforms[1].(*prql.TakeTransform)
	if !ok || take.Limit != 10 || take.Offset != 2 {
		t.Errorf("take transform mismatch: %+v", stmt.Transforms[1])
	}

	// Standalone offset
	q2 := From("users").Offset(5)
	stmt2 := q2.Build()
	take2, ok := stmt2.Transforms[0].(*prql.TakeTransform)
	if !ok || take2.Offset != 5 {
		t.Errorf("standalone offset mismatch: %+v", stmt2.Transforms[0])
	}
}

func TestValTypes(t *testing.T) {
	vInt64 := Val(int64(42))
	vBoolT := Val(true)
	vBoolF := Val(false)
	vNil := Val(nil)
	vFloat := Val(3.14)
	vExpr := Val(vInt64) // passthrough

	if vInt64 == nil || vBoolT == nil || vBoolF == nil || vNil == nil || vFloat == nil || vExpr == nil {
		t.Error("Val returned nil for a supported type")
	}

	andEmpty := And()
	orEmpty := Or()
	if andEmpty == nil || orEmpty == nil {
		t.Error("empty And/Or returned nil")
	}
}

func TestBuilderErrors(t *testing.T) {
	cat := newMockCatalog()
	ctx := context.Background()

	// Empty table name
	_, err := From("").Execute(ctx, cat)
	if err == nil {
		t.Error("expected error for empty table")
	}

	// Nil provider
	_, err = From("users").Execute(ctx, nil)
	if err == nil {
		t.Error("expected error for nil provider")
	}

	// Negative take
	_, err = From("users").Take(-1).Execute(ctx, cat)
	if err == nil {
		t.Error("expected error for negative take")
	}
}
