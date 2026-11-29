package exec

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func newOrderedStationsProvider(t *testing.T, nullableScore bool) (*table.Table, *MockTableProvider) {
	t.Helper()
	tbl := newTestTable(t,
		[]string{"id", "name", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "score", TypeID: encoding.TypeInt, IsNullable: nullableScore},
		},
	)
	var nextID uint32 = 100
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	pkTree := index.NewTree(90, alloc)
	scoreTree := index.NewTree(91, alloc)
	tbl.RegisterIndex(table.IndexMeta{Name: "pk_items", Columns: []string{"id"}, IsUnique: true}, pkTree)
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_score", Columns: []string{"score"}}, scoreTree)

	rows := [][]any{
		{int64(3), "charlie", int64(20)},
		{int64(1), "bravo", int64(30)},
		{int64(5), "alpha", int64(20)},
		{int64(2), "delta", int64(20)},
		{int64(4), "echo", int64(10)},
	}
	if nullableScore {
		rows = append(rows, []any{int64(6), "zulu", nil})
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	return tbl, &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}
}

func TestSortOperator_BoundedTopNHeap(t *testing.T) {
	_, provider := newOrderedStationsProvider(t, false)
	tbl := provider.tables["items"]
	ctx := context.Background()

	// Unindexed column sort (name ASC, id DESC) via TopN heap matches full sort prefix.
	fields := []prql.SortField{
		{Expr: &prql.ColumnRef{Index: 1, Name: "name"}, Desc: false},
		{Expr: &prql.ColumnRef{Index: 0, Name: "id"}, Desc: true},
	}
	topOp := NewSortOperator(NewTableScanOperator("items", tbl), fields)
	topOp.HasTopN = true
	topOp.TopN = 3
	if err := topOp.Init(ctx); err != nil {
		t.Fatalf("topOp init: %v", err)
	}
	var got []int64
	for {
		tup, err := topOp.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("topOp next: %v", err)
		}
		got = append(got, tup.Values[0].(int64))
	}
	want := []int64{5, 1, 3} // alpha(5), bravo(1), charlie(3)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TopN=3 got ids %v, want %v", got, want)
	}

	// TopN = 0 yields empty result cleanly.
	zeroOp := NewSortOperator(NewTableScanOperator("items", tbl), fields)
	zeroOp.HasTopN = true
	zeroOp.TopN = 0
	if err := zeroOp.Init(ctx); err != nil {
		t.Fatalf("zeroOp init: %v", err)
	}
	if _, err := zeroOp.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("TopN=0 expected io.EOF, got %v", err)
	}

	// Planner attaches TopN across ProjectOperator for `sort | select | take 3`.
	plan := mustPlan(t, `from items | sort {name} | select { id, name } | take 3`, provider, nil, nil)
	lim, ok := plan.(*LimitOperator)
	if !ok {
		t.Fatalf("root = %T, want *LimitOperator", plan)
	}
	proj, ok := lim.Child.(*ProjectOperator)
	if !ok {
		t.Fatalf("limit child = %T, want *ProjectOperator", lim.Child)
	}
	so, ok := proj.Child.(*SortOperator)
	if !ok || !so.HasTopN || so.TopN != 3 {
		t.Fatalf("sortOp = %#v, want HasTopN=true TopN=3", proj.Child)
	}
}

func TestPlanner_IndexOrderScan_FullAndPrefixWithTies(t *testing.T) {
	_, provider := newOrderedStationsProvider(t, false)

	// Full match: sort {id} | select { id } eliminates SortOperator and key-covers.
	plan := mustPlan(t, `from items | sort {-id} | select { id } | take 2`, provider, nil, nil)
	lim, ok := plan.(*LimitOperator)
	if !ok {
		t.Fatalf("root = %T, want *LimitOperator", plan)
	}
	proj, ok := lim.Child.(*ProjectOperator)
	if !ok {
		t.Fatalf("limit child = %T, want *ProjectOperator", lim.Child)
	}
	orderScan, ok := proj.Child.(*IndexOrderScanOperator)
	if !ok {
		t.Fatalf("expected *IndexOrderScanOperator, got %T", proj.Child)
	}
	if orderScan.WithTies || !orderScan.Desc || orderScan.Limit != 2 {
		t.Fatalf("unexpected orderScan config: %+v", orderScan)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 || rows[0].Values[0].(int64) != 5 || rows[1].Values[0].(int64) != 4 {
		t.Fatalf("DESC index order rows = %v, want [5 4]", rows)
	}
	if orderScan.candidatesDecoded != 0 {
		t.Errorf("expected key-covered scan with 0 heap decodes, got %d", orderScan.candidatesDecoded)
	}

	// Prefix match with ties across boundary: score DESC, name ASC, take 3.
	// score=30: (1,bravo), score=20: (5,alpha), (3,charlie), (2,delta).
	// Top 3 must include ALL score=20 ties during index fetch so name ASC picks alpha then charlie!
	tieQuery := `from items | sort {-score, name} | select { id, score, name } | take 3`
	tiePlan := mustPlan(t, tieQuery, provider, nil, nil)
	explain, err := ExplainPlan(mustResolve(t, tieQuery, provider, nil), provider, nil)
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	if !strings.Contains(explain, "IndexOrderScan") {
		t.Fatalf("expected IndexOrderScan in plan:\n%s", explain)
	}
	tieRows := drainPlan(t, tiePlan)
	var gotIDs []int64
	for _, r := range tieRows {
		gotIDs = append(gotIDs, r.Values[0].(int64))
	}
	wantIDs := []int64{1, 5, 3}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("prefix tie-break ids = %v, want %v", gotIDs, wantIDs)
	}
}

func TestPlanner_IndexOrderScan_NullableFallsBackAndOverlayRespectsStaged(t *testing.T) {
	// Nullable score must NOT use IndexOrderScan because NULLs are absent from single-col index.
	_, nullProv := newOrderedStationsProvider(t, true)
	nullPlan := mustPlan(t, `from items | sort {score} | select { id }`, nullProv, nil, nil)
	rows := drainPlan(t, nullPlan)
	if len(rows) != 6 || rows[0].Values[0].(int64) != 6 {
		t.Fatalf("nullable sort lost NULL row: got %v", rows)
	}

	// Staged transaction edits over non-null index must be reflected in sorted output.
	_, prov := newOrderedStationsProvider(t, false)
	ws := table.NewWorkspace(nil)
	stagedProv := table.StagedProvider(prov, ws)
	v, err := stagedProv.GetTable("items")
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	if _, _, _, err := v.InsertRows([][]any{{int64(99), "omega", int64(100)}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}
	stagedPlan := mustPlan(t, `from items | sort {-id} | select { id } | take 2`, stagedProv, nil, nil)
	stagedRows := drainPlan(t, stagedPlan)
	if len(stagedRows) != 2 || stagedRows[0].Values[0].(int64) != 99 || stagedRows[1].Values[0].(int64) != 5 {
		t.Fatalf("staged DESC rows = %v, want [99 5]", stagedRows)
	}
}

func TestPlanner_CompositeIndexOrderScan(t *testing.T) {
	provider := newMultiColumnProvider(t)
	plan := mustPlan(t, `from playlist_items | sort {playlist_id, position} | take 2`, provider, nil, nil)
	rows := drainPlan(t, plan)
	if len(rows) != 2 || rows[0].Values[0].(int64) != 1 || rows[1].Values[1].(int64) != 1 {
		t.Fatalf("composite index order rows = %v, want [(1,0),(1,1)]", rows)
	}
	// Mixed ASC/DESC must fall back to SortOperator.
	mixedPlan := mustPlan(t, `from playlist_items | sort {playlist_id, -position} | take 2`, provider, nil, nil)
	mixedRows := drainPlan(t, mixedPlan)
	if len(mixedRows) != 2 || mixedRows[0].Values[0].(int64) != 1 || mixedRows[0].Values[1].(int64) != 1 {
		t.Fatalf("mixed composite sort rows = %v, want [(1,1),(1,0)]", mixedRows)
	}
}
