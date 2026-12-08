package exec

import (
	"strconv"
	"testing"

	"ghala.dev/internal/encoding"
	"ghala.dev/internal/table"
)

// newJoinBenchCatalog builds a users/orders pair for join planning and execution tests.
func newJoinBenchCatalog(tb testing.TB, nUsers, nOrders int) *MockTableProvider {
	tb.Helper()
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), "user-" + strconv.Itoa(i) + "-suffix"}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i), int64(i % nUsers), float64(i) + 0.5}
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
	}}
}

// newIndexedJoinBenchCatalog is newJoinBenchCatalog with orders.user_id indexed.
func newIndexedJoinBenchCatalog(tb testing.TB, nUsers, nOrders int) *MockTableProvider {
	tb.Helper()
	cat := newJoinBenchCatalog(tb, nUsers, nOrders)
	registerIndex(tb, cat.tables["orders"], 1, "idx_orders_user")
	return cat
}

// newCompositeJoinBenchCatalog builds a users(id, region)/orders(user_id, region, price)
// pair with a composite index on orders {user_id, region}.
func newCompositeJoinBenchCatalog(tb testing.TB, nUsers, nOrders int) *MockTableProvider {
	tb.Helper()
	cat := newRegionJoinTables(tb, nUsers, nOrders)
	registerCompositeIndex(
		tb,
		cat.tables["orders"],
		[]int{0, 1},
		[]string{"user_id", "region"},
		"idx_orders_user_region",
	)
	return cat
}

// newRegionJoinTables builds the users(id, region)/orders(user_id, region, price)
// tables without an index.
func newRegionJoinTables(tb testing.TB, nUsers, nOrders int) *MockTableProvider {
	tb.Helper()
	regions := []string{"us", "eu", "ap"}
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), regions[i%len(regions)]}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i % nUsers), regions[i%len(regions)], float64(i) + 0.5}
	}
	return &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(tb,
			[]string{"id", "region"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "region", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(tb,
			[]string{"user_id", "region", "price"},
			[]table.ColumnMeta{
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "region", TypeID: encoding.TypeVarchar},
				{Name: "price", TypeID: encoding.TypeDouble},
			},
			orders,
		),
	}}
}
