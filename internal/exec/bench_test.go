package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

var benchSink any

func BenchmarkExecuteCreateEnum(b *testing.B) {
	// Pre-parse a batch of uniquely-named statements so the catalog can be reset
	// in batches (see catalog.BenchmarkEnumType_AddEnumType): resetting every
	// iteration would dominate the measurement, and per-iteration
	// StopTimer/StartTimer is far more expensive still.
	const batch = 64
	stmts := make([]prql.Statement, batch)
	for i := range batch {
		s, err := prql.ParseDDL(fmt.Sprintf(`create enum UserRole_%d [ 'admin', 'member', 'guest' ]`, i))
		if err != nil {
			b.Fatal(err)
		}
		stmts[i] = s
	}
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if i%batch == 0 {
			cat.ResetUserEntitiesForTest()
		}
		if err := exec.Execute(stmts[i%batch]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkExecuteCreateTable(b *testing.B) {
	// See BenchmarkExecuteCreateEnum for why statements are pre-parsed in a batch.
	const batch = 64
	stmts := make([]prql.Statement, batch)
	for i := range batch {
		s, err := prql.ParseDDL(fmt.Sprintf(
			`create table users_%d [ id: int64 primary_key, name: string not_null ]`, i,
		))
		if err != nil {
			b.Fatal(err)
		}
		stmts[i] = s
	}
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if i%batch == 0 {
			cat.ResetUserEntitiesForTest()
		}
		if err := exec.Execute(stmts[i%batch]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkDMLInsert(b *testing.B) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)
	query := `insert users [ { id: 10, name: "Jack", age: 30, status: "active", location.zip: 94105 } ]`
	stmt, err := prql.ParseDML(query)
	if err != nil {
		b.Fatal(err)
	}

	tbl, err := cat.GetTable("users")
	if err != nil {
		b.Fatal(err)
	}
	startLen := len(tbl.Rows)

	// Establish the root heap page once so each iteration measures a steady-state
	// insert rather than allocating a fresh 8KB page.
	root := tbl.heapLast()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		// Reset the row slice and heap chain to their starting state. Without
		// this the heap grows without bound and eventually demands an overflow
		// allocator the mock provider does not have.
		tbl.Rows = tbl.Rows[:startLen]
		if err := root.Clear(); err != nil {
			b.Fatal(err)
		}
		tbl.Heaps = tbl.Heaps[:1]
		tbl.HeapIDs = tbl.HeapIDs[:1]
		if _, err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDMLUpdate(b *testing.B) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)
	stmt, err := prql.ParseDML(`from users | filter id == 1 | update { status: "inactive" }`)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := exec.Execute(stmt)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInfoSchemaTables(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.tables | filter table_type == "BASE TABLE" | select { table_name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkInfoSchemaColumns(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.columns | filter table_name == "users" | select { column_name, data_type }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkInfoSchemaEnums(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddEnumType("UserRole", []string{"admin", "member", "guest"})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.enums | filter enum_name == "UserRole" | select { value_string }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkInfoSchemaAttributes(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.attributes | filter udt_name == "Address" | select { attribute_name, data_type }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkInfoSchemaTelemetry(b *testing.B) {
	cat := catalog.NewCatalog()
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.telemetry | filter metric_name == "pages_read_total" | select { value }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkNestedLoopJoinInner(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | join orders [on: id == orders.user_id] | select { id, name, orders.price }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkNestedLoopJoinLeft(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | join orders [on: id == orders.user_id, side: left] | select { id, name, orders.price }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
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

func BenchmarkBuildPlan(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | filter status == "active" and age >= 18 | select { id, name } | sort { -age } | take 10`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecutePlan(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | filter status == "active" and age >= 18 | select { id, name } | sort { -age } | take 10`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if errors.Is(err, io.EOF) || tup == nil {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkResolveFieldFlat(b *testing.B) {
	schema := []string{"id", "address.city", "address.zip"}
	tuple := &Tuple{
		Values: []any{int64(1), "San Francisco", int64(94105)},
	}

	b.ReportAllocs()

	for b.Loop() {
		benchSink, _ = ResolveField(tuple, schema, "address.city")
	}
}

func BenchmarkResolveFieldNested(b *testing.B) {
	schema := []string{"id", "profile"}
	tuple := &Tuple{
		Values: []any{
			int64(1),
			UserProfile{
				Address: Address{
					Street: "Market St",
					City:   "Austin",
					Zip:    78701,
				},
				Score: 99.0,
			},
		},
	}

	b.ReportAllocs()

	for b.Loop() {
		benchSink, _ = ResolveField(tuple, schema, "profile.address.city")
	}
}

func BenchmarkPlannerIndexScan(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExplainPlan(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := ExplainPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexScanExecution(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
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

// benchRangeTable builds a single-column table whose rows and index tree are
// populated directly, mirroring the state DML key maintenance produces: one
// entry per row, keys in row order.
func benchRangeTable(b *testing.B, rows int) *TableData {
	b.Helper()
	table := NewTableDataWithMeta(
		[]string{"age"},
		[]ColumnMeta{{Name: "age", TypeID: encoding.TypeInt}},
	)
	meta := table.ColumnMeta[0]
	var nextID uint32 = 2
	tree := index.NewTree(1, func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})
	table.Indexes = append(table.Indexes, IndexMeta{Name: "idx_age", Column: "age"})
	table.IndexTrees["idx_age"] = tree
	table.Rows = make([][]any, rows)
	for i := range rows {
		age := int64(i)
		table.Rows[i] = []any{age}
		key, ok, err := index.EncodeIndexKey(meta.KeyMeta(), age)
		if err != nil || !ok {
			b.Fatalf("encode key %d: ok=%v err=%v", i, ok, err)
		}
		if err := tree.Insert(key, page.RowID(uint64(i+1))); err != nil {
			b.Fatalf("tree insert %d failed: %v", i, err)
		}
	}
	return table
}

// BenchmarkIndexRangeScan quantifies resolving a range predicate through the
// index tree against the full-table-scan fallback at a scale where the
// difference is structural: the tree walk descends O(log leaves) and touches
// only the matching run, while the fallback evaluates the predicate against
// every row. Selectivity is the fraction of rows the predicate matches; the
// full-scan cost is flat in it, the tree cost grows with it.
func BenchmarkIndexRangeScan(b *testing.B) {
	const rows = 100_000
	ctx := context.Background()

	for _, tc := range []struct {
		viaTree     bool
		selectivity int // percent of rows matched by age > threshold
	}{
		{true, 1},
		{true, 50},
		{false, 1},
		{false, 50},
	} {
		name := "fullscan"
		if tc.viaTree {
			name = "tree"
		}
		name = fmt.Sprintf("%s_%d%%", name, tc.selectivity)
		b.Run(name, func(b *testing.B) {
			table := benchRangeTable(b, rows)
			if !tc.viaTree {
				// No registered tree: the operator falls back to the scan.
				delete(table.IndexTrees, "idx_age")
			}
			threshold := int64(rows) * int64(100-tc.selectivity) / 100
			op := NewIndexScanOperator("t", "idx_age", "age", prql.TokenGt, threshold, table)

			b.ReportAllocs()
			b.ResetTimer()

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
		})
	}
}
