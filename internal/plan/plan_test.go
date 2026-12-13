package plan_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

type execFolder struct{}

func (execFolder) FoldConst(expr prql.Expr) (record.Value, bool, error) {
	return exec.FoldConstant(expr)
}

func buildTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "age", Type: prql.TypeInt, Nullable: false},
			{Name: "avatar", Type: prql.TypeBlob, Nullable: true},
			{Name: "email", Type: prql.TypeText, Nullable: false, Unique: true},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
		},
	})
	if err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_email",
		TableName:  "users",
		RootPageID: page.ID(3),
		Unique:     true,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "email"}},
	}); err != nil {
		t.Fatalf("AddIndex email: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org_age",
		TableName:  "users",
		RootPageID: page.ID(4),
		Unique:     false,
		Keys: []catalog.IndexKeyDef{
			{ColumnName: "org_id"},
			{ColumnName: "age"},
		},
	}); err != nil {
		t.Fatalf("AddIndex org_age: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  page.ID(5),
		ClusteredPK: false,
		PKColumns:   []string{"tenant", "code"},
		Columns: []catalog.ColumnDef{
			{Name: "tenant", Type: prql.TypeText, Nullable: false},
			{Name: "code", Type: prql.TypeInt, Nullable: false},
			{Name: "payload", Type: prql.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable items: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:        "idx_items_pk",
		TableName:   "items",
		RootPageID:  page.ID(6),
		Unique:      true,
		IsPKBacking: true,
		Keys: []catalog.IndexKeyDef{
			{ColumnName: "tenant"},
			{ColumnName: "code"},
		},
	}); err != nil {
		t.Fatalf("AddIndex items pk: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}
	return cat
}

func compilePipeline(t *testing.T, cat *catalog.Catalog, query string) *prql.Pipeline {
	t.Helper()
	p, err := prql.CompileQuery(query, cat)
	if err != nil {
		t.Fatalf("CompileQuery(%q): %v", query, err)
	}
	return p
}

func findScan(node plan.PhysicalNode) plan.PhysicalNode {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *plan.PhysicalTableScan,
		*plan.PhysicalIndexScan,
		*plan.PhysicalVirtualScan,
		*plan.PhysicalValues,
		*plan.PhysicalEmpty:
		return n
	default:
		for _, ch := range n.Children() {
			if found := findScan(ch); found != nil {
				return found
			}
		}
		return nil
	}
}

func TestOptimizeQuery_NilAndUnsupported(t *testing.T) {
	cat := buildTestCatalog(t)
	if _, err := plan.OptimizeQuery(nil, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrInvalidPlan) {
		t.Fatalf("nil pipeline err = %v, want ErrInvalidPlan", err)
	}

	pUsers := compilePipeline(t, cat, `from users | select { id }`)
	if _, err := plan.OptimizeQuery(pUsers, plan.OptimizeOptions{Catalog: nil}); !errors.Is(err, plan.ErrInvalidPlan) {
		t.Fatalf("nil catalog for base table err = %v, want ErrInvalidPlan", err)
	}

	// Cyclic subquery pointer guard.
	cyclic := &prql.Pipeline{}
	cyclic.Subquery = cyclic
	if _, err := plan.OptimizeQuery(cyclic, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrCyclicPlan) {
		t.Fatalf("cyclic pipeline err = %v, want ErrCyclicPlan", err)
	}

	// Unsupported group body / non-base-table search transforms.
	unsupportedQueries := []string{
		`from users | group { org_id } (take 1)`,
		`from users | aggregate { n = count } | search "hello"`,
	}
	for _, q := range unsupportedQueries {
		p := compilePipeline(t, cat, q)
		if _, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrUnsupported) {
			t.Errorf("%q: err = %v, want ErrUnsupported", q, err)
		}
	}
}

func TestOptimizeQuery_VirtualTablePushdownAndPruning(t *testing.T) {
	// Virtual tables work even with Catalog == nil.
	p, err := prql.CompileQuery(
		`from information_schema.columns | select { table_name, column_name, data_type } | filter table_name == "users"`,
		catalog.NewEmptyCatalog(1, 1),
	)
	if err != nil {
		t.Fatalf("CompileQuery: %v", err)
	}
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	vscan, ok := findScan(phys.Root).(*plan.PhysicalVirtualScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalVirtualScan\n%s", findScan(phys.Root), phys.Explain())
	}
	// table_name=0, column_name=1, data_type=3.
	wantCols := []uint16{0, 1, 3}
	if !slices.Equal(vscan.ProjectedCols, wantCols) {
		t.Fatalf("VirtualScan.ProjectedCols = %v, want %v", vscan.ProjectedCols, wantCols)
	}
	// Filter pushed below Project onto VirtualScan, identity Project elided, and ref reindexed!
	flt, ok := phys.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("root = %T, want *PhysicalFilter\n%s", phys.Root, phys.Explain())
	}
	bin, ok := flt.Predicate.(*prql.Binary)
	if !ok {
		t.Fatalf("predicate = %T, want *prql.Binary", flt.Predicate)
	}
	ref, ok := bin.Left.(*prql.ColumnRef)
	if !ok || ref.Index != 0 {
		t.Fatalf("reindexed filter ref = %#v, want Index 0", bin.Left)
	}

	// Also verify information_schema.tables works with nil Catalog.
	pTables, err := prql.CompileQuery(
		`from information_schema.tables | filter column_count > 2 | select { table_name }`,
		catalog.NewEmptyCatalog(1, 1),
	)
	if err != nil {
		t.Fatalf("CompileQuery tables: %v", err)
	}
	physTables, err := plan.OptimizeQuery(pTables, plan.OptimizeOptions{})
	if err != nil {
		t.Fatalf("OptimizeQuery tables: %v", err)
	}
	vscanTables, ok := findScan(physTables.Root).(*plan.PhysicalVirtualScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalVirtualScan", findScan(physTables.Root))
	}
	// table_name=0, column_count=4.
	if !slices.Equal(vscanTables.ProjectedCols, []uint16{0, 4}) {
		t.Fatalf("tables ProjectedCols = %v, want [0 4]", vscanTables.ProjectedCols)
	}
}

func TestOptimizeQuery_InlineValuesAndSubqueryFlattening(t *testing.T) {
	cat := buildTestCatalog(t)
	p := compilePipeline(t, cat, `from [{ a = 1, b = "x" }, { a = 2, b = "y" }] | filter a > 1 | select { b }`)
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery values: %v", err)
	}
	valNode, ok := findScan(phys.Root).(*plan.PhysicalValues)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalValues", findScan(phys.Root))
	}
	if len(valNode.Rows) != 2 {
		t.Fatalf("Values rows = %d, want 2", len(valNode.Rows))
	}
	if len(phys.Schema) != 1 || phys.Schema[0].Name != "b" {
		t.Fatalf("Schema = %+v, want [b]", phys.Schema)
	}

	// Single-table CTE / subquery flattening pushes filter onto underlying scan.
	subP := compilePipeline(t, cat, `
		let active = (from users | select { id, name = email, bio })
		from active | filter id == 42 | select { name }
	`)
	subPhys, err := plan.OptimizeQuery(subP, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery subquery: %v", err)
	}
	tscan, ok := findScan(subPhys.Root).(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalTableScan\n%s", findScan(subPhys.Root), subPhys.Explain())
	}
	if tscan.RowKeyRange == nil || !tscan.RowKeyRange.IsExact || tscan.RowKeyRange.Lower.Value.Int64() != 42 {
		t.Fatalf("expected exact PK range 42 pushed through subquery, got %+v", tscan.RowKeyRange)
	}
	// Only email (col 4) is needed in output; bio (col 1) and id (col 0, subsumed by PK!) are pruned!
	if !slices.Equal(tscan.ProjectedCols, []uint16{4}) {
		t.Fatalf("ProjectedCols = %v, want [4] (email only, bio TOAST skipped)", tscan.ProjectedCols)
	}
}

func TestOptimizeQuery_ToastSkippingColumnPruning(t *testing.T) {
	cat := buildTestCatalog(t)
	// bio (col 1) and avatar (col 3) are variable-length TOAST-eligible columns.
	// Query selects only id (0) and filters age (2) > 10 (sorted by PK id so TableScan is used).
	p := compilePipeline(t, cat, `from users | filter age > 10 | sort { id } | select { id }`)
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	tscan, ok := findScan(phys.Root).(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalTableScan", findScan(phys.Root))
	}
	if !slices.Equal(tscan.ProjectedCols, []uint16{0, 2}) {
		t.Fatalf("ProjectedCols = %v, want [0 2] (excluding TOAST cols 1 and 3)", tscan.ProjectedCols)
	}
	// Reindexed filter must reference age at chunk index 1.
	proj := phys.Root.(*plan.PhysicalProject)
	flt := proj.Input.(*plan.PhysicalFilter)
	bin := flt.Predicate.(*prql.Binary)
	if ref := bin.Left.(*prql.ColumnRef); ref.Index != 1 {
		t.Fatalf("reindexed age ref.Index = %d, want 1", ref.Index)
	}
	if ref := proj.Exprs[0].(*prql.ColumnRef); ref.Index != 0 {
		t.Fatalf("reindexed select id ref.Index = %d, want 0", ref.Index)
	}

	// Zero-column projection (e.g. select { one = 1 } sorted by PK) keeps empty ProjectedCols cleanly.
	pZero := compilePipeline(t, cat, `from users | sort { id } | select { one = 1 }`)
	physZero, err := plan.OptimizeQuery(pZero, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery zero-col: %v", err)
	}
	tscanZero, ok := findScan(physZero.Root).(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalTableScan", findScan(physZero.Root))
	}
	if len(tscanZero.ProjectedCols) != 0 {
		t.Fatalf("zero-col ProjectedCols = %v, want empty", tscanZero.ProjectedCols)
	}
}

func TestOptimizeQuery_ConstantFoldingAndContradictions(t *testing.T) {
	cat := buildTestCatalog(t)
	cases := []struct {
		name  string
		query string
	}{
		{"false_literal", `from users | filter false`},
		{"folded_false", `from users | filter (1 + 2 == 4)`},
		{"null_literal", `from users | filter null`},
		{"contradictory_int_bounds", `from users | filter (age > 10 && age < 5)`},
		{"contradictory_pk_bounds", `from users | filter (id >= 10 && id < 10)`},
		{"non_int_float_eq_pk", `from users | filter id == 5.5`},
		{"non_null_col_is_null", `from users | filter id == null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := compilePipeline(t, cat, tc.query)
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			if _, ok := phys.Root.(*plan.PhysicalEmpty); !ok {
				t.Fatalf("%s: root = %T, want *PhysicalEmpty\n%s", tc.name, phys.Root, phys.Explain())
			}
		})
	}

	// Tautology (true) filter is eliminated, and folded constant in filter is simplified.
	pTrue := compilePipeline(t, cat, `from users | filter (1 + 1 == 2 && age > (5 + 5)) | select { id }`)
	physTrue, err := plan.OptimizeQuery(pTrue, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery tautology: %v", err)
	}
	proj := physTrue.Root.(*plan.PhysicalProject)
	flt, ok := proj.Input.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("proj.Input = %T, want *PhysicalFilter", proj.Input)
	}
	bin := flt.Predicate.(*prql.Binary)
	lit, ok := bin.Right.(*prql.Literal)
	if !ok || lit.Value != int64(10) {
		t.Fatalf("folded RHS = %#v, want int64(10)", bin.Right)
	}
}

func TestOptimizeQuery_ClusteredPKAndSecondaryIndexBounds(t *testing.T) {
	cat := buildTestCatalog(t)

	// 1. Clustered PK exact float 5.0 -> Exact(5), fully subsumed (no Filter node).
	pExact := compilePipeline(t, cat, `from users | filter id == 5.0 | select { id, age }`)
	physExact, err := plan.OptimizeQuery(pExact, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("exact PK: %v", err)
	}
	tscan, ok := physExact.Root.(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf(
			"root = %T, want *PhysicalTableScan (filter subsumed, identity project elided)\n%s",
			physExact.Root,
			physExact.Explain(),
		)
	}
	if tscan.RowKeyRange == nil || !tscan.RowKeyRange.IsExact || tscan.RowKeyRange.Lower.Value.Int64() != 5 {
		t.Fatalf("RowKeyRange = %+v, want Exact(5)", tscan.RowKeyRange)
	}

	// 2. Clustered PK range: id >= 10 && id < 20 -> [10, 19] inclusive, subsumed.
	pRange := compilePipeline(t, cat, `from users | filter (id >= 10 && id < 20) | select { age }`)
	physRange, err := plan.OptimizeQuery(pRange, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("range PK: %v", err)
	}
	// Subsumed filter + identity project elided -> root is PhysicalTableScan directly!
	tscanRange, ok := physRange.Root.(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf(
			"root = %T, want *PhysicalTableScan (filter subsumed, identity project elided)\n%s",
			physRange.Root,
			physRange.Explain(),
		)
	}
	if tscanRange.RowKeyRange == nil ||
		tscanRange.RowKeyRange.Lower.Value.Int64() != 10 ||
		tscanRange.RowKeyRange.Upper.Value.Int64() != 19 ||
		!tscanRange.RowKeyRange.Lower.Inclusive || !tscanRange.RowKeyRange.Upper.Inclusive {
		t.Fatalf("RowKeyRange = %+v, want [10, 19] inclusive", tscanRange.RowKeyRange)
	}
	if !slices.Equal(tscanRange.ProjectedCols, []uint16{2}) {
		t.Fatalf("ProjectedCols = %v, want [2] (age only)", tscanRange.ProjectedCols)
	}

	// 3. Secondary composite index prefix + range + residual filter.
	pIdx := compilePipeline(
		t,
		cat,
		`from users | filter (org_id == 7 && age >= 10 && age < 20 && bio != "bot") | select { id }`,
	)
	physIdx, err := plan.OptimizeQuery(pIdx, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("composite index: %v", err)
	}
	iscan, ok := findScan(physIdx.Root).(*plan.PhysicalIndexScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalIndexScan\n%s", findScan(physIdx.Root), physIdx.Explain())
	}
	if iscan.Index == nil || iscan.Index.Name != "idx_users_org_age" {
		t.Fatalf("Index = %v, want idx_users_org_age", iscan.Index)
	}
	if len(iscan.KeyBounds) != 2 || !iscan.KeyBounds[0].IsExact ||
		iscan.KeyBounds[0].Lower.Value.Int64() != 7 ||
		iscan.KeyBounds[1].Lower.Value.Int64() != 10 ||
		iscan.KeyBounds[1].Upper.Value.Int64() != 19 {
		t.Fatalf("KeyBounds = %+v, want [org_id=7, age=[10..19]]", iscan.KeyBounds)
	}
	// Residual filter must retain bio != "bot" and prune avatar!
	projIdx := physIdx.Root.(*plan.PhysicalProject)
	fltIdx, ok := projIdx.Input.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("expected residual PhysicalFilter for bio != 'bot', got %T", projIdx.Input)
	}
	if !slices.Equal(iscan.ProjectedCols, []uint16{0, 1}) {
		t.Fatalf("ProjectedCols = %v, want [0 1] (id, bio)", iscan.ProjectedCols)
	}
	_ = fltIdx

	// 4. Parameterized bound on TypeInt PK: id == $1 stores BoundEndpoint.Expr and safely elides PhysicalFilter.
	pParam := compilePipeline(t, cat, `from users | filter id == $1 | select { email }`)
	physParam, err := plan.OptimizeQuery(pParam, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("param PK: %v", err)
	}
	tscanParam, ok := physParam.Root.(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf("root = %T, want *plan.PhysicalTableScan (param Filter and identity Project elided)\n%s",
			physParam.Root, physParam.Explain())
	}
	if tscanParam.RowKeyRange == nil || !tscanParam.RowKeyRange.IsExact || tscanParam.RowKeyRange.Lower.Expr == nil {
		t.Fatalf("RowKeyRange = %+v, want parameterized BoundEndpoint.Expr", tscanParam.RowKeyRange)
	}
}

func TestOptimizeQuery_SortEliminationTopNAndLimit(t *testing.T) {
	cat := buildTestCatalog(t)

	// 1. Sort matching clustered PK order is eliminated.
	pSortPK := compilePipeline(t, cat, `from users | sort id | select { id, age }`)
	physSortPK, err := plan.OptimizeQuery(pSortPK, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("sort PK: %v", err)
	}
	if _, ok := physSortPK.Root.(*plan.PhysicalTableScan); !ok {
		t.Fatalf("root = %T, want *PhysicalTableScan (Sort eliminated)\n%s", physSortPK.Root, physSortPK.Explain())
	}

	// 2. Reverse Sort matching clustered PK DESC sets Reverse=true and eliminates Sort.
	pSortPKDesc := compilePipeline(t, cat, `from users | sort {-id} | take 5 | select { id }`)
	physSortPKDesc, err := plan.OptimizeQuery(pSortPKDesc, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("sort PK desc: %v", err)
	}
	lim, ok := physSortPKDesc.Root.(*plan.PhysicalLimit)
	if !ok || lim.Limit != 5 || lim.Offset != 0 || !lim.HasLimit {
		t.Fatalf("root = %#v, want PhysicalLimit(offset=0, limit=5)", physSortPKDesc.Root)
	}
	tscanDesc, ok := lim.Input.(*plan.PhysicalTableScan)
	if !ok || !tscanDesc.Reverse {
		t.Fatalf("expected Reverse TableScan, got %#v", lim.Input)
	}

	// 3. Sort + Take on unindexed column fuses into PhysicalTopN.
	pTopN := compilePipeline(t, cat, `from users | sort age | take 3..8 | select { id, age }`)
	physTopN, err := plan.OptimizeQuery(pTopN, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("topN: %v", err)
	}
	topN, ok := physTopN.Root.(*plan.PhysicalTopN)
	if !ok {
		t.Fatalf("root = %T, want *PhysicalTopN\n%s", physTopN.Root, physTopN.Explain())
	}
	if topN.Offset != 2 || topN.Limit != 6 {
		t.Fatalf("TopN = (offset=%d, limit=%d), want (2, 6)", topN.Offset, topN.Limit)
	}

	// 4. Take(0) optimizes to PhysicalEmpty.
	pTake0 := compilePipeline(t, cat, `from users | take 0 | select { id }`)
	physTake0, err := plan.OptimizeQuery(pTake0, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("take 0: %v", err)
	}
	if _, ok := physTake0.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("take 0 root = %T, want *PhysicalEmpty", physTake0.Root)
	}

	// 5. Explain & Analyze flags are propagated and Explain() is deterministic.
	pExplain := compilePipeline(t, cat, `explain analyze from users | sort age | take 5 | select { id }`)
	physExplain, err := plan.OptimizeQuery(pExplain, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("explain analyze: %v", err)
	}
	if !physExplain.IsExplain || !physExplain.IsAnalyze {
		t.Fatalf("flags = (%v, %v), want (true, true)", physExplain.IsExplain, physExplain.IsAnalyze)
	}
	if !strings.Contains(physExplain.Explain(), "TopN") {
		t.Fatalf("Explain() = %q, want TopN", physExplain.Explain())
	}
}

func TestOptimizeQuery_ExtendedPassesAndConcurrency(t *testing.T) {
	cat := buildTestCatalog(t)

	// 1. Float boundary narrowing: id > 5.2 && id < 9.8 -> [6, 9] inclusive, subsumed.
	pFloat := compilePipeline(t, cat, `from users | filter (id > 5.2 && id < 9.8) | select { id }`)
	physFloat, err := plan.OptimizeQuery(pFloat, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("float bound: %v", err)
	}
	tsFloat, ok := physFloat.Root.(*plan.PhysicalTableScan)
	if !ok || tsFloat.RowKeyRange == nil ||
		tsFloat.RowKeyRange.Lower.Value.Int64() != 6 ||
		tsFloat.RowKeyRange.Upper.Value.Int64() != 9 {
		t.Fatalf("float bound plan = %s, want TableScan [6, 9]", physFloat.Explain())
	}

	// 2. Derive splits pass-through predicate (pushed to PK) from computed predicate (kept above Derive).
	pDerive := compilePipeline(
		t,
		cat,
		`from users | derive { double_age = age * 2 } | filter (id == 1 && double_age > 20) | select { id, double_age }`,
	)
	physDerive, err := plan.OptimizeQuery(pDerive, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("derive pushdown: %v", err)
	}
	tsDerive, ok := findScan(physDerive.Root).(*plan.PhysicalTableScan)
	if !ok || tsDerive.RowKeyRange == nil || !tsDerive.RowKeyRange.IsExact ||
		tsDerive.RowKeyRange.Lower.Value.Int64() != 1 {
		t.Fatalf("expected id == 1 pushed to TableScan, got\n%s", physDerive.Explain())
	}
	if !slices.Equal(tsDerive.ProjectedCols, []uint16{0, 2}) {
		t.Fatalf("ProjectedCols = %v, want [0 2] (id, age)", tsDerive.ProjectedCols)
	}

	// 3. Composite index prefix equality + Sort elimination on trailing key column.
	pIdxSort := compilePipeline(t, cat, `from users | filter org_id == 3 | sort age | take 5 | select { id, age }`)
	physIdxSort, err := plan.OptimizeQuery(pIdxSort, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("composite index sort elim: %v", err)
	}
	lim, ok := physIdxSort.Root.(*plan.PhysicalLimit)
	if !ok || lim.Limit != 5 {
		t.Fatalf("root = %T, want PhysicalLimit(5) (Sort eliminated)\n%s", physIdxSort.Root, physIdxSort.Explain())
	}
	if _, ok := lim.Input.(*plan.PhysicalIndexScan); !ok {
		t.Fatalf("lim.Input = %T, want PhysicalIndexScan\n%s", lim.Input, physIdxSort.Explain())
	}

	// 4. Non-clustered PK table uses PK-backing unique index for point lookup.
	pItems := compilePipeline(t, cat, `from items | filter (tenant == "acme" && code == 42) | select { payload }`)
	physItems, err := plan.OptimizeQuery(pItems, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("items pk: %v", err)
	}
	isItems, ok := physItems.Root.(*plan.PhysicalIndexScan)
	if !ok || isItems.Index == nil || isItems.Index.Name != "idx_items_pk" {
		t.Fatalf("items root = %T (%s), want PhysicalIndexScan(idx_items_pk)", physItems.Root, physItems.Explain())
	}
	if len(isItems.KeyBounds) != 2 || !isItems.KeyBounds[0].IsExact || !isItems.KeyBounds[1].IsExact {
		t.Fatalf("items KeyBounds = %+v, want 2 exact bounds", isItems.KeyBounds)
	}

	// 5. Sort elimination through Project alias + open-ended take 3.. + std.in range.
	pAlias := compilePipeline(
		t,
		cat,
		`from users | filter (id | in 10..20) | select { uid = id, age } | sort uid | take 3..`,
	)
	physAlias, err := plan.OptimizeQuery(pAlias, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("alias sort + take: %v", err)
	}
	limAlias, ok := physAlias.Root.(*plan.PhysicalLimit)
	if !ok || limAlias.Offset != 2 || limAlias.HasLimit {
		t.Fatalf("open-ended limit = %#v, want offset=2, hasLimit=false", physAlias.Root)
	}
	tsAlias, ok := findScan(physAlias.Root).(*plan.PhysicalTableScan)
	if !ok || tsAlias.RowKeyRange == nil || tsAlias.RowKeyRange.Lower.Value.Int64() != 10 ||
		tsAlias.RowKeyRange.Upper.Value.Int64() != 20 {
		t.Fatalf("std.in range not pushed to PK: %s", physAlias.Explain())
	}

	// 6. Missing table returns ErrNotFound / catalog.ErrNotFound.
	if _, err := plan.OptimizeQuery(
		&prql.Pipeline{Source: "missing_tbl"},
		plan.OptimizeOptions{Catalog: cat},
	); !errors.Is(err, plan.ErrNotFound) ||
		!errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("missing table err = %v, want ErrNotFound & catalog.ErrNotFound", err)
	}

	// 7. Concurrent planning over shared immutable Catalog & Pipeline under -race.
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			_, err := plan.OptimizeQuery(pDerive, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent OptimizeQuery: %v", err)
		}
	}
}

func TestOptimizeQuery_EdgeCasesAndExplain(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		Name: "Role",
		Members: []prql.EnumMember{
			{Name: "guest", Value: 0},
			{Name: "admin", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "events",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "d", Type: prql.TypeDate, Nullable: false},
			{Name: "tm", Type: prql.TypeTime, Nullable: false},
			{Name: "ts", Type: prql.TypeTimestamp, Nullable: false},
			{Name: "role", Type: prql.TypeEnum, TypeName: "Role", Nullable: false},
			{Name: "raw", Type: prql.TypeBlob, Nullable: true},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{Name: "idx_d", TableName: "events", RootPageID: page.ID(3), Keys: []catalog.IndexKeyDef{{ColumnName: "d"}}},
		{Name: "idx_tm", TableName: "events", RootPageID: page.ID(4), Keys: []catalog.IndexKeyDef{{ColumnName: "tm"}}},
		{Name: "idx_ts", TableName: "events", RootPageID: page.ID(5), Keys: []catalog.IndexKeyDef{{ColumnName: "ts"}}},
		{Name: "idx_role", TableName: "events", RootPageID: page.ID(6), Keys: []catalog.IndexKeyDef{{ColumnName: "role"}}},
		{Name: "idx_score", TableName: "events", RootPageID: page.ID(7), Keys: []catalog.IndexKeyDef{{ColumnName: "score"}}},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "docs",
		RootPageID:  page.ID(9),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "body", Type: prql.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable docs: %v", err)
	}
	if err := b.AddTextIndex(catalog.TextIndexDef{
		Name:       "fts_docs",
		TableName:  "docs",
		RootPageID: page.ID(10),
		Columns:    []string{"body"},
		Tokenizer:  "words",
	}); err != nil {
		t.Fatalf("AddTextIndex docs: %v", err)
	}
	viewPipe := compilePipeline(t, buildTestCatalog(t), `from users | select { id }`)
	_ = viewPipe
	if err := b.AddView(catalog.ViewDef{
		Name:           "v_docs",
		CanonicalQuery: "from docs | select { id }",
		Columns:        []prql.Column{{Name: "id", Type: prql.TypeInt}},
	}); err != nil {
		t.Fatalf("AddView: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// View expands cleanly and SearchTransform on table with text index produces PhysicalFTSSearch.
	if physView, err := plan.OptimizeQuery(
		&prql.Pipeline{Source: "v_docs"},
		plan.OptimizeOptions{Catalog: cat},
	); err != nil {
		t.Fatalf("view err = %v, want nil", err)
	} else if findScan(physView.Root) == nil {
		t.Fatalf("expected scan under expanded view")
	}
	pSearch := compilePipeline(t, cat, `from docs | search "hello"`)
	if physSearch, err := plan.OptimizeQuery(pSearch, plan.OptimizeOptions{Catalog: cat}); err != nil {
		t.Fatalf("search err = %v, want nil", err)
	} else if !strings.Contains(physSearch.Explain(), "FTSSearch(") {
		t.Fatalf("expected FTSSearch in explain, got:\n%s", physSearch.Explain())
	}

	// Temporal, Enum, Flipped comparison, OR simplification, Sequential Derive, Limit composition.
	queries := []string{
		`from events | filter (@2026-01-01 <= d && d <= @2026-12-31) | select { id }`,
		`from events | filter (tm >= @12:00:00 && tm < @18:00:00) | select { id }`,
		`from events | filter ts >= @2026-01-01T00:00:00Z | select { id }`,
		`from events | filter role == Role.admin | select { id }`,
		`from events | filter (5 == id || false) | select { id }`,
		`from events | filter (true || id == 5) | select { id }`,
		`from events | filter (score > 1.0 && score < 9007199254740993) | select { id }`,
		`from events | filter (score == 9007199254740993) | select { id }`,
		`from events | filter (id != null && !(false)) | derive { x = id + 1, y = x * 2, label = f"id={y}", tag = case [y > 10 => "hi", true => "lo"] } | sort y | take 10 | take 2..5`,
		`from events | take $1`,
		`from events | sort {-score} | select { id, score }`,
		`from events | filter (raw == x"deadbeef") | select { id }`,
		`from [{ a = 1, b = 2 }, { a = 3, b = 4 }] | select { one = 1 }`,
	}
	for _, q := range queries {
		p := compilePipeline(t, cat, q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if phys.String() == "" || phys.Explain() != phys.String() {
			t.Fatalf("Explain mismatch for %q", q)
		}
	}

	// Verify 5 == id flipped to PK exact bound 5.
	pFlip := compilePipeline(t, cat, `from events | filter (5 == id && !(false)) | select { id }`)
	physFlip, err := plan.OptimizeQuery(pFlip, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("flip: %v", err)
	}
	tsFlip, ok := physFlip.Root.(*plan.PhysicalTableScan)
	if !ok || tsFlip.RowKeyRange == nil || !tsFlip.RowKeyRange.IsExact || tsFlip.RowKeyRange.Lower.Value.Int64() != 5 {
		t.Fatalf("flipped 5 == id plan = %s, want exact PK=5", physFlip.Explain())
	}

	// Verify score == 9007199254740993 (not exactly representable in float64) -> PhysicalEmpty!
	pInexact := compilePipeline(t, cat, `from events | filter score == 9007199254740993`)
	physInexact, err := plan.OptimizeQuery(pInexact, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("inexact float eq: %v", err)
	}
	if _, ok := physInexact.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("inexact float eq root = %T, want PhysicalEmpty", physInexact.Root)
	}

	// Verify Limit composition: take 10 | take 3..8 -> offset=2, limit=6.
	pLim := compilePipeline(t, cat, `from events | take 10 | take 3..8 | select { id }`)
	physLim, err := plan.OptimizeQuery(pLim, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("composed limit: %v", err)
	}
	limNode, ok := physLim.Root.(*plan.PhysicalLimit)
	if !ok || limNode.Offset != 2 || limNode.Limit != 6 || !limNode.HasLimit {
		t.Fatalf("composed limit = %#v, want offset=2 limit=6", physLim.Root)
	}

	// Verify sequential derive produced chained PhysicalProjects & preserved RowRef/Case/FString/Explain.
	pSeq := compilePipeline(
		t,
		cat,
		`from events | derive { x = id + 1, y = x * 2, s = f"{y}", c = case [y > 5 => 1, true => 0] } | sort {-y}`,
	)
	physSeq, err := plan.OptimizeQuery(pSeq, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("seq derive: %v", err)
	}
	sortNode, ok := physSeq.Root.(*plan.PhysicalSort)
	if !ok || len(sortNode.Children()) != 1 || len(sortNode.Schema()) == 0 {
		t.Fatalf("seq derive root = %T", physSeq.Root)
	}
}

func TestOptimizeQuery_LiteralsWithoutFolderAndNodeTraits(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "logs",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "d", Type: prql.TypeDate, Nullable: false},
			{Name: "tm", Type: prql.TypeTime, Nullable: false},
			{Name: "ts", Type: prql.TypeTimestamp, Nullable: false},
			{Name: "uid", Type: prql.TypeUUID, Nullable: false},
			{Name: "note", Type: prql.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	for _, col := range []string{"d", "tm", "ts", "uid"} {
		if err := b.AddIndex(catalog.IndexDef{
			Name:       "idx_" + col,
			TableName:  "logs",
			RootPageID: page.ID(3),
			Keys:       []catalog.IndexKeyDef{{ColumnName: col}},
		}); err != nil {
			t.Fatalf("AddIndex %s: %v", col, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Temporal bounds without ConstantFolder.
	temporalQueries := []struct {
		q       string
		idxName string
	}{
		{`from logs | filter (d >= @2026-01-01 && d <= @2026-12-31) | select { id }`, "idx_d"},
		{`from logs | filter (tm >= @08:30 && tm < @17:00:00) | select { id }`, "idx_tm"},
		{`from logs | filter (ts >= @2026-01-01T00:00:00Z && ts < @2026-02-01T00:00:00Z) | select { id }`, "idx_ts"},
	}
	for _, tc := range temporalQueries {
		p := compilePipeline(t, cat, tc.q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", tc.q, err)
		}
		is, ok := phys.Root.(*plan.PhysicalIndexScan)
		if !ok || is.Index == nil || is.Index.Name != tc.idxName {
			t.Fatalf("%q: root = %T (%s), want IndexScan(%s)", tc.q, phys.Root, phys.Explain(), tc.idxName)
		}
	}

	// Contradictory date range -> PhysicalEmpty.
	pEmptyDate := compilePipeline(t, cat, `from logs | filter (d > @2026-12-31 && d < @2026-01-01)`)
	physEmptyDate, err := plan.OptimizeQuery(pEmptyDate, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("empty date: %v", err)
	}
	if _, ok := physEmptyDate.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("empty date root = %T, want PhysicalEmpty", physEmptyDate.Root)
	}

	// Contradiction on VirtualScan and Values -> PhysicalEmpty.
	pVirtEmpty := compilePipeline(
		t,
		cat,
		`from information_schema.tables | filter (column_count > 10 && column_count < 5)`,
	)
	physVirtEmpty, err := plan.OptimizeQuery(pVirtEmpty, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("virt empty: %v", err)
	}
	if _, ok := physVirtEmpty.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("virt empty root = %T, want PhysicalEmpty", physVirtEmpty.Root)
	}

	pValEmpty := compilePipeline(t, cat, `from [{ x = 1 }, { x = 2 }] | filter (x > 5 && x < 2)`)
	physValEmpty, err := plan.OptimizeQuery(pValEmpty, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("values empty: %v", err)
	}
	if _, ok := physValEmpty.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("values empty root = %T, want PhysicalEmpty", physValEmpty.Root)
	}

	// RowRef, Case, Array, FString, Tuple through Project & Filter pushdown.
	pComplex := compilePipeline(
		t,
		cat,
		`from logs | select { id, note, arr = [1, 2], tup = { a = id }, s = f"{note}", c = case [id > 1 => 10, true => 0] } | filter (id > 0 && (id | in [1, 2]))`,
	)
	physComplex, err := plan.OptimizeQuery(pComplex, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("complex expr: %v", err)
	}
	if physComplex.Explain() == "" {
		t.Fatalf("expected non-empty Explain")
	}

	// Negative / inverted take range -> PhysicalEmpty.
	pTakeInv := compilePipeline(t, cat, `from logs | take 5..3 | select { id }`)
	physTakeInv, err := plan.OptimizeQuery(pTakeInv, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("take 5..3: %v", err)
	}
	if _, ok := physTakeInv.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("take 5..3 root = %T, want PhysicalEmpty", physTakeInv.Root)
	}

	// UUID literal bound directly via IR.
	pUUID := &prql.Pipeline{
		Source: "logs",
		Transforms: []prql.Transform{
			&prql.Filter{
				Predicate: &prql.Binary{
					Op:    token.TokenEq,
					Left:  &prql.ColumnRef{Index: 4, Name: "uid", Type: prql.TypeUUID},
					Right: &prql.Literal{Value: "00112233-4455-6677-8899-aabbccddeeff", Type: prql.TypeUUID},
					Type:  prql.TypeBool,
				},
			},
		},
	}
	physUUID, err := plan.OptimizeQuery(pUUID, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("uuid bound: %v", err)
	}
	isUUID, ok := physUUID.Root.(*plan.PhysicalIndexScan)
	if !ok || isUUID.Index == nil || isUUID.Index.Name != "idx_uid" || !isUUID.KeyBounds[0].IsExact {
		t.Fatalf("uuid root = %T (%s), want exact IndexScan(idx_uid)", physUUID.Root, physUUID.Explain())
	}
}

type stubFolder struct {
	fn func(prql.Expr) (record.Value, bool, error)
}

func (s stubFolder) FoldConst(expr prql.Expr) (record.Value, bool, error) {
	return s.fn(expr)
}

func TestOptimizeQuery_RegressionGuards(t *testing.T) {
	cat := buildTestCatalog(t)

	// 1. std.in with non-static/parameterized upper bound must retain residual filter.
	t.Run("std_in_partial", func(t *testing.T) {
		for _, q := range []string{
			`from users | filter (id | in 10..age) | select { id }`,
			`from users | filter (id | in 10..$1) | select { id }`,
		} {
			p := compilePipeline(t, cat, q)
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			if err != nil {
				t.Fatalf("OptimizeQuery(%q): %v", q, err)
			}
			var flt *plan.PhysicalFilter
			switch root := phys.Root.(type) {
			case *plan.PhysicalFilter:
				flt = root
			case *plan.PhysicalProject:
				var ok bool
				flt, ok = root.Input.(*plan.PhysicalFilter)
				if !ok {
					t.Fatalf("%q: proj.Input = %T (%s), want *PhysicalFilter", q, root.Input, phys.Explain())
				}
			default:
				t.Fatalf(
					"%q: root = %T (%s), want *PhysicalFilter or *PhysicalProject->*PhysicalFilter",
					q,
					phys.Root,
					phys.Explain(),
				)
			}
			if call, ok := flt.Predicate.(*prql.Call); !ok || call.Func != "std.in" {
				t.Fatalf("%q: residual = %T, want std.in call", q, flt.Predicate)
			}
		}
	})

	// 2. Mixed parameterized equality + static lower bound: id == $1 && id >= 5 must NOT have IsExact=true.
	t.Run("mixed_param_and_static_bound", func(t *testing.T) {
		pMixed := compilePipeline(t, cat, `from users | filter (id == $1 && id >= 5) | select { id }`)
		physMixed, err := plan.OptimizeQuery(pMixed, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("mixed param+static: %v", err)
		}
		tsMixed, ok := findScan(physMixed.Root).(*plan.PhysicalTableScan)
		if !ok {
			t.Fatalf("mixed scan = %T, want *PhysicalTableScan", findScan(physMixed.Root))
		}
		if tsMixed.RowKeyRange == nil || tsMixed.RowKeyRange.IsExact {
			t.Fatalf("mixed RowKeyRange = %+v, want IsExact=false on asymmetric [5, $1] bounds", tsMixed.RowKeyRange)
		}
	})

	// 3. Constant folding producing JSONB / Date / Time / Enum / NaN must remain valid for FormatExpr and EvalScalar.
	jsonVal, err := record.JSONTextValue([]byte(`{"a":1}`))
	if err != nil {
		t.Fatalf("JSONTextValue: %v", err)
	}
	timeVal, err := record.TimeValue(12*3600*1e9 + 30*60*1e9)
	if err != nil {
		t.Fatalf("TimeValue: %v", err)
	}
	foldCases := []struct {
		name string
		val  record.Value
	}{
		{"jsonb", jsonVal},
		{"date", record.DateValue(20500)},
		{"time", timeVal},
		{"enum", record.EnumValue(1)},
		{"nan", record.FloatValue(math.NaN())},
	}
	for _, tc := range foldCases {
		t.Run("fold_"+tc.name, func(t *testing.T) {
			p := compilePipeline(t, cat, `from users | select { x = 1 + 1 }`)
			folder := stubFolder{fn: func(e prql.Expr) (record.Value, bool, error) {
				if _, isBin := e.(*prql.Binary); isBin {
					return tc.val, true, nil
				}
				return record.Value{}, false, nil
			}}
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: folder})
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			_ = phys.Explain()
			if proj, ok := phys.Root.(*plan.PhysicalProject); ok {
				if _, err := prql.FormatExpr(proj.Exprs[0]); err != nil {
					t.Fatalf("%s FormatExpr(%#v): %v", tc.name, proj.Exprs[0], err)
				}
				if _, err := exec.EvalScalar(proj.Exprs[0], nil, nil); err != nil {
					t.Fatalf("%s EvalScalar(%#v): %v", tc.name, proj.Exprs[0], err)
				}
			}
		})
	}

	// 4. Mixed take $1..5 must keep EndExpr != nil and HasLimit=false, Limit=0.
	t.Run("mixed_take_param_start", func(t *testing.T) {
		pTakeMix := compilePipeline(t, cat, `from users | take $1..5 | select { id }`)
		physTakeMix, err := plan.OptimizeQuery(pTakeMix, plan.OptimizeOptions{Catalog: cat})
		if err != nil {
			t.Fatalf("take $1..5: %v", err)
		}
		limMix, ok := physTakeMix.Root.(*plan.PhysicalLimit)
		if !ok {
			t.Fatalf("take $1..5 root = %T, want *PhysicalLimit", physTakeMix.Root)
		}
		if limMix.StartExpr == nil || limMix.EndExpr == nil || limMix.HasLimit || limMix.Limit != 0 {
			t.Fatalf("take $1..5 limit = %+v, want StartExpr!=nil, EndExpr!=nil, HasLimit=false, Limit=0", limMix)
		}
	})

	// 5. Short-circuit preservation: LHS that errors or references columns must not be dropped by RHS false/true.
	t.Run("short_circuit_lhs", func(t *testing.T) {
		shortCircuitQueries := []string{
			`from users | filter ((1 / 0 == 0) && false) | select { id }`,
			`from users | filter ((1 / 0 == 0) || true) | select { id }`,
			`from users | filter ((1 / age == 0) && false) | select { id }`,
		}
		for _, q := range shortCircuitQueries {
			p := compilePipeline(t, cat, q)
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			if err != nil {
				t.Fatalf("OptimizeQuery(%q): %v", q, err)
			}
			if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); isEmpty {
				t.Fatalf("%q: collapsed to PhysicalEmpty, dropping LHS evaluation", q)
			}
			foundFilter := false
			var walkPhys func(plan.PhysicalNode)
			walkPhys = func(n plan.PhysicalNode) {
				if _, ok := n.(*plan.PhysicalFilter); ok {
					foundFilter = true
				}
				for _, ch := range n.Children() {
					walkPhys(ch)
				}
			}
			walkPhys(phys.Root)
			if !foundFilter {
				t.Fatalf("%q: expected PhysicalFilter preserving LHS evaluation, got:\n%s", q, phys.Explain())
			}
		}
	})

	// 6. Date-only timestamp literal and unary '+' bounds without ConstantFolder.
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "metrics",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "ts", Type: prql.TypeTimestamp, Nullable: false},
			{Name: "val", Type: prql.TypeFloat, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable metrics: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{Name: "idx_metrics_id_dup", TableName: "metrics", RootPageID: page.ID(3), Keys: []catalog.IndexKeyDef{{ColumnName: "id"}}},
		{Name: "idx_metrics_ts", TableName: "metrics", RootPageID: page.ID(4), Keys: []catalog.IndexKeyDef{{ColumnName: "ts"}}},
		{Name: "idx_metrics_val", TableName: "metrics", RootPageID: page.ID(5), Keys: []catalog.IndexKeyDef{{ColumnName: "val"}}},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}
	mcat, err := b.Build()
	if err != nil {
		t.Fatalf("Build metrics: %v", err)
	}

	t.Run("timestamp_date_only_literal", func(t *testing.T) {
		pTSDate := &prql.Pipeline{
			Source: "metrics",
			Transforms: []prql.Transform{
				&prql.Filter{
					Predicate: &prql.Binary{
						Op:    token.TokenGte,
						Left:  &prql.ColumnRef{Index: 1, Name: "ts", Type: prql.TypeTimestamp},
						Right: &prql.Literal{Value: "2026-01-01", Type: prql.TypeTimestamp},
						Type:  prql.TypeBool,
					},
				},
			},
		}
		physTSDate, err := plan.OptimizeQuery(pTSDate, plan.OptimizeOptions{Catalog: mcat})
		if err != nil {
			t.Fatalf("ts date-only bound: %v", err)
		}
		isTS, ok := physTSDate.Root.(*plan.PhysicalIndexScan)
		if !ok || isTS.Index == nil || isTS.Index.Name != "idx_metrics_ts" || len(isTS.KeyBounds) != 1 ||
			!isTS.KeyBounds[0].Lower.IsSet {
			t.Fatalf(
				"ts date-only root = %T (%s), want bounded IndexScan(idx_metrics_ts)",
				physTSDate.Root,
				physTSDate.Explain(),
			)
		}
	})

	t.Run("unary_plus_bounds", func(t *testing.T) {
		pPlusPK := &prql.Pipeline{
			Source: "metrics",
			Transforms: []prql.Transform{
				&prql.Filter{
					Predicate: &prql.Binary{
						Op:   token.TokenEq,
						Left: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
						Right: &prql.Unary{
							Op:   token.TokenPlus,
							Expr: &prql.Literal{Value: int64(5), Type: prql.TypeInt},
							Type: prql.TypeInt,
						},
						Type: prql.TypeBool,
					},
				},
			},
		}
		physPlusPK, err := plan.OptimizeQuery(pPlusPK, plan.OptimizeOptions{Catalog: mcat})
		if err != nil {
			t.Fatalf("unary + PK: %v", err)
		}
		tsPlus, ok := physPlusPK.Root.(*plan.PhysicalTableScan)
		if !ok || tsPlus.RowKeyRange == nil || !tsPlus.RowKeyRange.IsExact ||
			tsPlus.RowKeyRange.Lower.Value.Int64() != 5 {
			t.Fatalf("unary + PK = %T (%s), want exact TableScan PK=5", physPlusPK.Root, physPlusPK.Explain())
		}

		pPlusFlt := &prql.Pipeline{
			Source: "metrics",
			Transforms: []prql.Transform{
				&prql.Filter{
					Predicate: &prql.Binary{
						Op:   token.TokenGte,
						Left: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeFloat},
						Right: &prql.Unary{
							Op:   token.TokenPlus,
							Expr: &prql.Literal{Value: float64(3.5), Type: prql.TypeFloat},
							Type: prql.TypeFloat,
						},
						Type: prql.TypeBool,
					},
				},
			},
		}
		physPlusFlt, err := plan.OptimizeQuery(pPlusFlt, plan.OptimizeOptions{Catalog: mcat})
		if err != nil {
			t.Fatalf("unary + float: %v", err)
		}
		isPlus, ok := physPlusFlt.Root.(*plan.PhysicalIndexScan)
		if !ok || len(isPlus.KeyBounds) != 1 || !isPlus.KeyBounds[0].Lower.IsSet ||
			isPlus.KeyBounds[0].Lower.Value.Float64() != 3.5 {
			t.Fatalf("unary + float = %T (%s), want IndexScan val>=3.5", physPlusFlt.Root, physPlusFlt.Explain())
		}
	})

	// 7. Clustered PK sort elimination beats redundant secondary index on PK column.
	t.Run("clustered_pk_sort_beats_secondary", func(t *testing.T) {
		pSortPK := compilePipeline(t, mcat, `from metrics | sort id | select { id }`)
		physSortPK, err := plan.OptimizeQuery(pSortPK, plan.OptimizeOptions{Catalog: mcat})
		if err != nil {
			t.Fatalf("clustered PK sort elim: %v", err)
		}
		if _, ok := physSortPK.Root.(*plan.PhysicalTableScan); !ok {
			t.Fatalf(
				"clustered PK sort elim root = %T (%s), want *PhysicalTableScan",
				physSortPK.Root,
				physSortPK.Explain(),
			)
		}
	})

	// 8. BC (< 0) and >9999 year folded Date/Timestamp values must not emit unparseable literals.
	bcTS, err := record.TimestampValue(-62167219200-365*86400, 0)
	if err != nil {
		t.Fatalf("bc TimestampValue: %v", err)
	}
	y10kTS, err := record.TimestampValue(253402300800+365*86400, 0)
	if err != nil {
		t.Fatalf("y10k TimestampValue: %v", err)
	}
	extremeDates := []struct {
		name string
		val  record.Value
	}{
		{"bc_date", record.DateValue(-800000)},
		{"y10k_date", record.DateValue(3000000)},
		{"bc_ts", bcTS},
		{"y10k_ts", y10kTS},
	}
	for _, tc := range extremeDates {
		t.Run("fold_"+tc.name, func(t *testing.T) {
			p := compilePipeline(t, cat, `from users | select { x = 1 + 1 }`)
			folder := stubFolder{fn: func(e prql.Expr) (record.Value, bool, error) {
				if _, isBin := e.(*prql.Binary); isBin {
					return tc.val, true, nil
				}
				return record.Value{}, false, nil
			}}
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: folder})
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			if proj, ok := phys.Root.(*plan.PhysicalProject); ok {
				if _, err := prql.FormatExpr(proj.Exprs[0]); err != nil {
					t.Fatalf("%s FormatExpr(%#v): %v", tc.name, proj.Exprs[0], err)
				}
				if _, err := exec.EvalScalar(proj.Exprs[0], nil, nil); err != nil {
					t.Fatalf("%s EvalScalar(%#v): %v", tc.name, proj.Exprs[0], err)
				}
			}
		})
	}

	// 9. Unsafe LHS before contradiction/IsNull must not collapse to PhysicalEmpty, while safe ones must.
	t.Run("unsafe_lhs_before_contradiction", func(t *testing.T) {
		for _, q := range []string{
			`from users | filter ((1 / age == 0) && id > 10 && id < 5) | select { id }`,
			`from users | filter ((1 / 0 == 0) && id == null) | select { id }`,
		} {
			p := compilePipeline(t, cat, q)
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			if err != nil {
				t.Fatalf("OptimizeQuery(%q): %v", q, err)
			}
			if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); isEmpty {
				t.Fatalf("%q: collapsed to PhysicalEmpty, dropping unsafe LHS", q)
			}
		}
		for _, q := range []string{
			`from users | filter (id > 10 && id < 5) | select { id }`,
			`from users | filter (id == 10 && id == 20) | select { id }`,
			`from users | filter (email == "a" && id > 10 && id < 5) | select { id }`,
			`from users | filter (email == "a" && id == null) | select { id }`,
		} {
			p := compilePipeline(t, cat, q)
			phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
			if err != nil {
				t.Fatalf("OptimizeQuery(%q): %v", q, err)
			}
			if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); !isEmpty {
				t.Fatalf("%q: root = %T (%s), want *PhysicalEmpty", q, phys.Root, phys.Explain())
			}
		}
	})

	// 10. Clustered PK parameterized equality beats redundant secondary non-unique index on PK column.
	t.Run("clustered_pk_param_beats_secondary", func(t *testing.T) {
		pParamPK := compilePipeline(t, mcat, `from metrics | filter id == $1 | select { id }`)
		physParamPK, err := plan.OptimizeQuery(pParamPK, plan.OptimizeOptions{Catalog: mcat})
		if err != nil {
			t.Fatalf("param PK: %v", err)
		}
		if _, ok := findScan(physParamPK.Root).(*plan.PhysicalTableScan); !ok {
			t.Fatalf(
				"param PK scan = %T (%s), want *PhysicalTableScan",
				findScan(physParamPK.Root),
				physParamPK.Explain(),
			)
		}
	})
}

func TestOptimizeIncludeRowKeyEdgeCases(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	for _, tbl := range []catalog.TableDef{
		{
			Name:        "lhs",
			RootPageID:  page.ID(10),
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "k", Type: prql.TypeInt, Nullable: false},
				{Name: "val", Type: prql.TypeInt, Nullable: false},
			},
		},
		{
			Name:        "rhs",
			RootPageID:  page.ID(20),
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "k", Type: prql.TypeInt, Nullable: false},
				{Name: "label", Type: prql.TypeText, Nullable: false},
			},
		},
		{
			Name:        "custom_rk",
			RootPageID:  page.ID(30),
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "v", Type: prql.TypeInt, Nullable: false},
				{Name: "__ghala_row_key", Type: prql.TypeInt, Nullable: false},
			},
		},
	} {
		if err := b.AddTable(tbl); err != nil {
			t.Fatalf("AddTable(%s): %v", tbl.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	t.Run("join_ignores_include_row_key", func(t *testing.T) {
		p := compilePipeline(t, cat, `from lhs | join rhs (lhs.k == rhs.k) | select { lhs.id, rhs.label }`)
		physNoRK, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(noRK): %v", err)
		}
		physWithRK, err := plan.OptimizeQuery(
			p,
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, IncludeRowKey: true},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(withRK): %v", err)
		}
		if len(physWithRK.Schema) != len(physNoRK.Schema) {
			t.Fatalf(
				"join schema len = %d, want %d (explain:\n%s)",
				len(physWithRK.Schema),
				len(physNoRK.Schema),
				physWithRK.Explain(),
			)
		}
		if physWithRK.Explain() != physNoRK.Explain() {
			t.Fatalf(
				"join plan differed with IncludeRowKey:\ngot:\n%s\nwant:\n%s",
				physWithRK.Explain(),
				physNoRK.Explain(),
			)
		}
	})

	t.Run("setop_ignores_include_row_key", func(t *testing.T) {
		p := compilePipeline(t, cat, `from lhs | select { id, val } | append (from rhs | select { id, val = k })`)
		physNoRK, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(noRK): %v", err)
		}
		physWithRK, err := plan.OptimizeQuery(
			p,
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, IncludeRowKey: true},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(withRK): %v", err)
		}
		if len(physWithRK.Schema) != len(physNoRK.Schema) || physWithRK.Explain() != physNoRK.Explain() {
			t.Fatalf(
				"setop plan differed with IncludeRowKey:\ngot:\n%s\nwant:\n%s",
				physWithRK.Explain(),
				physNoRK.Explain(),
			)
		}
	})

	t.Run("user_col_named_row_key_preserved_in_derive", func(t *testing.T) {
		p := compilePipeline(
			t,
			cat,
			`from custom_rk | derive { x = 1 } | derive { y = __ghala_row_key + 10 }`,
		)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		if len(phys.Schema) != 5 {
			t.Fatalf("schema len = %d, want 5 (%v)", len(phys.Schema), phys.Schema)
		}
		proj, ok := phys.Root.(*plan.PhysicalProject)
		if !ok {
			t.Fatalf("expected *PhysicalProject root, got %T", phys.Root)
		}
		if len(proj.Names) != 5 || proj.Names[2] != "__ghala_row_key" {
			t.Fatalf("proj.Names = %v, want __ghala_row_key at index 2", proj.Names)
		}
	})

	t.Run("window_preserves_trailing_row_key", func(t *testing.T) {
		p := compilePipeline(
			t,
			cat,
			`from lhs | group { k } (sort { id } | derive { rn = row_number })`,
		)
		phys, err := plan.OptimizeQuery(
			p,
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, IncludeRowKey: true},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(window): %v", err)
		}
		if len(phys.Schema) < 2 || phys.Schema[len(phys.Schema)-1].Name != "__ghala_row_key" {
			t.Fatalf("expected trailing __ghala_row_key in window schema, got %v", phys.Schema)
		}
	})
}

func TestOptimizeQuery_ViewExpansion(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "age", Type: prql.TypeInt, Nullable: false},
			{Name: "email", Type: prql.TypeText, Nullable: false, Unique: true},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "orders",
		RootPageID:  page.ID(3),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "user_id", Type: prql.TypeInt, Nullable: false},
			{Name: "total", Type: prql.TypeInt, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable orders: %v", err)
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "v_adults",
		CanonicalQuery: `from users | filter age >= 18 | select { uid = id, email, org_id, age, bio }`,
	}); err != nil {
		t.Fatalf("AddView v_adults: %v", err)
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "v_org_emails",
		CanonicalQuery: `from v_adults | filter org_id > 0 | select { uid, email, org_id }`,
	}); err != nil {
		t.Fatalf("AddView v_org_emails: %v", err)
	}

	// Build a chain of 17 nested views (v1..v17) to test MaxViewExpansionDepth=16 boundary.
	for i := 1; i <= plan.MaxViewExpansionDepth+1; i++ {
		src := "users"
		if i > 1 {
			src = fmt.Sprintf("v_depth_%d", i-1)
		}
		if err := b.AddView(catalog.ViewDef{
			Name:           fmt.Sprintf("v_depth_%d", i),
			CanonicalQuery: fmt.Sprintf("from %s | select { id, email }", src),
		}); err != nil {
			t.Fatalf("AddView v_depth_%d: %v", i, err)
		}
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}

	// 1. Single view: predicate pushdown to PK + TOAST-skipping column pruning.
	p1 := compilePipeline(t, cat, `from v_adults | filter uid == 5 | select { email }`)
	phys1, err := plan.OptimizeQuery(p1, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, IncludeRowKey: true})
	if err != nil {
		t.Fatalf("OptimizeQuery v_adults: %v", err)
	}
	tscan, ok := findScan(phys1.Root).(*plan.PhysicalTableScan)
	if !ok {
		t.Fatalf("scan = %T, want *PhysicalTableScan\n%s", findScan(phys1.Root), phys1.Explain())
	}
	if tscan.RowKeyRange == nil || !tscan.RowKeyRange.IsExact || tscan.RowKeyRange.Lower.Value.Int64() != 5 {
		t.Fatalf("expected PK range 5 pushed through view, got %+v", tscan.RowKeyRange)
	}
	// Only age (2, residual view filter) and email (3, output) needed; bio (1) and id (0) pruned.
	if !slices.Equal(tscan.ProjectedCols, []uint16{2, 3}) {
		t.Fatalf("ProjectedCols = %v, want [2 3] (bio TOAST skipped)", tscan.ProjectedCols)
	}
	for _, c := range phys1.Schema {
		if c.Name == "__ghala_row_key" {
			t.Fatalf("IncludeRowKey must not leak through expanded view")
		}
	}

	// 2. Aliased view + nested view-on-view + join + self-join of view.
	queries := []string{
		`from x = v_adults | filter x.uid == 7 | select { x.email }`,
		`from v_org_emails | filter uid == 9 | select { email }`,
		`from orders | join side:inner v_adults (orders.user_id == v_adults.uid) | select { orders.id, v_adults.email }`,
		`from v_org_emails | join side:inner rhs = v_org_emails (v_org_emails.uid == rhs.uid) | select { v_org_emails.email }`,
	}
	for _, q := range queries {
		p := compilePipeline(t, cat, q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if phys.Explain() == "" {
			t.Fatalf("empty Explain for %q", q)
		}
	}

	// 3. Depth == 16 succeeds; depth == 17 fails with ErrCyclicPlan.
	p16 := compilePipeline(t, cat, fmt.Sprintf("from v_depth_%d | select { id }", plan.MaxViewExpansionDepth))
	if _, err := plan.OptimizeQuery(p16, plan.OptimizeOptions{Catalog: cat}); err != nil {
		t.Fatalf("depth %d failed: %v", plan.MaxViewExpansionDepth, err)
	}
	p17 := compilePipeline(t, cat, fmt.Sprintf("from v_depth_%d | select { id }", plan.MaxViewExpansionDepth+1))
	if _, err := plan.OptimizeQuery(p17, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrCyclicPlan) {
		t.Fatalf("depth %d err = %v, want ErrCyclicPlan", plan.MaxViewExpansionDepth+1, err)
	}
}

func TestOptimizeQuery_CoveringIndexOnlyScan(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		Name: "Status",
		Members: []prql.EnumMember{
			{Name: "active", Value: 0},
			{Name: "disabled", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddType(catalog.CompositeDef{
		Name: "Addr",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: prql.TypeText},
			{FieldID: 2, Name: "zip", Type: prql.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddComposite: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "accounts",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "email", Type: prql.TypeText, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
			{Name: "status", Type: prql.TypeEnum, TypeName: "Status", Nullable: false},
			{Name: "active", Type: prql.TypeBool, Nullable: false},
			{Name: "d", Type: prql.TypeDate, Nullable: false},
			{Name: "tm", Type: prql.TypeTime, Nullable: false},
			{Name: "ts", Type: prql.TypeTimestamp, Nullable: false},
			{Name: "uid", Type: prql.TypeUUID, Nullable: false},
			{Name: "raw", Type: prql.TypeBlob, Nullable: false},
			{Name: "meta", Type: prql.TypeJSON, Nullable: true},
			{Name: "addr", Type: prql.TypeComposite, TypeName: "Addr", Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable accounts: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		// Non-covering index alphabetically before covering index on org_id.
		{
			Name:       "idx_accounts_org_a",
			TableName:  "accounts",
			RootPageID: page.ID(3),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
		},
		{
			Name:       "idx_accounts_org_cov",
			TableName:  "accounts",
			RootPageID: page.ID(4),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
			Include:    []string{"email", "score", "meta", "addr"},
		},
		{
			Name:       "idx_accounts_score_only",
			TableName:  "accounts",
			RootPageID: page.ID(5),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
		{
			Name:       "idx_accounts_status",
			TableName:  "accounts",
			RootPageID: page.ID(6),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "status"}},
		},
		{
			Name:       "idx_accounts_multi_lossless",
			TableName:  "accounts",
			RootPageID: page.ID(7),
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "active"},
				{ColumnName: "d"},
				{ColumnName: "tm"},
				{ColumnName: "ts"},
				{ColumnName: "uid"},
				{ColumnName: "raw"},
			},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// 1. Covering index gets bonus over non-covering index and upgrades to IndexOnlyScan.
	pCov := compilePipeline(
		t, cat, `from accounts | filter org_id == 7 | select { id, org_id, email, score, meta, addr }`,
	)
	physCov, err := plan.OptimizeQuery(pCov, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pCov: %v", err)
	}
	isCov, ok := findScan(physCov.Root).(*plan.PhysicalIndexScan)
	if !ok || isCov.Index == nil || isCov.Index.Name != "idx_accounts_org_cov" || !isCov.IndexOnly {
		t.Fatalf("expected IndexOnlyScan via idx_accounts_org_cov, got:\n%s", physCov.Explain())
	}
	if !strings.Contains(physCov.Explain(), "IndexOnlyScan(") {
		t.Fatalf("Explain() = %q, want IndexOnlyScan(", physCov.Explain())
	}

	// 2. Selecting un-included TOAST column bio keeps IndexOnly=false.
	pNonCov := compilePipeline(t, cat, `from accounts | filter org_id == 7 | select { email, bio }`)
	physNonCov, err := plan.OptimizeQuery(pNonCov, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pNonCov: %v", err)
	}
	isNonCov, ok := findScan(physNonCov.Root).(*plan.PhysicalIndexScan)
	if !ok || isNonCov.IndexOnly {
		t.Fatalf("expected non-covering IndexScan, got:\n%s", physNonCov.Explain())
	}
	if !strings.Contains(physNonCov.Explain(), "IndexScan(") {
		t.Fatalf("Explain() = %q, want IndexScan(", physNonCov.Explain())
	}

	// 3. Float key WITHOUT INCLUDE must NOT be IndexOnlyScan (lossy -0.0/NaN).
	pFloat := compilePipeline(t, cat, `from accounts | filter score > 1.5 | select { score }`)
	physFloat, err := plan.OptimizeQuery(pFloat, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pFloat: %v", err)
	}
	isFloat, ok := findScan(physFloat.Root).(*plan.PhysicalIndexScan)
	if !ok || isFloat.IndexOnly {
		t.Fatalf("float key without INCLUDE must NOT be IndexOnlyScan, got:\n%s", physFloat.Explain())
	}

	// 4. Lossless Enum key + clustered PK -> IndexOnlyScan.
	pEnum := compilePipeline(t, cat, `from accounts | filter status == Status.active | select { id, status }`)
	physEnum, err := plan.OptimizeQuery(pEnum, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pEnum: %v", err)
	}
	isEnum, ok := findScan(physEnum.Root).(*plan.PhysicalIndexScan)
	if !ok || !isEnum.IndexOnly {
		t.Fatalf("enum key + PK should be IndexOnlyScan, got:\n%s", physEnum.Explain())
	}

	// 5. All lossless key types (bool, date, time, timestamp, uuid, blob) -> IndexOnlyScan.
	pLossless := compilePipeline(
		t,
		cat,
		`from accounts | filter active == true | select { id, active, d, tm, ts, uid, raw }`,
	)
	physLossless, err := plan.OptimizeQuery(pLossless, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pLossless: %v", err)
	}
	isLossless, ok := findScan(physLossless.Root).(*plan.PhysicalIndexScan)
	if !ok || !isLossless.IndexOnly {
		t.Fatalf("all lossless key types should be IndexOnlyScan, got:\n%s", physLossless.Explain())
	}

	// 6. Count(*) over filtered secondary index (0 ProjectedCols) -> IndexOnlyScan.
	pCnt := compilePipeline(t, cat, `from accounts | filter org_id == 7 | aggregate { n = count }`)
	physCnt, err := plan.OptimizeQuery(pCnt, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pCnt: %v", err)
	}
	isCnt, ok := findScan(physCnt.Root).(*plan.PhysicalIndexScan)
	if !ok || !isCnt.IndexOnly {
		t.Fatalf("0-col count over index should be IndexOnlyScan, got:\n%s", physCnt.Explain())
	}
}

func TestOptimizeQuery_ExpressionAndCompositeIndexes(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		ID:      1,
		Name:    "Zone",
		Members: []prql.EnumMember{{Name: "east", Value: 1}, {Name: "west", Value: 2}},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddType(catalog.CompositeDef{
		Name: "Location",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: prql.TypeText},
			{FieldID: 2, Name: "zip", Type: prql.TypeInt},
			{FieldID: 3, Name: "zone", Type: prql.TypeEnum, TypeName: "Zone", EnumID: 1},
		},
	}); err != nil {
		t.Fatalf("AddType: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "docs",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "location", Type: prql.TypeComposite, TypeName: "Location", Nullable: true},
			{Name: "meta", Type: prql.TypeJSON, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	// Build expression & composite indexes via prql.Compile so Expr IR is realistic.
	preCat, err := b.Build()
	if err != nil {
		t.Fatalf("preBuild: %v", err)
	}
	for i, ddl := range []string{
		`create index idx_docs_zip on docs { location.zip }`,
		`create index idx_docs_zone on docs { location.zone }`,
		`create unique index idx_docs_lower_name on docs { (text.lower name) }`,
		`create index idx_docs_json_kind on docs { (json.get "$.kind" meta) }`,
		`create index idx_docs_org_lower on docs { org_id, (text.lower name) }`,
	} {
		stmts, err := prql.Compile(ddl, preCat)
		if err != nil {
			t.Fatalf("Compile %q: %v", ddl, err)
		}
		ci := stmts[0].(*prql.CreateIndexStmt)
		keys := make([]catalog.IndexKeyDef, len(ci.Keys))
		for j, k := range ci.Keys {
			colName := k.Column
			if colName == "" && len(k.Segments) > 0 {
				colName = strings.Join(k.Segments, ".")
			}
			keys[j] = catalog.IndexKeyDef{
				ColumnName: colName,
				Segments:   slices.Clone(k.Segments),
				Expr:       k.Expr,
				ExprText:   k.ExprText,
			}
		}
		if err := b.AddIndex(catalog.IndexDef{
			Name:       ci.Name,
			TableName:  "docs",
			RootPageID: page.ID(10 + i),
			Unique:     ci.Unique,
			Keys:       keys,
		}); err != nil {
			t.Fatalf("AddIndex %s: %v", ci.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// 1. Composite subfield equality + symmetric flip + aliased scan + leaf record.Type.
	for _, q := range []string{
		`from docs | filter location.zip == 90210 | select { id, name }`,
		`from d = docs | filter 90210 == d.location.zip | select { d.id, d.name }`,
	} {
		p := compilePipeline(t, cat, q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		is, ok := findScan(phys.Root).(*plan.PhysicalIndexScan)
		if !ok || is.Index == nil || is.Index.Name != "idx_docs_zip" || is.IndexOnly {
			t.Fatalf("%q: expected non-covering IndexScan(idx_docs_zip), got:\n%s", q, phys.Explain())
		}
		if len(is.KeyBounds) != 1 || is.KeyBounds[0].Type != record.TypeInt || !is.KeyBounds[0].IsExact {
			t.Fatalf("%q: KeyBounds = %+v, want exact TypeInt", q, is.KeyBounds)
		}
	}

	// 2. Composite enum subfield carries leaf EnumID / TypeEnum.
	pZone := compilePipeline(t, cat, `from docs | filter location.zone == Zone.east | select { id }`)
	physZone, err := plan.OptimizeQuery(pZone, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery zone: %v", err)
	}
	isZone, ok := findScan(physZone.Root).(*plan.PhysicalIndexScan)
	if !ok || isZone.Index.Name != "idx_docs_zone" || len(isZone.KeyBounds) != 1 ||
		isZone.KeyBounds[0].Type != record.TypeEnum {
		t.Fatalf("zone KeyBounds = %+v, want idx_docs_zone TypeEnum\n%s", isZone, physZone.Explain())
	}

	// 3. Scalar expression index (text.lower name): direct, pipe form, symmetric flip, TypeText, IndexOnly=false.
	for _, q := range []string{
		`from docs | filter (text.lower name) == "alice" | select { id, name }`,
		`from docs | filter "alice" == (name | text.lower) | select { id, name }`,
	} {
		p := compilePipeline(t, cat, q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		is, ok := findScan(phys.Root).(*plan.PhysicalIndexScan)
		if !ok || is.Index == nil || is.Index.Name != "idx_docs_lower_name" || is.IndexOnly {
			t.Fatalf("%q: expected non-covering IndexScan(idx_docs_lower_name), got:\n%s", q, phys.Explain())
		}
		if len(is.KeyBounds) != 1 || is.KeyBounds[0].Type != record.TypeText || !is.KeyBounds[0].IsExact {
			t.Fatalf("%q: KeyBounds = %+v, want exact TypeText", q, is.KeyBounds)
		}
	}

	// 4. Dynamic json.get expression index preserves residual PhysicalFilter and records literal's record.Type.
	pJSON := compilePipeline(t, cat, `from docs | filter (json.get "$.kind" meta) == "book" | select { id }`)
	physJSON, err := plan.OptimizeQuery(pJSON, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery json.get: %v", err)
	}
	projJSON, ok := physJSON.Root.(*plan.PhysicalProject)
	if !ok {
		t.Fatalf("expected PhysicalProject root, got:\n%s", physJSON.Explain())
	}
	fltJSON, ok := projJSON.Input.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("expected residual PhysicalFilter above json.get IndexScan, got:\n%s", physJSON.Explain())
	}
	isJSON, ok := fltJSON.Input.(*plan.PhysicalIndexScan)
	if !ok || isJSON.Index.Name != "idx_docs_json_kind" || len(isJSON.KeyBounds) != 1 ||
		isJSON.KeyBounds[0].Type != record.TypeText {
		t.Fatalf("json.get scan = %+v, want idx_docs_json_kind TypeText\n%s", fltJSON.Input, physJSON.Explain())
	}

	// 5. Composite multi-key prefix bounds + Sort elimination on matching expression keys.
	pPrefix := compilePipeline(
		t,
		cat,
		`from docs | filter org_id == 7 && (text.lower name) >= "a" | sort { (text.lower name) } | select { id }`,
	)
	physPrefix, err := plan.OptimizeQuery(pPrefix, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery prefix+sort: %v", err)
	}
	isPrefix, ok := physPrefix.Root.(*plan.PhysicalIndexScan)
	if !ok || isPrefix.Index.Name != "idx_docs_org_lower" || len(isPrefix.KeyBounds) != 2 || !isPrefix.IndexOnly {
		t.Fatalf("expected Sort-eliminated IndexOnlyScan(idx_docs_org_lower, 2 bounds), got:\n%s", physPrefix.Explain())
	}

	// Non-PK base column on expression index must NOT mark IndexOnly=true.
	pNonCov := compilePipeline(
		t,
		cat,
		`from docs | filter org_id == 7 && (text.lower name) >= "a" | sort { (text.lower name) } | select { id, name }`,
	)
	physNonCov, err := plan.OptimizeQuery(pNonCov, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery prefix+noncov: %v", err)
	}
	isNonCov, ok := physNonCov.Root.(*plan.PhysicalIndexScan)
	if !ok || isNonCov.Index.Name != "idx_docs_org_lower" || isNonCov.IndexOnly {
		t.Fatalf("expected non-covering IndexScan(idx_docs_org_lower, IndexOnly=false), got:\n%s", physNonCov.Explain())
	}

	// 6. Dynamic json.get numeric family combines mixed float + int bounds and keeps 2^53+1 exact.
	pDynMix := compilePipeline(
		t,
		cat,
		`from docs | filter (json.get "$.kind" meta) >= 0.5 && (json.get "$.kind" meta) <= 2 | select { id }`,
	)
	physDynMix, err := plan.OptimizeQuery(pDynMix, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery dynMix: %v", err)
	}
	projDynMix, ok := physDynMix.Root.(*plan.PhysicalProject)
	if !ok {
		t.Fatalf("expected PhysicalProject root for dynamic json.get, got:\n%s", physDynMix.Explain())
	}
	filtDynMix, ok := projDynMix.Input.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf(
			"expected residual PhysicalFilter above IndexScan for dynamic json.get, got:\n%s",
			physDynMix.Explain(),
		)
	}
	isDynMix, ok := filtDynMix.Input.(*plan.PhysicalIndexScan)
	if !ok || isDynMix.Index.Name != "idx_docs_json_kind" || len(isDynMix.KeyBounds) != 1 ||
		!isDynMix.KeyBounds[0].Lower.IsSet || !isDynMix.KeyBounds[0].Upper.IsSet {
		t.Fatalf("expected combined [0.5, 2] bounds on idx_docs_json_kind, got:\n%s", physDynMix.Explain())
	}

	pDynBigInt := compilePipeline(
		t,
		cat,
		`from docs | filter (json.get "$.kind" meta) == 9007199254740993 | select { id }`,
	)
	physDynBigInt, err := plan.OptimizeQuery(pDynBigInt, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery dynBigInt: %v", err)
	}
	if _, empty := physDynBigInt.Root.(*plan.PhysicalEmpty); empty ||
		!strings.Contains(physDynBigInt.Explain(), "idx_docs_json_kind") {
		t.Fatalf("expected non-empty IndexScan on idx_docs_json_kind for 2^53+1, got:\n%s", physDynBigInt.Explain())
	}
}

func TestOptimizeQuery_ORIndexUnion(t *testing.T) {
	cat := buildTestCatalog(t)

	// 1. Disjunction across PK and secondary index -> PhysicalIndexUnion with RowKeyColumn on branches.
	p1 := compilePipeline(t, cat, `from users | filter id == 1 || email == "a@b.com" | select { id, email, bio }`)
	phys1, err := plan.OptimizeQuery(p1, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery p1: %v", err)
	}
	proj1, ok := phys1.Root.(*plan.PhysicalProject)
	if !ok {
		t.Fatalf("expected PhysicalProject root, got:\n%s", phys1.Explain())
	}
	iu1, ok := proj1.Input.(*plan.PhysicalIndexUnion)
	if !ok || len(iu1.Branches) != 2 {
		t.Fatalf("expected PhysicalIndexUnion with 2 branches, got:\n%s", phys1.Explain())
	}
	if !slices.Equal(iu1.ProjectedCols, []uint16{0, 1, 4}) {
		t.Fatalf("IndexUnion ProjectedCols = %v, want [0 1 4]", iu1.ProjectedCols)
	}
	for i, br := range iu1.Branches {
		switch b := br.(type) {
		case *plan.PhysicalTableScan:
			if b.RowKeyRange == nil || !slices.Equal(b.ProjectedCols, []uint16{plan.RowKeyColumn}) {
				t.Fatalf("branch %d TableScan = %+v", i, b)
			}
		case *plan.PhysicalIndexScan:
			if len(b.KeyBounds) == 0 || !slices.Equal(b.ProjectedCols, []uint16{plan.RowKeyColumn}) || !b.IndexOnly {
				t.Fatalf("branch %d IndexScan = %+v", i, b)
			}
		default:
			t.Fatalf("unexpected branch %d type %T", i, br)
		}
	}

	// 2. Branch with non-indexed conjunct preserves residual PhysicalFilter above PhysicalIndexUnion.
	p2 := compilePipeline(
		t,
		cat,
		`from users | filter (org_id == 1 && bio == "hi") || email == "b@c.com" | sort { id } | take 5 | select { id, email }`,
	)
	phys2, err := plan.OptimizeQuery(p2, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery p2: %v", err)
	}
	if !strings.Contains(phys2.Explain(), "IndexUnion(") || !strings.Contains(phys2.Explain(), "Filter(") ||
		!strings.Contains(phys2.Explain(), "TopN(") {
		t.Fatalf("expected TopN -> Filter -> IndexUnion, got:\n%s", phys2.Explain())
	}

	// 3. Identical branch plans are deduplicated (age/org_id same prefix).
	pDedup := compilePipeline(
		t,
		cat,
		`from users | filter (org_id == 1 && bio == "a") || (org_id == 1 && bio == "b") | select { id }`,
	)
	physDedup, err := plan.OptimizeQuery(pDedup, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pDedup: %v", err)
	}
	if strings.Contains(physDedup.Explain(), "IndexUnion(") {
		t.Fatalf("identical OR branches should deduplicate without IndexUnion, got:\n%s", physDedup.Explain())
	}

	// 4. CRITICAL SAFETY: Any non-indexed OR branch must fall back to TableScan (never IndexUnion).
	pUnsafe := compilePipeline(t, cat, `from users | filter id == 1 || bio == "x" | select { id }`)
	physUnsafe, err := plan.OptimizeQuery(pUnsafe, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery pUnsafe: %v", err)
	}
	if strings.Contains(physUnsafe.Explain(), "IndexUnion(") {
		t.Fatalf("unsafe OR with unindexed branch must NOT emit IndexUnion, got:\n%s", physUnsafe.Explain())
	}
}

func TestPlan_ShortCircuitErrorPreservation(t *testing.T) {
	cat := buildTestCatalog(t)
	opts := plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}}

	mustNotCollapse := []string{
		`from users | filter (id == $1 && id > 10 && id < 5) | select { id }`,
		`from users | filter ($1 == 1 && id == null) | select { id }`,
		`from users | filter ((1 / age) == null) | select { id }`,
		`from users | filter ((1 / 0) == null) | select { id }`,
		`from users | filter ($1 == null) | select { id }`,
		`from users | filter ((-age) == null) | select { id }`,
		`from users | filter ((-age) > 0 && id > 10 && id < 5) | select { id }`,
	}
	for _, q := range mustNotCollapse {
		phys, err := plan.OptimizeQuery(compilePipeline(t, cat, q), opts)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); isEmpty {
			t.Fatalf("query %q erroneously collapsed to PhysicalEmpty (loses runtime error):\n%s", q, phys.Explain())
		}
	}

	mustCollapse := []string{
		`from users | filter (id == null) | select { id }`,
		`from users | filter (id > 10 && id < 5) | select { id }`,
		`from users | filter (age > 0 && id == null) | select { id }`,
	}
	for _, q := range mustCollapse {
		phys, err := plan.OptimizeQuery(compilePipeline(t, cat, q), opts)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); !isEmpty {
			t.Fatalf("query %q expected PhysicalEmpty, got %T:\n%s", q, phys.Root, phys.Explain())
		}
	}
}
