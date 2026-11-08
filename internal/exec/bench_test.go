package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/informationschema"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

func BenchmarkInfoSchemaTables(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
	})
	provider := informationschema.NewScanner(cat)
	input := `from information_schema.tables | filter table_type == "BASE TABLE" | select { table_name }`
	p := mustResolve(b, input, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
	provider := informationschema.NewScanner(cat)
	input := `from information_schema.columns | filter table_name == "users" | select { column_name, data_type }`
	p := mustResolve(b, input, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
	provider := informationschema.NewScanner(cat)
	input := `from information_schema.enums | filter enum_name == "UserRole" | select { value_string }`
	p := mustResolve(b, input, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
	provider := informationschema.NewScanner(cat)
	input := `from information_schema.attributes | filter udt_name == "Address" | select { attribute_name, data_type }`
	p := mustResolve(b, input, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
	provider := informationschema.NewScanner(cat)
	input := `from information_schema.telemetry | filter metric_name == "pool_hits_total" | select { value }`
	p := mustResolve(b, input, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
	cat := newMockCatalog(b)
	input := `from users | join orders (id == orders.user_id) | select { id, name, orders.price }`
	p := mustResolve(b, input, cat, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, cat, nil)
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
	cat := newMockCatalog(b)
	input := `from users | join side:left orders (id == orders.user_id) | select { id, name, orders.price }`
	p := mustResolve(b, input, cat, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, cat, nil)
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

// newAggBenchTable builds a table with many rows and a modest number of
// distinct group keys, so the aggregate benchmark exercises hashing and
// accumulation rather than a degenerate single-group input.
func newAggBenchTable(b *testing.B, rows, groups int) *MockTableProvider {
	b.Helper()
	data := make([][]any, rows)
	for i := range data {
		data[i] = []any{int64(i), "tag-" + strconv.Itoa(i%groups) + "-suffix"}
	}
	tbl := newSeededTable(b,
		[]string{"id", "tag"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
		data,
	)
	return &MockTableProvider{tables: map[string]*table.Table{"events": tbl}}
}

func BenchmarkHashAggregateGroupCount(b *testing.B) {
	cat := newAggBenchTable(b, 2000, 50)
	input := `from events | group {tag} (aggregate {n = count this})`
	p := mustResolve(b, input, cat, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, cat, nil)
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
	cat := newMockCatalog(b)
	input := `from users | filter status == "active" && age >= 18 | sort { -age } | select { id, name } | take 10`
	p := mustResolve(b, input, cat, nil)

	b.ReportAllocs()

	for b.Loop() {
		_, err := BuildPlan(p, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecutePlan(b *testing.B) {
	cat := newMockCatalog(b)
	input := `from users | filter status == "active" && age >= 18 | sort { -age } | select { id, name } | take 10`
	p := mustResolve(b, input, cat, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, cat, nil)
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

func BenchmarkPlannerIndexScan(b *testing.B) {
	cat := newMockCatalogWithIndexes(b)
	input := `from users | filter id == 2 | select { id, name }`
	p := mustResolve(b, input, cat, nil)

	b.ReportAllocs()

	for b.Loop() {
		_, err := BuildPlan(p, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExplainPlan(b *testing.B) {
	cat := newMockCatalogWithIndexes(b)
	input := `from users | filter id == 2 | select { id, name }`
	p := mustResolve(b, input, cat, nil)

	b.ReportAllocs()

	for b.Loop() {
		_, err := ExplainPlan(p, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexScanExecution(b *testing.B) {
	cat := newMockCatalogWithIndexes(b)
	input := `from users | filter id == 2 | select { id, name }`
	p := mustResolve(b, input, cat, nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		plan, err := BuildPlan(p, cat, nil)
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
// populated through the same DML path production uses: one entry per row, keys
// in row order.
func benchRangeTable(b *testing.B, rows int) *table.Table {
	b.Helper()
	tbl := newTestTable(b,
		[]string{"age"},
		[]table.ColumnMeta{{Name: "age", TypeID: encoding.TypeInt}},
	)
	var nextID uint32 = 2
	tree := index.NewTree(1, func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_age", Columns: []string{"age"}}, tree)

	vals := make([][]any, rows)
	for i := range rows {
		vals[i] = []any{int64(i)}
	}
	if _, _, _, err := tbl.InsertRows(vals, nil); err != nil {
		b.Fatalf("seed rows: %v", err)
	}
	return tbl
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
			tbl := benchRangeTable(b, rows)
			if !tc.viaTree {
				// No registered tree: the operator falls back to the scan.
				tbl.RegisterIndex(table.IndexMeta{Name: "idx_age", Columns: []string{"age"}}, nil)
			}
			threshold := int64(rows) * int64(100-tc.selectivity) / 100
			op := NewIndexScanOperator(
				"t", "idx_age",
				&prql.ColumnRef{Index: 0, Name: "age", Type: prql.TypeInt},
				token.TokenGt, threshold, tbl,
			)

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
			// Throughput of rows returned, not rows scanned: the full-scan
			// fallback processes every row but returns only the matching run, so
			// its matched/sec is lower than the tree's at the same selectivity.
			matched := rows * tc.selectivity / 100
			b.ReportMetric(float64(matched*b.N)/b.Elapsed().Seconds(), "matched/sec")
		})
	}
}
