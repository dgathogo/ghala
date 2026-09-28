package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

var benchSink any

func BenchmarkExecuteCreateEnum(b *testing.B) {
	stmt, err := prql.ParseDDL(`create enum UserRole [ 'admin', 'member', 'guest' ]`)
	if err != nil {
		b.Fatal(err)
	}
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		cat.ResetUserEntitiesForTest()
		if err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecuteCreateTable(b *testing.B) {
	stmt, err := prql.ParseDDL(`create table users [ id: int64 primary_key, name: string not_null ]`)
	if err != nil {
		b.Fatal(err)
	}
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		cat.ResetUserEntitiesForTest()
		if err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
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

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		tbl.Rows = tbl.Rows[:startLen]
		_, err := exec.Execute(stmt)
		if err != nil {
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
		{Name: "id", TypeID: catalog.TypeInt, IsNullable: false},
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
		{Name: "id", TypeID: catalog.TypeInt, IsNullable: false},
		{Name: "name", TypeID: catalog.TypeVarchar, IsNullable: false},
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
		{Name: "street", TypeID: catalog.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: catalog.TypeInt, IsNullable: false},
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
	tree := NewIndexTree(1, func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})
	table.Indexes = append(table.Indexes, IndexMeta{Name: "idx_age", Column: "age"})
	table.IndexTrees["idx_age"] = tree
	table.Rows = make([][]any, rows)
	for i := range rows {
		age := int64(i)
		table.Rows[i] = []any{age}
		key, ok, err := EncodeIndexKey(meta, age)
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

// BenchmarkIndexTree_LookupRange isolates the tree walk itself — descent,
// backward step, run collection — without row materialization or predicate
// re-verification, so the operator-level numbers above can be decomposed.
func BenchmarkIndexTree_LookupRange(b *testing.B) {
	const rows = 100_000
	table := benchRangeTable(b, rows)
	tree := table.IndexTrees["idx_age"]
	meta := table.ColumnMeta[0]

	for _, selectivity := range []int{1, 50} {
		threshold := int64(rows) * int64(100-selectivity) / 100
		key, ok, err := EncodeIndexKey(meta, threshold)
		if err != nil || !ok {
			b.Fatalf("encode threshold: ok=%v err=%v", ok, err)
		}
		b.Run(fmt.Sprintf("%d%%", selectivity), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ids, err := tree.LookupRange(key, nil, false, false)
				if err != nil {
					b.Fatal(err)
				}
				benchSink = ids
			}
		})
	}
}
