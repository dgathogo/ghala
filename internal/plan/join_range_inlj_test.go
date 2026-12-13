package plan_test

import (
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
)

func buildRangeINLJCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "stations",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "clickcount", Type: prql.TypeInt, Nullable: true},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
			{Name: "cat", Type: prql.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable stations: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_stations_clickcount",
			TableName:  "stations",
			RootPageID: page.ID(3),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "clickcount"}},
		},
		{
			Name:       "idx_stations_score",
			TableName:  "stations",
			RootPageID: page.ID(4),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
		{
			Name:       "idx_stations_cat_cc",
			TableName:  "stations",
			RootPageID: page.ID(5),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "cat"}, {ColumnName: "clickcount"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "bounds",
		RootPageID:  page.ID(6),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "lo", Type: prql.TypeInt, Nullable: true},
			{Name: "hi", Type: prql.TypeInt, Nullable: true},
			{Name: "flo", Type: prql.TypeFloat, Nullable: true},
			{Name: "cat", Type: prql.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable bounds: %v", err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return cat
}

func TestPlanJoin_RangeINLJ(t *testing.T) {
	cat := buildRangeINLJCatalog(t)
	statsProvider := func(tbl *catalog.TableDef) (plan.TableStats, bool) {
		switch tbl.Name {
		case "stations":
			return plan.TableStats{RowCount: 5000, LeafPages: 120, Depth: 2}, true
		case "bounds":
			return plan.TableStats{RowCount: 500, LeafPages: 15, Depth: 2}, true
		default:
			return plan.TableStats{}, false
		}
	}
	optsWithStats := plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider}
	optsNoStats := plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}}

	t.Run("pure inequality bounded outer chooses IndexOnlyScan INLJ", func(t *testing.T) {
		q := `from bounds | take 2 | join other=stations (bounds.lo < other.clickcount) | select { bounds.id }`
		p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		inlj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root)
		if !ok {
			t.Fatalf("expected PhysicalIndexNestedLoopJoin, got:\n%s", p.Explain())
		}
		if inlj.Residual != nil {
			t.Fatalf("expected lossless TypeInt inequality residual pruned, got %T", inlj.Residual)
		}
		iscan, ok := inlj.Right.(*plan.PhysicalIndexScan)
		if !ok || iscan.Index.Name != "idx_stations_clickcount" || !iscan.IndexOnly {
			t.Fatalf("expected covering IndexOnlyScan on idx_stations_clickcount, got:\n%s", p.Explain())
		}
		if len(iscan.KeyBounds) != 1 || !iscan.KeyBounds[0].Lower.IsSet || iscan.KeyBounds[0].Lower.Inclusive ||
			iscan.KeyBounds[0].Upper.IsSet {
			t.Fatalf("unexpected KeyBounds on right IndexScan: %+v", iscan.KeyBounds)
		}
	})

	t.Run("clustered PK two-sided range INLJ", func(t *testing.T) {
		q := `from bounds | take 2 | join stations (bounds.lo < stations.id && stations.id <= bounds.hi) | select { bounds.id, stations.id }`
		p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		inlj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root)
		if !ok {
			t.Fatalf("expected PhysicalIndexNestedLoopJoin, got:\n%s", p.Explain())
		}
		if inlj.Residual != nil {
			t.Fatalf("expected lossless two-sided PK range residual pruned, got %T", inlj.Residual)
		}
		tscan, ok := inlj.Right.(*plan.PhysicalTableScan)
		if !ok || tscan.RowKeyRange == nil {
			t.Fatalf("expected TableScan with RowKeyRange, got:\n%s", p.Explain())
		}
		if !tscan.RowKeyRange.Lower.IsSet || tscan.RowKeyRange.Lower.Inclusive ||
			!tscan.RowKeyRange.Upper.IsSet || !tscan.RowKeyRange.Upper.Inclusive {
			t.Fatalf("unexpected RowKeyRange endpoints: %+v", tscan.RowKeyRange)
		}
		if len(inlj.LookupKeys) != 2 {
			t.Fatalf("LookupKeys len = %d, want 2", len(inlj.LookupKeys))
		}
	})

	t.Run("composite index equi prefix plus trailing inequality", func(t *testing.T) {
		q := `from bounds | take 2 | join stations (bounds.cat == stations.cat && bounds.lo < stations.clickcount) | select { bounds.id, stations.clickcount }`
		p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		inlj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root)
		if !ok {
			t.Fatalf("expected PhysicalIndexNestedLoopJoin, got:\n%s", p.Explain())
		}
		if inlj.Residual != nil {
			t.Fatalf("expected lossless composite equi+range residual pruned, got %T", inlj.Residual)
		}
		iscan, ok := inlj.Right.(*plan.PhysicalIndexScan)
		if !ok || iscan.Index.Name != "idx_stations_cat_cc" || len(iscan.KeyBounds) != 2 {
			t.Fatalf("expected 2-bound IndexScan on idx_stations_cat_cc, got:\n%s", p.Explain())
		}
	})

	t.Run("selectivity guard blocks large unfiltered outer pure inequality", func(t *testing.T) {
		q := `from stations | join other=stations (stations.clickcount < other.clickcount) | select { stations.id }`
		for _, opts := range []plan.OptimizeOptions{optsNoStats, optsWithStats} {
			p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), opts)
			if err != nil {
				t.Fatalf("OptimizeQuery: %v", err)
			}
			if _, ok := findNode[*plan.PhysicalNestedLoopJoin](p.Root); !ok {
				t.Fatalf("expected NestedLoopJoin for large unfiltered pure inequality, got:\n%s", p.Explain())
			}
		}
	})

	t.Run("float inequality and duplicate same-side inequalities keep residual", func(t *testing.T) {
		for _, q := range []string{
			`from bounds | take 2 | join stations (bounds.lo < stations.score) | select { bounds.id }`,
			`from bounds | take 2 | join stations (bounds.flo < stations.score) | select { bounds.id }`,
			`from bounds | take 2 | join stations (bounds.lo < stations.clickcount && bounds.hi < stations.clickcount) | select { bounds.id }`,
		} {
			p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", q, err)
			}
			inlj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root)
			if !ok {
				t.Fatalf("expected INLJ for %s, got:\n%s", q, p.Explain())
			}
			if inlj.Residual == nil {
				t.Fatalf("expected Residual to remain non-nil for %s:\n%s", q, p.Explain())
			}
		}
	})

	t.Run("join side restrictions", func(t *testing.T) {
		for _, side := range []string{"left", "semi", "anti"} {
			q := `from bounds | take 2 | join side:` + side + ` stations (bounds.lo < stations.clickcount) | select { bounds.id }`
			p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", side, err)
			}
			if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root); !ok {
				t.Fatalf("expected INLJ for side:%s, got:\n%s", side, p.Explain())
			}
		}
		for _, side := range []string{"right", "full"} {
			q := `from bounds | take 2 | join side:` + side + ` stations (bounds.lo < stations.clickcount) | select { bounds.id }`
			p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), optsWithStats)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", side, err)
			}
			if _, ok := findNode[*plan.PhysicalNestedLoopJoin](p.Root); !ok {
				t.Fatalf("expected NestedLoopJoin for side:%s, got:\n%s", side, p.Explain())
			}
		}
	})

	t.Run("empty inner table prepared stats with selective outer keeps INLJ", func(t *testing.T) {
		emptyStats := func(tbl *catalog.TableDef) (plan.TableStats, bool) {
			if tbl.Name == "stations" {
				return plan.TableStats{RowCount: 0, LeafPages: 1, Depth: 1}, true
			}
			return plan.TableStats{RowCount: 500, LeafPages: 15, Depth: 2}, true
		}
		q := `from bounds | take 2 | join side:left stations (bounds.lo < stations.clickcount) | select { bounds.id }`
		p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), plan.OptimizeOptions{
			Catalog: cat, Folder: execFolder{}, Stats: emptyStats,
		})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](p.Root); !ok {
			t.Fatalf("expected INLJ on empty inner table with take 2 outer, got:\n%s", p.Explain())
		}
	})
}
