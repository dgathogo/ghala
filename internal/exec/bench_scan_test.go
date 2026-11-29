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
			// The planner always pushes a projection onto an index scan, so the
			// scan decodes only the columns the pipeline reads. Mirror that here:
			// the indexed column stays selected because the scan re-verifies the
			// predicate against it. A projection selecting only the indexed column
			// is key-covered, so the tree path decodes no base row.
			op.Project = []bool{true}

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
			// Throughput of rows returned, not rows scanned: the full-scan
			// fallback processes every row but returns only the matching run, so
			// its matched/sec is lower than the tree's at the same selectivity.
			matched := rows * tc.selectivity / 100
			b.ReportMetric(float64(matched*b.N)/b.Elapsed().Seconds(), "matched/sec")
		})
	}
}

// BenchmarkIndexScanKeyCovered isolates the key-covered index scan's win: the
// same probe over the same table, once with a projection selecting only the
// indexed column (the key-covered path, no base decode) and once with a
// projection that also selects a non-indexed column (the base-decode path). The
// table carries a text column so the decoded case pays a real payload read.
func BenchmarkIndexScanKeyCovered(b *testing.B) {
	const rows = 50_000
	ctx := context.Background()
	probes := []struct {
		name   string
		op     token.Type
		target any
	}{
		{"eq", token.TokenEq, int64(1_000_000)},
		{"range", token.TokenGt, int64(1_000_098)},
	}
	for _, p := range probes {
		for _, covered := range []bool{true, false} {
			name := p.name + "_decoded"
			if covered {
				name = p.name + "_covered"
			}
			b.Run(name, func(b *testing.B) {
				tbl := benchKeyCoveredScanTable(b, rows)
				op := NewIndexScanOperator(
					"t", "idx_k",
					&prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeInt},
					p.op, p.target, tbl,
				)
				if covered {
					op.Project = []bool{true, false} // k only: key-covered
				} else {
					op.Project = []bool{true, true} // k + pad: base decode
				}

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
			})
		}
	}
}

// benchKeyCoveredScanTable builds t(k int, pad text) with an index on k: a probe
// on k selects a run of rows, and a projection that includes pad forces a base
// decode. The key values are large so that boxing each decoded int64 into the
// []any row is measured in both paths (Go's small-int cache would otherwise hide
// the row-materialization floor).
func benchKeyCoveredScanTable(b *testing.B, rows int) *table.Table {
	b.Helper()
	data := make([][]any, rows)
	for i := range data {
		data[i] = []any{int64(i%100) + 1_000_000, "pad-" + strconv.Itoa(i)}
	}
	tbl := newSeededTable(b,
		[]string{"k", "pad"},
		[]table.ColumnMeta{
			{Name: "k", TypeID: encoding.TypeInt},
			{Name: "pad", TypeID: encoding.TypeVarchar},
		},
		data,
	)
	registerIndex(b, tbl, 0, "idx_k")
	return tbl
}

// benchOpTable builds a table with n rows of (id int, tag text) for the
// operator benchmarks — the shape the planner feeds the operators.
func benchOpTable(b *testing.B, n int) *table.Table {
	b.Helper()
	data := make([][]any, n)
	for i := range data {
		data[i] = []any{int64(i), "tag-" + strconv.Itoa(i%50)}
	}
	return newSeededTable(b,
		[]string{"id", "tag"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
		data,
	)
}

// BenchmarkEvalExpr isolates the expression evaluator on a representative
// predicate (a column/literal comparison) against a bound tuple. Filter,
// project, and sort keys all route through Eval.
func BenchmarkEvalExpr(b *testing.B) {
	expr := &prql.Binary{
		Op:    token.TokenGte,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.Literal{Value: int64(18), Type: prql.TypeInt},
	}
	ctx := &EvalContext{Tuple: &Tuple{Values: []any{int64(42), "tag-7"}}}

	b.ReportAllocs()
	for b.Loop() {
		v, err := Eval(expr, ctx)
		if err != nil || v == nil {
			b.Fatalf("Eval: v=%v err=%v", v, err)
		}
	}
}

// BenchmarkFilterOperator measures a full pass of the filter operator over a
// 10k-row table, evaluating the predicate per row.
func BenchmarkFilterOperator(b *testing.B) {
	tbl := benchOpTable(b, 10_000)
	pred := &prql.Binary{
		Op:    token.TokenGte,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.Literal{Value: int64(5_000), Type: prql.TypeInt},
	}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		op := NewFilterOperator(NewTableScanOperator("events", tbl), pred, nil)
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

// BenchmarkSortOperator measures sorting a 10k-row table by one key, including
// the materialize-then-sort pass.
func BenchmarkSortOperator(b *testing.B) {
	tbl := benchOpTable(b, 10_000)
	fields := []prql.SortField{
		{Expr: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}, Desc: true},
	}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		op := NewSortOperator(NewTableScanOperator("events", tbl), fields)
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

// BenchmarkLimitOperator measures take/limit over a 10k-row table: the operator
// stops after the limit, so this is the cost of the first N rows plus the
// short-circuit.
func BenchmarkLimitOperator(b *testing.B) {
	tbl := benchOpTable(b, 10_000)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		op := NewLimitOperator(NewTableScanOperator("events", tbl), 10, 0)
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

// benchWideTable builds a 17-column wide text table matching the E2E stations shape.
func benchWideTable(b *testing.B, rows int) *table.Table {
	b.Helper()
	names := []string{
		"stationuuid", "name", "url", "url_resolved", "homepage", "favicon",
		"tags", "country", "countrycode", "language", "codec", "bitrate",
		"votes", "clickcount", "clicktrend", "lastcheckok", "lastchecktime",
	}
	meta := make([]table.ColumnMeta, len(names))
	for i, n := range names {
		meta[i] = table.ColumnMeta{Name: n, TypeID: encoding.TypeVarchar}
	}
	data := make([][]any, rows)
	for i := range data {
		row := make([]any, len(names))
		for j := range row {
			row[j] = fmt.Sprintf("v-%06d-%02d", i, j)
		}
		data[i] = row
	}
	return newSeededTable(b, names, meta, data)
}

func benchScanDrain(b *testing.B, batch bool) {
	b.Helper()
	tbl := benchWideTable(b, 70000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	p := mustResolve(b, `from stations`, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if batch {
			bo := AsBatch(plan)
			if err := bo.Init(ctx); err != nil {
				b.Fatal(err)
			}
			for {
				_, err := bo.NextBatch(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			_ = bo.Close()
			continue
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

// BenchmarkScanRowsDrain drains a wide scan one row at a time through Next.
func BenchmarkScanRowsDrain(b *testing.B) { benchScanDrain(b, false) }

// BenchmarkScanBatchDrain drains the same wide scan one page at a time through
// the batch seam. It is the Phase 2 gate: the batch-aware scan beats the
// per-row path on the scan floor.
func BenchmarkScanBatchDrain(b *testing.B) { benchScanDrain(b, true) }
