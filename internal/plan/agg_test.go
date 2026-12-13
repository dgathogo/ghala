package plan_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
)

func buildAggTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		Name: "UserRole",
		Members: []prql.EnumMember{
			{Name: "member", Value: 0},
			{Name: "admin", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum UserRole: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "age", Type: prql.TypeInt, Nullable: false},
			{Name: "avatar", Type: prql.TypeBlob, Nullable: true},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
			{Name: "role", Type: prql.TypeEnum, TypeName: "UserRole", Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org_age",
		TableName:  "users",
		RootPageID: page.ID(3),
		Unique:     false,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}, {ColumnName: "age"}},
	}); err != nil {
		t.Fatalf("AddIndex org_age: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}
	return cat
}

func TestPlanAggregate_EmptyHandling(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Scalar aggregate over Empty MUST stay PhysicalSimpleAggregate (emits 1 row).
	qScalar := `from users | filter (id > 10 && id < 5) | aggregate { n = count this, total = sum age, avg = average age, sd = stddev age, lo = min age, hi = max age }`
	pScalar, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qScalar),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery scalar empty: %v", err)
	}
	sa, ok := pScalar.Root.(*plan.PhysicalSimpleAggregate)
	if !ok {
		t.Fatalf("scalar empty root = %T, want *plan.PhysicalSimpleAggregate:\n%s", pScalar.Root, pScalar.Explain())
	}
	if _, isEmpty := sa.Input.(*plan.PhysicalEmpty); !isEmpty {
		t.Fatalf("scalar empty input = %T, want *plan.PhysicalEmpty", sa.Input)
	}
	if len(pScalar.Schema) != 6 {
		t.Fatalf("scalar empty schema len = %d, want 6", len(pScalar.Schema))
	}

	// Grouped aggregate over Empty MUST fold to PhysicalEmpty (0 rows).
	qGroup := `from users | filter (id > 10 && id < 5) | group { org_id } (aggregate { n = count this })`
	pGroup, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qGroup),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery group empty: %v", err)
	}
	if _, isEmpty := pGroup.Root.(*plan.PhysicalEmpty); !isEmpty {
		t.Fatalf("grouped empty root = %T, want *plan.PhysicalEmpty:\n%s", pGroup.Root, pGroup.Explain())
	}
	if len(pGroup.Schema) != 2 {
		t.Fatalf("grouped empty schema len = %d, want 2", len(pGroup.Schema))
	}
}

func TestPlanAggregate_HavingSplitAndPushdown(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Group-key conjunct (org_id == 5) pushes BELOW HashAggregate into IndexScan,
	// while aggregate conjunct (total > 100) stays ABOVE HashAggregate.
	q := `from users | group { org_id } (aggregate { total = sum age } | filter (org_id == 5 && total > 100))`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, q),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery HAVING split: %v", err)
	}

	topFilter, ok := phys.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("root = %T, want *plan.PhysicalFilter (HAVING):\n%s", phys.Root, phys.Explain())
	}
	ha, ok := topFilter.Input.(*plan.PhysicalHashAggregate)
	if !ok {
		t.Fatalf("filter input = %T, want *plan.PhysicalHashAggregate:\n%s", topFilter.Input, phys.Explain())
	}
	idxScan, ok := ha.Input.(*plan.PhysicalIndexScan)
	if !ok {
		t.Fatalf(
			"expected pushed org_id==5 to yield PhysicalIndexScan below HashAggregate, got %T:\n%s",
			ha.Input,
			phys.Explain(),
		)
	}
	if len(idxScan.KeyBounds) != 1 || idxScan.KeyBounds[0].ColumnName != "org_id" {
		t.Fatalf("expected org_id KeyBound, got %+v", idxScan.KeyBounds)
	}
	// Above HashAggregate, predicate should only reference aggregate col (Index 1 = total).
	ref, ok := topFilter.Predicate.(*prql.Binary)
	if !ok {
		t.Fatalf("top filter predicate = %T, want Binary", topFilter.Predicate)
	}
	colRef, ok := ref.Left.(*prql.ColumnRef)
	if !ok || colRef.Index != 1 {
		t.Fatalf("top filter left = %+v, want ColumnRef{Index: 1}", ref.Left)
	}

	// Scalar aggregate filter must NEVER push below SimpleAggregate.
	qScalar := `from users | aggregate { n = count } | filter n > 10`
	pScalar, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qScalar),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery scalar filter: %v", err)
	}
	fltScalar, ok := pScalar.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("scalar filter root = %T, want *plan.PhysicalFilter:\n%s", pScalar.Root, pScalar.Explain())
	}
	if _, ok := fltScalar.Input.(*plan.PhysicalSimpleAggregate); !ok {
		t.Fatalf("scalar filter input = %T, want *plan.PhysicalSimpleAggregate", fltScalar.Input)
	}
}

func TestPlanAggregate_TOASTPruningAndCountZeroCols(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// 1. `count` and `count this` MUST prune TableScan to 0 columns (ProjectedCols = []).
	for _, q := range []string{
		`from users | aggregate { n = count }`,
		`from users | aggregate { n = count this }`,
	} {
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		sa, ok := phys.Root.(*plan.PhysicalSimpleAggregate)
		if !ok {
			t.Fatalf("%q: root = %T, want PhysicalSimpleAggregate", q, phys.Root)
		}
		var projCols []uint16
		var colsLen int
		switch sc := sa.Input.(type) {
		case *plan.PhysicalTableScan:
			projCols = sc.ProjectedCols
			colsLen = len(sc.Columns)
		case *plan.PhysicalIndexScan:
			if !sc.IndexOnly {
				t.Fatalf("%q: IndexScan input must be IndexOnly, got:\n%s", q, phys.Explain())
			}
			projCols = sc.ProjectedCols
			colsLen = len(sc.Columns)
		default:
			t.Fatalf("%q: input = %T, want TableScan or IndexOnlyScan", q, sa.Input)
		}
		if len(projCols) != 0 || colsLen != 0 {
			t.Fatalf("%q: ProjectedCols=%v ColumnsLen=%d, want empty 0-col scan", q, projCols, colsLen)
		}
	}

	// 2. `count bio` (non-trivial column arg) MUST keep only `bio` (col 1).
	qCountCol := `from users | aggregate { n = count bio }`
	pCountCol, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qCountCol),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	tsCountCol := findScan(pCountCol.Root).(*plan.PhysicalTableScan)
	if !slices.Equal(tsCountCol.ProjectedCols, []uint16{1}) {
		t.Fatalf("count bio ProjectedCols = %v, want [1]", tsCountCol.ProjectedCols)
	}
	saCountCol := pCountCol.Root.(*plan.PhysicalSimpleAggregate)
	if ref := saCountCol.Aggs[0].Args[0].Value.(*prql.ColumnRef); ref.Index != 0 {
		t.Fatalf("reindexed count bio Arg index = %d, want 0", ref.Index)
	}

	// 3. Grouped aggregate skips TOAST `bio`(1) and `avatar`(3), keeps only `age`(2) and `org_id`(4),
	// and reindexes GroupKeys and Aggs cleanly!
	qGroup := `from users | group { org_id } (aggregate { total = sum age, mx = max score })`
	pGroup, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qGroup),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	ha := pGroup.Root.(*plan.PhysicalHashAggregate)
	tsGroup := ha.Input.(*plan.PhysicalTableScan)
	if !slices.Equal(tsGroup.ProjectedCols, []uint16{2, 4, 5}) {
		t.Fatalf("group ProjectedCols = %v, want [2 4 5] (skipping bio/avatar TOASTs)", tsGroup.ProjectedCols)
	}
	if gkRef := ha.GroupKeys[0].Value.(*prql.ColumnRef); gkRef.Index != 1 {
		t.Fatalf("reindexed GroupKey org_id index = %d, want 1", gkRef.Index)
	}
	if sumRef := ha.Aggs[0].Args[0].Value.(*prql.ColumnRef); sumRef.Index != 0 {
		t.Fatalf("reindexed sum(age) index = %d, want 0", sumRef.Index)
	}
	if maxRef := ha.Aggs[1].Args[0].Value.(*prql.ColumnRef); maxRef.Index != 2 {
		t.Fatalf("reindexed max(score) index = %d, want 2", maxRef.Index)
	}

	// 4. Select dropping an unused aggregate prunes its TOAST input column!
	qPruneUnusedAgg := `from users | group { org_id } (aggregate { n = count, b = max bio }) | select { org_id, n }`
	pPruneUnused, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qPruneUnusedAgg),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	var projUnused []uint16
	switch sc := findScan(pPruneUnused.Root).(type) {
	case *plan.PhysicalTableScan:
		projUnused = sc.ProjectedCols
	case *plan.PhysicalIndexScan:
		if !sc.IndexOnly {
			t.Fatalf("unused agg pruning IndexScan must be IndexOnly:\n%s", pPruneUnused.Explain())
		}
		projUnused = sc.ProjectedCols
	default:
		t.Fatalf("unused agg pruning scan = %T, want TableScan or IndexOnlyScan", findScan(pPruneUnused.Root))
	}
	if !slices.Equal(projUnused, []uint16{4}) {
		t.Fatalf("unused agg pruning ProjectedCols = %v, want [4] (only org_id, skipping bio)", projUnused)
	}
}

func TestPlanAggregate_CompositePostExprsAndValidation(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Composite scalar aggregate: `ratio = sum age / count` and `is_admin = min role == UserRole.admin`.
	qComp := `from users | aggregate { ratio = (sum age) / count, is_admin = (min role) == UserRole.admin }`
	pComp, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qComp),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery composite scalar: %v", err)
	}
	sa, ok := pComp.Root.(*plan.PhysicalSimpleAggregate)
	if !ok {
		t.Fatalf("composite scalar root = %T, want PhysicalSimpleAggregate:\n%s", pComp.Root, pComp.Explain())
	}
	if len(sa.Aggs) != 3 || len(sa.PostExprs) != 2 {
		t.Fatalf("Aggs=%d PostExprs=%d, want 3 and 2", len(sa.Aggs), len(sa.PostExprs))
	}
	if pComp.Schema[0].Type != prql.TypeFloat || pComp.Schema[1].Type != prql.TypeBool {
		t.Fatalf("composite schema types = [%v %v], want [float bool]", pComp.Schema[0].Type, pComp.Schema[1].Type)
	}

	// Composite grouped aggregate + group-key pushdown.
	qGroupComp := `from users | group { org_id } (aggregate { ratio = (sum age) / count } | filter (org_id == 2 && ratio > 20.0))`
	pGroupComp, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qGroupComp),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery composite group: %v", err)
	}
	if !strings.Contains(pGroupComp.Explain(), "HashAggregate(") ||
		!strings.Contains(pGroupComp.Explain(), "org_id=2") {
		t.Fatalf("expected pushed org_id=2 and HashAggregate in:\n%s", pGroupComp.Explain())
	}

	// Preserves EnumID on min/max(role).
	qEnum := `from users | aggregate { r = min role }`
	pEnum, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qEnum),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if pEnum.Schema[0].Type != prql.TypeEnum || pEnum.Schema[0].EnumID == 0 {
		t.Fatalf("min(role) schema = %+v, want TypeEnum with non-zero EnumID", pEnum.Schema[0])
	}

	// Unsupported group body (take) returns ErrUnsupported.
	pTake := compilePipeline(t, cat, `from users | group { org_id } (take 1)`)
	if _, err := plan.OptimizeQuery(pTake, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrUnsupported) {
		t.Fatalf("group take err = %v, want ErrUnsupported", err)
	}

	// Invalid synthetic IR: empty group keys, empty agg assignments, unknown agg func.
	invalidPipelines := []*prql.Pipeline{
		{
			Source: "users",
			Transforms: []prql.Transform{
				&prql.Group{Keys: nil, Body: &prql.Aggregate{Assignments: []prql.Assignment{{
					Name: "n", Value: &prql.Call{Func: "std.count", Type: prql.TypeInt},
				}}}},
			},
		},
		{
			Source:     "users",
			Transforms: []prql.Transform{&prql.Aggregate{Assignments: nil}},
		},
		{
			Source: "users",
			Transforms: []prql.Transform{&prql.Aggregate{Assignments: []prql.Assignment{{
				Name: "x", Value: &prql.Call{
					Func: "std.sum",
					Args: []prql.CallArg{
						{Value: &prql.ColumnRef{Index: 0, Type: prql.TypeInt}},
						{Value: &prql.ColumnRef{Index: 2, Type: prql.TypeInt}},
					},
					Type: prql.TypeInt,
				},
			}}}},
		},
	}
	for i, bad := range invalidPipelines {
		if _, err := plan.OptimizeQuery(bad, plan.OptimizeOptions{Catalog: cat}); !errors.Is(err, plan.ErrInvalidPlan) {
			t.Errorf("invalid pipeline %d: err = %v, want ErrInvalidPlan", i, err)
		}
	}

	// Synthetic IR with std.all / std.any / std.concat_array lowers cleanly.
	synAgg := &prql.Pipeline{
		Source: "users",
		Columns: []prql.Column{
			{Name: "has_any", Type: prql.TypeBool},
			{Name: "has_all", Type: prql.TypeBool},
			{Name: "arr", Type: prql.TypeJSON},
		},
		Transforms: []prql.Transform{
			&prql.Aggregate{Assignments: []prql.Assignment{
				{Name: "has_any", Value: &prql.Call{
					Func: "std.any",
					Args: []prql.CallArg{{Value: &prql.Binary{
						Op:    token.TokenGt,
						Left:  &prql.ColumnRef{Index: 2, Name: "age", Type: prql.TypeInt},
						Right: &prql.Literal{Value: int64(10), Type: prql.TypeInt},
						Type:  prql.TypeBool,
					}}},
					Type: prql.TypeBool,
				}},
				{Name: "has_all", Value: &prql.Call{
					Func: "std.all",
					Args: []prql.CallArg{{Value: &prql.Binary{
						Op:    token.TokenGt,
						Left:  &prql.ColumnRef{Index: 2, Name: "age", Type: prql.TypeInt},
						Right: &prql.Literal{Value: int64(0), Type: prql.TypeInt},
						Type:  prql.TypeBool,
					}}},
					Type: prql.TypeBool,
				}},
				{Name: "arr", Value: &prql.Call{
					Func: "std.concat_array",
					Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}}},
					Type: prql.TypeJSON,
				}},
			}},
		},
	}
	pSyn, err := plan.OptimizeQuery(synAgg, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("synthetic all/any/concat_array OptimizeQuery: %v", err)
	}
	if !strings.Contains(pSyn.Explain(), "SimpleAggregate(") {
		t.Fatalf("expected SimpleAggregate, got:\n%s", pSyn.Explain())
	}
}

func TestPlanAggregate_ReviewRegressions(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// 1. HAVING short-circuit guard: once an aggregate conjunct stays above Aggregate,
	// subsequent unsafe group-key conjunct (1 / org_id == 0) MUST stay above Aggregate.
	qUnsafeHaving := `from users | group { org_id } (aggregate { n = count } | filter (n > 2 && (1 / org_id) == 0))`
	pUnsafeHaving, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qUnsafeHaving),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery unsafe HAVING: %v", err)
	}
	topFlt, ok := pUnsafeHaving.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("unsafe HAVING root = %T, want PhysicalFilter:\n%s", pUnsafeHaving.Root, pUnsafeHaving.Explain())
	}
	ha, ok := topFlt.Input.(*plan.PhysicalHashAggregate)
	if !ok {
		t.Fatalf("unsafe HAVING filter input = %T, want PhysicalHashAggregate", topFlt.Input)
	}
	switch ha.Input.(type) {
	case *plan.PhysicalTableScan, *plan.PhysicalIndexScan:
	default:
		t.Fatalf(
			"unsafe group-key conjunct MUST NOT push below HashAggregate, got input %T:\n%s",
			ha.Input,
			pUnsafeHaving.Explain(),
		)
	}

	// 2. LogicalProject short-circuit guard: derive/select with non-pushable first conjunct
	// MUST keep subsequent unsafe conjunct above LogicalProject.
	qProjUnsafe := `from users | derive { y = age + 1 } | filter (y > 20 && (1 / org_id) == 0)`
	pProjUnsafe, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qProjUnsafe),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery project unsafe: %v", err)
	}
	projTopFlt, ok := pProjUnsafe.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("project unsafe root = %T, want PhysicalFilter:\n%s", pProjUnsafe.Root, pProjUnsafe.Explain())
	}
	projNode, ok := projTopFlt.Input.(*plan.PhysicalProject)
	if !ok {
		t.Fatalf("project unsafe filter input = %T, want PhysicalProject", projTopFlt.Input)
	}
	if _, isScan := projNode.Input.(*plan.PhysicalTableScan); !isScan {
		t.Fatalf(
			"unsafe conjunct MUST NOT push below PhysicalProject when stay is non-empty, got %T:\n%s",
			projNode.Input,
			pProjUnsafe.Explain(),
		)
	}

	// 3. Reordering + aliasing after group/aggregate (`select { c = n, dept = org_id }`) + HAVING pushdown.
	qReorder := `from users | group { org_id } (aggregate { n = count }) | select { c = n, dept = org_id } | filter (dept == 5 && c > 1)`
	pReorder, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qReorder),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery reordered select HAVING: %v", err)
	}
	if !strings.Contains(pReorder.Explain(), "org_id=5") {
		t.Fatalf("expected dept == 5 to push to org_id=5 bound in:\n%s", pReorder.Explain())
	}
	rTopFlt, ok := pReorder.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("reordered HAVING root = %T, want PhysicalFilter:\n%s", pReorder.Root, pReorder.Explain())
	}
	if _, isHA := rTopFlt.Input.(*plan.PhysicalHashAggregate); !isHA {
		t.Fatalf("reordered HAVING filter input = %T, want PhysicalHashAggregate", rTopFlt.Input)
	}

	// 4. Scalar aggregate over Empty with PostExprs (`coalesce (sum age) 0`) stays PhysicalSimpleAggregate.
	qEmptyPost := `from users | filter (id > 10 && id < 5) | aggregate { total = coalesce (sum age) 0 }`
	pEmptyPost, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qEmptyPost),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery empty scalar post-expr: %v", err)
	}
	saEmpty, ok := pEmptyPost.Root.(*plan.PhysicalSimpleAggregate)
	if !ok {
		t.Fatalf(
			"empty scalar post-expr root = %T, want PhysicalSimpleAggregate:\n%s",
			pEmptyPost.Root,
			pEmptyPost.Explain(),
		)
	}
	if _, isEmpty := saEmpty.Input.(*plan.PhysicalEmpty); !isEmpty {
		t.Fatalf("empty scalar post-expr input = %T, want PhysicalEmpty", saEmpty.Input)
	}

	// 5. GroupKey containing *prql.RowRef MUST NOT push post-group filter below HashAggregate.
	rowRefGroupPipe := &prql.Pipeline{
		Source: "users",
		Columns: []prql.Column{
			{Name: "row", Type: prql.TypeTuple},
			{Name: "n", Type: prql.TypeInt},
		},
		Transforms: []prql.Transform{
			&prql.Group{
				Keys: []prql.Assignment{{
					Name: "row",
					Value: &prql.RowRef{
						Which:  "this",
						Offset: 0,
						Names:  []string{"id", "bio", "age", "avatar", "org_id", "score", "role"},
						Type:   prql.TypeTuple,
					},
				}},
				Body: &prql.Aggregate{Assignments: []prql.Assignment{{
					Name:  "n",
					Value: &prql.Call{Func: "std.count", Type: prql.TypeInt},
				}}},
			},
			&prql.Filter{
				Predicate: &prql.IsNull{
					Expr: &prql.ColumnRef{Index: 0, Name: "row", Type: prql.TypeTuple},
					Not:  true,
				},
			},
		},
	}
	pRowRef, err := plan.OptimizeQuery(rowRefGroupPipe, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery RowRef group key: %v", err)
	}
	rrTopFlt, ok := pRowRef.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("RowRef group key root = %T, want PhysicalFilter:\n%s", pRowRef.Root, pRowRef.Explain())
	}
	if _, isHA := rrTopFlt.Input.(*plan.PhysicalHashAggregate); !isHA {
		t.Fatalf(
			"RowRef group key filter MUST stay above HashAggregate, got input %T:\n%s",
			rrTopFlt.Input,
			pRowRef.Explain(),
		)
	}

	// 6. AggregateCall preserves Fields for min/max over TypeComposite/TypeStruct.
	bStruct := catalog.NewBuilder(1, page.ID(1))
	if err := bStruct.AddType(catalog.CompositeDef{
		Name: "Meta",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 10, Name: "rank", Type: prql.TypeInt},
			{FieldID: 20, Name: "tag", Type: prql.TypeText},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := bStruct.AddTable(catalog.TableDef{
		Name:       "docs",
		RootPageID: page.ID(2),
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, Nullable: false},
			{Name: "meta", Type: prql.TypeComposite, TypeName: "Meta", Nullable: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	catStruct, err := bStruct.Build()
	if err != nil {
		t.Fatal(err)
	}
	pStruct, err := plan.OptimizeQuery(
		compilePipeline(t, catStruct, `from docs | aggregate { m = min meta }`),
		plan.OptimizeOptions{Catalog: catStruct, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery struct min: %v", err)
	}
	saStruct := pStruct.Root.(*plan.PhysicalSimpleAggregate)
	if len(saStruct.Aggs[0].Fields) != 2 || saStruct.Aggs[0].Fields[1].FieldID != 20 {
		t.Fatalf("AggregateCall.Fields = %+v, want 2 fields with second FieldID=20", saStruct.Aggs[0].Fields)
	}
}
