package exec

import (
	"slices"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
)

// newJoinOrderCatalog builds a users/orders/items triple for the join-order
// tests: users is the source, and both orders and items join to users.id, so the
// two inner joins form a reorderable star around users.
func newJoinOrderCatalog(tb testing.TB, nUsers, nOrders, nItems int) *MockTableProvider {
	tb.Helper()
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), "user-" + strconv.Itoa(i)}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i), int64(i % nUsers), float64(i) + 0.5}
	}
	items := make([][]any, nItems)
	for i := range items {
		items[i] = []any{int64(i), int64(i % nUsers), "sku-" + strconv.Itoa(i)}
	}
	return &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(tb,
			[]string{"id", "name"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "name", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(tb,
			[]string{"id", "user_id", "price"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "price", TypeID: encoding.TypeDouble},
			},
			orders,
		),
		"items": newSeededTable(tb,
			[]string{"id", "user_id", "sku"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "sku", TypeID: encoding.TypeVarchar},
			},
			items,
		),
	}}
}

// joinOrderTables returns the inner table names of a left-deep join tree, bottom
// up, unwrapping the reorder's restoring projection. The sequence is the order in
// which the planner joins the relations.
func joinOrderTables(op Operator) []string {
	if p, ok := op.(*ProjectOperator); ok {
		op = p.Child
	}
	var reversed []string
	for {
		switch j := op.(type) {
		case *HashJoinOperator:
			reversed = append(reversed, j.InnerTable)
			op = j.Outer
		case *IndexJoinOperator:
			reversed = append(reversed, j.InnerTable)
			op = j.Outer
		case *NestedLoopJoinOperator:
			reversed = append(reversed, j.InnerTable)
			op = j.Outer
		default:
			slices.Reverse(reversed)
			return reversed
		}
	}
}

// TestJoinOrderPicksCheaperOrder pins T5.4's gate: a 3-way inner join whose
// written order joins the large relation first picks the cheaper order, joining
// the small relation first.
func TestJoinOrderPicksCheaperOrder(t *testing.T) {
	// users is the source; orders is large and items is small. Joining items first
	// keeps every intermediate result small.
	cat := newJoinOrderCatalog(t, 100, 1000, 5)
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | join items (id == items.user_id)`,
		cat, nil, nil,
	)
	if got := joinOrderTables(plan); !slices.Equal(got, []string{"items", "orders"}) {
		t.Fatalf("join order = %v, want [items orders]", got)
	}
}

// TestJoinOrderKeepsWrittenOrderWhenCheaper pins the other half of the gate: when
// the written order is already cheapest, the planner keeps it and adds no
// restoring projection.
func TestJoinOrderKeepsWrittenOrderWhenCheaper(t *testing.T) {
	// items is larger than orders, so the written order (orders first) is cheaper.
	cat := newJoinOrderCatalog(t, 100, 5, 1000)
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | join items (id == items.user_id)`,
		cat, nil, nil,
	)
	if got := joinOrderTables(plan); !slices.Equal(got, []string{"orders", "items"}) {
		t.Fatalf("join order = %v, want [orders items]", got)
	}
	if _, ok := plan.(*ProjectOperator); ok {
		t.Error("the planner added a restoring projection for an unreordered run")
	}
}

// TestJoinOrderResultsUnchanged pins T5.4's correctness gate: a reordered 3-way
// join returns the same rows as the written order, in the written column order.
func TestJoinOrderResultsUnchanged(t *testing.T) {
	cat := newJoinOrderCatalog(t, 3, 6, 2)
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | join items (id == items.user_id)`,
		cat, nil, nil,
	)
	// The reorder fired (items is smaller than orders), so the root is the
	// restoring projection and the join order is items-then-orders.
	if got := joinOrderTables(plan); !slices.Equal(got, []string{"items", "orders"}) {
		t.Fatalf("join order = %v, want [items orders]", got)
	}
	wantSchema := []string{
		"id", "name",
		"orders.id", "orders.user_id", "orders.price",
		"items.id", "items.user_id", "items.sku",
	}
	if got := plan.Schema(); !slices.Equal(got, wantSchema) {
		t.Fatalf("schema = %v, want %v", got, wantSchema)
	}

	rows := drainPlanRows(t, plan)
	want := [][]any{
		{int64(0), "user-0", int64(0), int64(0), 0.5, int64(0), int64(0), "sku-0"},
		{int64(0), "user-0", int64(3), int64(0), 3.5, int64(0), int64(0), "sku-0"},
		{int64(1), "user-1", int64(1), int64(1), 1.5, int64(1), int64(1), "sku-1"},
		{int64(1), "user-1", int64(4), int64(1), 4.5, int64(1), int64(1), "sku-1"},
	}
	if !sameMultiset(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
}

// TestJoinOrderStopsAtOuterJoin pins that an outer join is a reorder boundary: a
// chain that crosses one is not reordered, so the preserved side is never moved.
func TestJoinOrderStopsAtOuterJoin(t *testing.T) {
	cat := newJoinOrderCatalog(t, 100, 1000, 5)
	plan := mustPlan(
		t,
		`from users | join side:left orders (id == orders.user_id) | join items (id == items.user_id)`,
		cat, nil, nil,
	)
	if got := joinOrderTables(plan); !slices.Equal(got, []string{"orders", "items"}) {
		t.Fatalf("join order = %v, want [orders items]", got)
	}
}

// TestJoinOrderRespectsConditionDependencies pins that a relation whose condition
// references an earlier joined relation is not moved ahead of it when the
// driving leaf is fixed (e.g., behind a filter), while a bare scan driving leaf
// is allowed to flip to a cheaper starting table.
func TestJoinOrderRespectsConditionDependencies(t *testing.T) {
	cat := newJoinOrderCatalog(t, 100, 1000, 5)
	// Fixed driving leaf (FilterOperator): items depends on orders, so written order stays.
	fixed := mustPlan(
		t,
		`from users | filter id >= 0 `+
			`| join orders (id == orders.user_id) `+
			`| join items (orders.user_id == items.user_id)`,
		cat, nil, nil,
	)
	if got := joinOrderTables(fixed); !slices.Equal(got, []string{"orders", "items"}) {
		t.Fatalf("fixed-leaf join order = %v, want [orders items]", got)
	}

	// Bare-scan driving leaf: planner may flip driving leaf to reduce intermediate size.
	flipped := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | join items (orders.user_id == items.user_id)`,
		cat, nil, nil,
	)
	if got := joinOrderTables(flipped); slices.Equal(got, []string{"orders", "items"}) {
		t.Fatalf("expected driving-leaf flip to improve on written order [orders items], got %v", got)
	}
}

func TestJoinOrderFlipSubqueryToIndexJoin(t *testing.T) {
	const n = 1000
	bigA := make([][]any, n)
	bigB := make([][]any, n)
	for i := range n {
		bigA[i] = []any{int64(i), int64(i)}
		bigB[i] = []any{int64(i), int64(i % 10)}
	}
	tblA := newSeededTable(t,
		[]string{"id", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "score", TypeID: encoding.TypeInt},
		},
		bigA,
	)
	registerIndex(t, tblA, 1, "idx_a_score")

	tblB := newSeededTable(t,
		[]string{"id", "grp"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "grp", TypeID: encoding.TypeInt},
		},
		bigB,
	)
	registerIndex(t, tblB, 0, "idx_b_id")

	cat := &MockTableProvider{tables: map[string]*table.Table{
		"big_a": tblA,
		"big_b": tblB,
	}}

	// Selective filter on outer drives IndexJoin into big_b instead of HashJoin.
	filtPlan := mustPlan(
		t,
		`from big_a | filter score > 950 | join big_b (id == big_b.id) | aggregate { n = count }`,
		cat, nil, nil,
	)
	agg, ok := filtPlan.(*HashAggregateOperator)
	if !ok {
		t.Fatalf("filtPlan root = %T, want *HashAggregateOperator", filtPlan)
	}
	if _, isIdx := agg.Child.(*IndexJoinOperator); !isIdx {
		t.Fatalf("filtPlan join = %T, want *IndexJoinOperator", agg.Child)
	}
	if rows := drainPlanRows(t, filtPlan); len(rows) != 1 || rows[0][0] != int64(49) {
		t.Fatalf("filtPlan rows = %v, want [[49]]", rows)
	}

	// Selective subquery on inner flips to outer so it drives IndexJoin into big_b.
	flipQuery := "let small = (from big_a | filter score > 950)\nfrom big_b | join small (id == small.id) | aggregate { n = count }"
	p, err := prql.CompileQuery(flipQuery, typemap.NewSchemaProvider(cat, nil))
	if err != nil {
		t.Fatalf("CompileQuery: %v", err)
	}
	flipPlan, err := BuildPlan(p, cat, nil)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	flipAgg, ok := flipPlan.(*HashAggregateOperator)
	if !ok {
		t.Fatalf("flipPlan root = %T, want *HashAggregateOperator", flipPlan)
	}
	if _, isIdx := flipAgg.Child.(*IndexJoinOperator); !isIdx {
		t.Fatalf("flipPlan join = %T, want *IndexJoinOperator", flipAgg.Child)
	}
	if rows := drainPlanRows(t, flipPlan); len(rows) != 1 || rows[0][0] != int64(49) {
		t.Fatalf("flipPlan rows = %v, want [[49]]", rows)
	}
}
