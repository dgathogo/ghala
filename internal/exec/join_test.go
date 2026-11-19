package exec

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: combineJoinRows NULL-fills the absent side and never leaks a value
// from a previous combination into the current row. The clear-skip optimization
// relies on it: a present side overwrites its own slots, so only the slots a
// side leaves untouched are cleared.
func TestCombineJoinRows_NullFillsWithoutStaleLeak(t *testing.T) {
	outer := &Tuple{RowID: 1, Values: []any{int64(10), int64(11)}}
	inner := &Tuple{RowID: 2, Values: []any{int64(20)}}

	var buf []any
	var hdr Tuple

	got := combineJoinRows(&buf, &hdr, outer, inner, 2, 1)
	if want := []any{int64(10), int64(11), int64(20)}; !reflect.DeepEqual(got.Values, want) {
		t.Fatalf("both present = %v, want %v", got.Values, want)
	}
	// Outer absent: its slots must be nil, not the previous 10, 11.
	got = combineJoinRows(&buf, &hdr, nil, inner, 2, 1)
	if want := []any{nil, nil, int64(20)}; !reflect.DeepEqual(got.Values, want) {
		t.Fatalf("outer absent = %v, want %v (stale leak?)", got.Values, want)
	}
	// Inner absent: its slot must be nil, not the previous 20.
	got = combineJoinRows(&buf, &hdr, outer, nil, 2, 1)
	if want := []any{int64(10), int64(11), nil}; !reflect.DeepEqual(got.Values, want) {
		t.Fatalf("inner absent = %v, want %v (stale leak?)", got.Values, want)
	}
}

// Tests Nested Loop Joins: INNER, LEFT, RIGHT, FULL, and CROSS execution

// collectJoin drains a join operator into copied value rows.
func collectJoin(t *testing.T, op Operator) [][]any {
	t.Helper()
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = op.Close() }()
	var rows [][]any
	for {
		tup, err := op.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		rows = append(rows, append([]any(nil), tup.Values...))
	}
	return rows
}

// joinFixture builds a users/orders pair where order 9 has no matching user and
// user 2 has no matching order, so every join side has an unmatched row.
func joinFixture(t *testing.T) (*table.Table, *table.Table, prql.Expr) {
	t.Helper()
	users := table.NewVirtualTable(
		[]string{"id", "name"},
		[][]any{
			{int64(1), "Alice"},
			{int64(2), "Bob"},
		},
	)
	orders := table.NewVirtualTable(
		[]string{"user_id", "item"},
		[][]any{
			{int64(1), "book"},
			{int64(9), "orphan"},
		},
	)
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id"},
		Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id"},
	}
	return users, orders, on
}

func TestRightJoin(t *testing.T) {
	users, orders, on := joinFixture(t)
	op, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "right", nil,
	)
	if err != nil {
		t.Fatalf("new join: %v", err)
	}
	rows := collectJoin(t, op)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(rows), rows)
	}
	// Every order appears; the orphan has NULL user columns.
	if rows[0][0] != int64(1) || rows[0][3] != "book" {
		t.Fatalf("row 0 = %v, want the matched pair", rows[0])
	}
	if rows[1][0] != nil || rows[1][1] != nil || rows[1][2] != int64(9) || rows[1][3] != "orphan" {
		t.Fatalf("row 1 = %v, want the NULL-padded orphan", rows[1])
	}
}

func TestFullJoin(t *testing.T) {
	users, orders, on := joinFixture(t)
	op, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "full", nil,
	)
	if err != nil {
		t.Fatalf("new join: %v", err)
	}
	rows := collectJoin(t, op)
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %v", len(rows), rows)
	}
	// (1, Alice, 1, book), (2, Bob, NULL, NULL), (NULL, NULL, 9, orphan).
	if rows[0][0] != int64(1) || rows[0][3] != "book" {
		t.Fatalf("row 0 = %v, want the matched pair", rows[0])
	}
	if rows[1][0] != int64(2) || rows[1][2] != nil || rows[1][3] != nil {
		t.Fatalf("row 1 = %v, want Bob with NULL order columns", rows[1])
	}
	if rows[2][0] != nil || rows[2][2] != int64(9) || rows[2][3] != "orphan" {
		t.Fatalf("row 2 = %v, want the NULL-padded orphan", rows[2])
	}
}

// A blocking operator downstream of a join (here, sort) must see distinct rows:
// the join hands out a borrowed combined row, so the sort copies on retain.
func TestJoinThenSort(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | join orders (id == orders.user_id) | sort { id }`, cat, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	for i, r := range rows {
		if r.Values[0] != int64(i+1) {
			t.Fatalf("row %d id = %v, want %d", i, r.Values[0], i+1)
		}
	}
}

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

// Contract: a cross join (a `true` condition) has no predicate, so the operator
// stores a nil On and the row loop skips per-pair expression evaluation. It is a
// nested-loop join with nothing to test; only the label distinguishes it.
func TestCrossJoin_HasNoPredicate(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | join orders true`, cat, nil, nil)

	join, ok := plan.(*NestedLoopJoinOperator)
	if !ok {
		t.Fatalf("cross join built %T, want *NestedLoopJoinOperator", plan)
	}
	if join.On != nil {
		t.Fatalf("cross join On = %v, want nil (no per-pair predicate)", join.On)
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

// TestCrossJoinFlatCacheMultiPage pins the join's flat inner cache over an inner
// table that spans several heap pages. The scan reuses one row buffer, so the
// join must copy each inner row into the cache as it drains; otherwise every
// cached row would alias the last one read. It also exercises the exact-row-count
// pre-size (a table scan's count is known without scanning).
func TestCrossJoinFlatCacheMultiPage(t *testing.T) {
	const n = 400
	users := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}},
	)
	orderRows := make([][]any, n)
	for i := range orderRows {
		orderRows[i] = []any{int64(i), "item-" + strconv.Itoa(i)}
	}
	orders := newSeededTable(t,
		[]string{"n", "item"},
		[]table.ColumnMeta{
			{Name: "n", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		orderRows,
	)
	if got := orders.HeapPageCount(); got < 2 {
		t.Fatalf("inner spans %d heap page(s), want >= 2 to exercise the cache", got)
	}

	op, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", &prql.Literal{Value: true}, "inner", nil,
	)
	if err != nil {
		t.Fatalf("new join: %v", err)
	}
	rows := collectJoin(t, op)
	if len(rows) != n {
		t.Fatalf("rows = %d, want %d", len(rows), n)
	}
	// Combined tuple: [users.id, orders.n, orders.item]; every cached row must be
	// its own values, in inner-scan order.
	for i, r := range rows {
		if r[0] != int64(1) || r[1] != int64(i) || r[2] != "item-"+strconv.Itoa(i) {
			t.Fatalf("row %d = %v, want [1 %d item-%d]", i, r, i, i)
		}
	}
}

// TestExactRowCount pins the sizing companion to estimateRows: a leaf whose size
// is known without scanning (a table or values scan, and a `take` over one) has an
// exact count, while a shape that would need a scan reports none, so a join cache
// is never pre-sized from a loose bound.
func TestExactRowCount(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		[][]any{{int64(1)}, {int64(2)}, {int64(3)}},
	)
	scan := NewTableScanOperator("t", tbl)
	values := &ValuesOperator{rows: [][]prql.Expr{
		{&prql.Literal{Value: int64(1)}},
		{&prql.Literal{Value: int64(2)}},
	}}

	tests := []struct {
		name   string
		op     Operator
		want   int
		wantOK bool
	}{
		{"table scan", scan, 3, true},
		{"values literal", values, 2, true},
		{"take over a table scan", NewLimitOperator(scan, 2, 0), 2, true},
		{"project needs a scan", NewProjectOperator(scan, nil, nil, nil), 0, false},
		{"nil table scan", NewTableScanOperator("t", nil), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := exactRowCount(tt.op)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("exactRowCount = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
