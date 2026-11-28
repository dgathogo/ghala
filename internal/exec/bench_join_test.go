package exec

import (
	"context"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// newJoinBenchCatalog builds a users/orders pair large enough that a join's cost
// is dominated by the scan and match rather than fixed setup: on a tiny fixture a
// hash join's table build looks like pure overhead, which misattributes the cost.
func newJoinBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), "user-" + strconv.Itoa(i) + "-suffix"}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i), int64(i % nUsers), float64(i) + 0.5}
	}
	return &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(b,
			[]string{"id", "name"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "name", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(b,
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

// benchJoin drains one join pipeline end to end for b iterations. The planner
// builds a hash join for an equi-join and the nested-loop join otherwise, so the
// two operators are benchmarked with the condition that selects each.
func benchJoin(b *testing.B, input string) {
	b.Helper()
	benchJoinCatalog(b, newJoinBenchCatalog(b, 128, 2048), input)
}

// benchJoinCatalog is benchJoin over a caller-built catalog, so a variant can
// register an index (index join) or shrink the fixture (cross join). The plan is
// built once and re-Init'd per iteration, so the numbers are execution-only;
// plan-build is measured separately by BenchmarkBuildPlanJoin.
func benchJoinCatalog(b *testing.B, cat *MockTableProvider, input string) {
	b.Helper()
	p := mustResolve(b, input, cat, nil)
	plan, err := BuildPlan(p, cat, nil)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

// BenchmarkBuildPlanJoin measures building a join plan, separate from executing
// it, so the join execution benchmarks below are not contaminated by planning.
func BenchmarkBuildPlanJoin(b *testing.B) {
	cat := newIndexedJoinBenchCatalog(b, 128, 2048)
	p := mustResolve(b,
		`from users | join orders (id == orders.user_id) | select { id, name, orders.price }`,
		cat, nil)

	b.ReportAllocs()

	for b.Loop() {
		if _, err := BuildPlan(p, cat, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// newIndexedJoinBenchCatalog is newJoinBenchCatalog with orders.user_id indexed,
// so the equi-join has an index for the inner scan to probe.
func newIndexedJoinBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	cat := newJoinBenchCatalog(b, nUsers, nOrders)
	registerIndex(b, cat.tables["orders"], 1, "idx_orders_user")
	return cat
}

func BenchmarkHashJoinInner(b *testing.B) {
	benchJoin(b, `from users | join orders (id == orders.user_id) | select { id, name, orders.price }`)
}

func BenchmarkHashJoinLeft(b *testing.B) {
	benchJoin(b, `from users | join side:left orders (id == orders.user_id) | select { id, name, orders.price }`)
}

// BenchmarkIndexJoinInner hashes the same equi-join as BenchmarkHashJoinInner but
// with an index on the inner key, so the planner probes instead of building.
func BenchmarkIndexJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newIndexedJoinBenchCatalog(b, 128, 2048),
		`from users | take 16 | join orders (id == orders.user_id) | select { id, name, orders.price }`,
	)
}

// BenchmarkUniqueKeyJoinInner runs the FK -> PK shape: a small orders outer
// probing the users primary key once per row. The probe covers a unique index, so
// it is a point lookup that skips the dedup map and the re-verification.
func BenchmarkUniqueKeyJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newUniqueJoinBenchCatalog(b, 2048, 128, true),
		`from orders | join users (orders.user_id == users.id) | select { orders.id, users.name }`,
	)
}

// BenchmarkKeyCoveredJoinInner runs a composite-key equi-join whose projection
// selects only the key columns, so the probe fills them from the outer key values
// and decodes no base row.
func BenchmarkKeyCoveredJoinInner(b *testing.B) {
	benchJoinCatalog(
		b,
		newCompositeJoinBenchCatalog(b, 128, 2048),
		`from users | join orders (id == orders.user_id && region == orders.region) | select { id, region, orders.user_id, orders.region }`,
	)
}

// BenchmarkCompositeJoinInner runs the same composite-key equi-join but projects
// a non-key inner column, so the probe decodes the base row; the pair isolates
// the key-covered probe's win.
func BenchmarkCompositeJoinInner(b *testing.B) {
	benchJoinCatalog(
		b,
		newCompositeJoinBenchCatalog(b, 128, 2048),
		`from users | join orders (id == orders.user_id && region == orders.region) | select { id, region, orders.price }`,
	)
}

// BenchmarkKeyCoveredPrefixJoinInner runs a leading-prefix equi-join whose
// projection selects only index columns, so the probe reads the trailing index
// column from the leaf key and decodes no base row.
func BenchmarkKeyCoveredPrefixJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newCompositeJoinBenchCatalog(b, 128, 2048),
		`from users | join orders (id == orders.user_id) | select { id, orders.user_id, orders.region }`,
	)
}

// BenchmarkPrefixJoinInner runs the same single-key equi-join and projection as
// BenchmarkKeyCoveredPrefixJoinInner but indexes the inner on the key column
// alone, so the probe reads region from the base row; the pair isolates where
// region comes from — heap vs leaf key.
func BenchmarkPrefixJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newSingleKeyJoinBenchCatalog(b, 128, 2048),
		`from users | join orders (id == orders.user_id) | select { id, orders.user_id, orders.region }`,
	)
}

// newCompositeJoinBenchCatalog builds a users(id, region)/orders(user_id, region,
// price) pair with a composite index on orders {user_id, region}, so a
// multi-column equi-join probes the composite key.
func newCompositeJoinBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	cat := newRegionJoinTables(b, nUsers, nOrders)
	registerCompositeIndex(
		b,
		cat.tables["orders"],
		[]int{0, 1},
		[]string{"user_id", "region"},
		"idx_orders_user_region",
	)
	return cat
}

// newSingleKeyJoinBenchCatalog is newCompositeJoinBenchCatalog with orders indexed
// on user_id alone, so a single-key equi-join whose projection also reads region
// decodes region from the base row instead of the leaf key.
func newSingleKeyJoinBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	cat := newRegionJoinTables(b, nUsers, nOrders)
	registerIndex(b, cat.tables["orders"], 0, "idx_orders_user")
	return cat
}

// newRegionJoinTables builds the users(id, region)/orders(user_id, region, price)
// tables without an index, so a caller can register the index shape it probes.
func newRegionJoinTables(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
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
		"users": newSeededTable(b,
			[]string{"id", "region"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "region", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(b,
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

// BenchmarkTrailingRangeJoinInner runs an equality on a composite index's leading
// column plus a selective range on its trailing column. The leading-prefix probe
// returns every row for the leading value and the residual filters the range, so
// the probe decodes many candidates to keep few; a composite range probe would
// fetch only the range's matches.
func BenchmarkTrailingRangeJoinInner(b *testing.B) {
	benchJoinCatalog(
		b,
		newTrailingRangeBenchCatalog(b, 64, 4096),
		`from users | join orders (id == orders.user_id && orders.price > min_price) | select { id, orders.user_id, orders.price }`,
	)
}

// newTrailingRangeBenchCatalog builds users(id, min_price)/orders(user_id, price)
// with a composite index on orders {user_id, price}. Each user has 64 orders with
// distinct prices and min_price sits so `price > min_price` keeps one of them, so
// an equality-plus-range probe over the composite index would fetch one candidate
// while the leading-prefix probe fetches all 64.
func newTrailingRangeBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	perUser := nOrders / nUsers
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), float64(i) + float64(perUser*(perUser-2))}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i % nUsers), float64(i)}
	}
	cat := &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(b,
			[]string{"id", "min_price"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "min_price", TypeID: encoding.TypeDouble},
			},
			users,
		),
		"orders": newSeededTable(b,
			[]string{"user_id", "price"},
			[]table.ColumnMeta{
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "price", TypeID: encoding.TypeDouble},
			},
			orders,
		),
	}}
	registerCompositeIndex(
		b,
		cat.tables["orders"],
		[]int{0, 1},
		[]string{"user_id", "price"},
		"idx_orders_user_price",
	)
	return cat
}

// BenchmarkNonUniqueKeyJoinInner runs the same FK -> PK shape over a non-unique
// index, so the probe keeps the re-verification; the pair isolates the unique
// point probe's win.
func BenchmarkNonUniqueKeyJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newUniqueJoinBenchCatalog(b, 2048, 128, false),
		`from orders | join users (orders.user_id == users.id) | select { orders.id, users.name }`,
	)
}

// BenchmarkUniqueKeyJoinInTransaction runs the FK -> PK shape inside a write
// transaction with a staged row, so the probe merges the workspace overlay. The
// unique probe skips the per-probe dedup map the general path allocates.
func BenchmarkUniqueKeyJoinInTransaction(b *testing.B) {
	users := newSeededTable(b,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		uniqueUserRows(2048),
	)
	registerIndex(b, users, 0, "idx_users_id")
	orders := newSeededTable(b,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		rangeOrderRows(128),
	)
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("users", users)
	if _, _, _, err := view.InsertRows([][]any{{int64(9000), "staged"}}, nil); err != nil {
		b.Fatal(err)
	}
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "user_id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "users.id", Type: prql.TypeInt},
	}
	op, err := buildJoinOperator(
		NewTableScanOperator("orders", orders),
		NewTableScanOperator("users", view),
		"users", on, "inner", nil,
	)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if err := op.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := op.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = op.Close()
	}
}

// newUniqueJoinBenchCatalog builds a users/orders pair with an index on users.id,
// marked primary when unique, so an equi-join from orders to users is the
// FK -> PK shape.
func newUniqueJoinBenchCatalog(b testing.TB, nUsers, nOrders int, unique bool) *MockTableProvider {
	b.Helper()
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(i), "user-" + strconv.Itoa(i) + "-suffix"}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i), int64(i % nUsers), float64(i) + 0.5}
	}
	cat := &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(b,
			[]string{"id", "name"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt, IsPrimary: unique},
				{Name: "name", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(b,
			[]string{"id", "user_id", "price"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "price", TypeID: encoding.TypeDouble},
			},
			orders,
		),
	}}
	registerIndex(b, cat.tables["users"], 0, "idx_users_id")
	return cat
}

func BenchmarkNestedLoopJoinInner(b *testing.B) {
	benchJoin(b, `from users | join orders (id < orders.user_id) | select { id, name, orders.price }`)
}

// BenchmarkNestedLoopJoinFastPredicate isolates the pair-resolved predicate: the
// same range join over the same tables, once with the compiled fast conjuncts and
// once forced onto the eval-on-combined-row path.
func BenchmarkNestedLoopJoinFastPredicate(b *testing.B) {
	ctx := context.Background()
	for _, fast := range []bool{true, false} {
		name := "eval"
		if fast {
			name = "fast"
		}
		b.Run(name, func(b *testing.B) {
			cat := newJoinBenchCatalog(b, 128, 2048)
			p := mustResolve(b,
				`from users | join orders (id < orders.user_id) | select { id, name, orders.price }`,
				cat, nil)
			plan, err := BuildPlan(p, cat, nil)
			if err != nil {
				b.Fatal(err)
			}
			join := findNestedLoop(plan)
			if join == nil {
				b.Fatalf("plan has no nested loop: %T", plan)
			}
			if !fast {
				join.fast = nil
				join.residual = join.On
			}

			b.ReportAllocs()
			for b.Loop() {
				if err := plan.Init(ctx); err != nil {
					b.Fatal(err)
				}
				for {
					tup, err := plan.Next(ctx)
					if err != nil || tup == nil {
						break
					}
				}
				_ = plan.Close()
			}
		})
	}
}

// BenchmarkComputedKeyJoinInner runs an equi-join whose outer key is an
// expression (`id + 1`), so the join hashes on the evaluated expression instead
// of degrading to the nested loop.
func BenchmarkComputedKeyJoinInner(b *testing.B) {
	benchJoin(b, `from users | join orders (id + 1 == orders.user_id) | select { id, name, orders.price }`)
}

// BenchmarkRangeIndexJoinInner runs a range join over an indexed inner where the
// outer's key values sit near the top of the inner's key range, so the range
// selects a small fraction of the inner: the shape a range index join wins, and
// the indexed counterpart to BenchmarkNestedLoopJoinInner's unindexed full scan.
func BenchmarkRangeIndexJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newSelectiveRangeJoinBenchCatalog(b, 128, 2048),
		`from users | join orders (id < orders.user_id) | select { id, name, orders.price }`,
	)
}

// newSelectiveRangeJoinBenchCatalog builds a users/orders pair where the outer's
// key values sit near the top of the inner's key range, so `id < orders.user_id`
// selects a small fraction of the inner. It is the range join's win shape: the
// probe returns few candidates, so the join is O(outer·log inner + matches)
// rather than O(outer×inner).
func newSelectiveRangeJoinBenchCatalog(b testing.TB, nUsers, nOrders int) *MockTableProvider {
	b.Helper()
	users := make([][]any, nUsers)
	for i := range users {
		users[i] = []any{int64(nOrders - nUsers + i), "user-" + strconv.Itoa(i) + "-suffix"}
	}
	orders := make([][]any, nOrders)
	for i := range orders {
		orders[i] = []any{int64(i), int64(i), float64(i) + 0.5}
	}
	cat := &MockTableProvider{tables: map[string]*table.Table{
		"users": newSeededTable(b,
			[]string{"id", "name"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "name", TypeID: encoding.TypeVarchar},
			},
			users,
		),
		"orders": newSeededTable(b,
			[]string{"id", "user_id", "price"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "user_id", TypeID: encoding.TypeInt},
				{Name: "price", TypeID: encoding.TypeDouble},
			},
			orders,
		),
	}}
	registerIndex(b, cat.tables["orders"], 1, "idx_orders_user")
	return cat
}

func BenchmarkNestedLoopJoinLeft(b *testing.B) {
	benchJoin(b, `from users | join side:left orders (id < orders.user_id) | select { id, name, orders.price }`)
}

// BenchmarkCrossJoinInner drains a `true`-condition join: every outer row pairs
// with every inner row, so the cost is the full outer×inner product with no
// predicate evaluation. The fixture is smaller than the equi-join's because the
// output is the whole product.
func BenchmarkCrossJoinInner(b *testing.B) {
	benchJoinCatalog(b,
		newJoinBenchCatalog(b, 64, 256),
		`from users | join orders true | select { id, name, orders.price }`,
	)
}
