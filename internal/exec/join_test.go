package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Tests Nested Loop Joins: INNER JOIN and LEFT JOIN execution

// A join condition is a column-vs-column comparison, so it uses SQL semantics:
// a NULL key is unknown and does not match another NULL key.
func TestJoinNullKeysDoNotMatch(t *testing.T) {
	users := table.NewVirtualTable(
		[]string{"id", "name"},
		[][]any{
			{int64(1), "Alice"},
			{nil, "Ghost"},
		},
	)
	orders := table.NewVirtualTable(
		[]string{"user_id", "item"},
		[][]any{
			{int64(1), "book"},
			{nil, "orphan"},
		},
	)
	// Combined tuple: [id, name, orders.user_id, orders.item]
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id"},
		Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id"},
	}
	joinOp, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("new join: %v", err)
	}

	ctx := context.Background()
	if err := joinOp.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = joinOp.Close() }()

	var joined [][]any
	for {
		tup, err := joinOp.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		joined = append(joined, append([]any(nil), tup.Values...))
	}
	if len(joined) != 1 || joined[0][0] != int64(1) || joined[0][3] != "book" {
		t.Fatalf("expected only the 1/book pair, got %v", joined)
	}
}

func TestInnerJoin(t *testing.T) {
	cat := newMockCatalog(t)
	input := `
from users
join orders (id == orders.user_id)
select { id, name, orders.price }
sort { id }
`
	plan := mustPlan(t, input, cat, nil, nil)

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

	if results[0].Values[0] != int64(1) || results[0].Values[1] != "Alice" ||
		results[0].Values[2] != 25.5 {
		t.Errorf("result 0 mismatch: %v", results[0].Values)
	}
	if results[1].Values[0] != int64(2) || results[1].Values[1] != "Bob" ||
		results[1].Values[2] != 10.0 {
		t.Errorf("result 1 mismatch: %v", results[1].Values)
	}
	if results[2].Values[0] != int64(3) || results[2].Values[1] != "Charlie" ||
		results[2].Values[2] != 50.0 {
		t.Errorf("result 2 mismatch: %v", results[2].Values)
	}
}

func TestLeftJoin(t *testing.T) {
	cat := newMockCatalog(t)
	input := `
from users
join side:left orders (id == orders.user_id)
select { id, name, orders.price }
sort { id }
`
	plan := mustPlan(t, input, cat, nil, nil)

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

	if results[3].Values[0] != int64(4) || results[3].Values[1] != "Diana" ||
		results[3].Values[2] != nil {
		t.Errorf("result 3 (Diana) mismatch in left join: %v", results[3].Values)
	}
}

func TestJoinErrors(t *testing.T) {
	cat := newMockCatalog(t)

	// Missing condition: PRQL requires `(cond)` or `true`.
	if _, err := resolveAndBuild("from users | join orders", cat, nil, nil); err == nil {
		t.Error("expected error for join without a condition")
	}

	// Unknown join table
	if _, err := resolveAndBuild(
		"from users | join non_existent (id == 1)",
		cat,
		nil,
		nil,
	); err == nil {
		t.Error("expected error for join with non-existent table")
	}
}

func TestCrossJoin(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | join orders true | select { id, orders.id }`, cat, nil, nil)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	count := 0
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		count++
	}

	// 4 users x 3 orders = 12 rows.
	if count != 12 {
		t.Fatalf("expected 12 rows for cross join, got %d", count)
	}
}

func TestJoinAlias(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | join side:left o=orders (users.id == o.user_id) | select { id, o.price } | sort { id }`,
		cat,
		nil,
		nil,
	)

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

	if len(results) != 4 {
		t.Fatalf("expected 4 results for aliased left join, got %d", len(results))
	}
	if results[3].Values[0] != int64(4) || results[3].Values[1] != nil {
		t.Errorf("result 3 (Diana) mismatch: %v", results[3].Values)
	}
}
