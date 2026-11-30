package exec

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

func newCompositeRangeProvider(t *testing.T) (*table.Table, *MockTableProvider) {
	t.Helper()
	tbl := newTestTable(t,
		[]string{"id", "country", "clickcount", "note"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsNullable: false},
			{Name: "country", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "clickcount", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "note", TypeID: encoding.TypeVarchar, IsNullable: false},
		},
	)
	var nextID uint32 = 200
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	pkTree := index.NewTree(190, alloc)
	compTree := index.NewTree(191, alloc)
	tbl.RegisterIndex(table.IndexMeta{Name: "pk_events", Columns: []string{"id"}, IsUnique: true}, pkTree)
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_country_clicks", Columns: []string{"country", "clickcount"}}, compTree)

	rows := [][]any{
		{int64(1), "US", int64(100), "u1"},
		{int64(2), "US", int64(200), "u2"},
		{int64(3), "US", int64(200), "u3"},
		{int64(4), "US", int64(200), "u4"},
		{int64(5), "US", int64(300), "u5"},
		{int64(6), "US", int64(500), "u6"},
		{int64(7), "DE", int64(200), "d1"},
		{int64(8), "DE", int64(250), "d2"},
		{int64(9), "DE", int64(400), "d3"},
		{int64(10), "JP", int64(150), "j1"},
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	return tbl, &MockTableProvider{tables: map[string]*table.Table{"events": tbl}}
}

func planAndDrainExec(t *testing.T, prov table.Provider, query string, params ...any) (Operator, [][]any) {
	t.Helper()
	op := mustPlan(t, query, prov, nil, params)
	return op, drainOpExec(t, op)
}

func drainOpExec(t *testing.T, op Operator) [][]any {
	t.Helper()
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = op.Close() }()
	var out [][]any
	for {
		tup, err := op.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		cp := make([]any, len(tup.Values))
		copy(cp, tup.Values)
		out = append(out, cp)
	}
	return out
}

func hasSortOperator(op Operator) bool {
	switch o := op.(type) {
	case nil:
		return false
	case *SortOperator:
		return true
	case *LimitOperator:
		return hasSortOperator(o.Child)
	case *ProjectOperator:
		return hasSortOperator(o.Child)
	case *FilterOperator:
		return hasSortOperator(o.Child)
	default:
		return false
	}
}

func TestPlanner_CompositeEqRange_And_SortElision(t *testing.T) {
	_, prov := newCompositeRangeProvider(t)

	// 1. Two-sided range + exact suffix sort elision (no SortOperator).
	op, rows := planAndDrainExec(
		t,
		prov,
		`from events | filter country == $1 && clickcount >= $2 && clickcount <= $3 | sort { clickcount } | select { id, clickcount }`,
		"US",
		int64(200),
		int64(300),
	)
	if hasSortOperator(op) {
		t.Fatalf("expected SortOperator to be elided when index suffix matches sort field")
	}
	scan := findIndexScan(op)
	if scan == nil || len(scan.PrefixRefs) != 1 || scan.Op == 0 || scan.UpperOp == 0 {
		t.Fatalf("expected composite eq+range IndexScanOperator, got %#v", scan)
	}
	if len(rows) != 4 {
		t.Fatalf("rows len = %d, want 4 (%v)", len(rows), rows)
	}
	gotClicks := []int64{rows[0][1].(int64), rows[1][1].(int64), rows[2][1].(int64), rows[3][1].(int64)}
	if !slices.Equal(gotClicks, []int64{200, 200, 200, 300}) {
		t.Fatalf("clickcounts = %v, want [200 200 200 300]", gotClicks)
	}

	// 2. DESC sort elision + RebindParams check.
	descOp, descRows := planAndDrainExec(
		t,
		prov,
		`from events | filter country == $1 && clickcount > $2 && clickcount <= $3 | sort { -clickcount } | select { id, clickcount }`,
		"US",
		int64(100),
		int64(300),
	)
	if hasSortOperator(descOp) {
		t.Fatalf("expected DESC SortOperator to be elided")
	}
	wantDesc := []int64{300, 200, 200, 200}
	gotDesc := make([]int64, len(descRows))
	for i, r := range descRows {
		gotDesc[i] = r[1].(int64)
	}
	if !slices.Equal(gotDesc, wantDesc) {
		t.Fatalf("desc clickcounts = %v, want %v", gotDesc, wantDesc)
	}

	if !IsRebindable(descOp) {
		t.Fatal("expected composite eq+range scan to be rebindable")
	}
	if !RebindParams(descOp, []any{"DE", int64(150), int64(300)}) {
		t.Fatal("RebindParams failed")
	}
	rebound := drainOpExec(t, descOp)
	if len(rebound) != 2 || rebound[0][0] != int64(8) || rebound[1][0] != int64(7) {
		t.Fatalf("rebound rows = %v, want ids [8, 7]", rebound)
	}

	// 3. Partial sort prefix with trailing tie-breaker `id` + `take 2` uses OrderedWithTies
	//    so all three clickcount==200 ties are retrieved and sorted by id=[2, 3] before limit.
	tieOp, tieRows := planAndDrainExec(
		t,
		prov,
		`from events | filter country == $1 && clickcount >= $2 && clickcount <= $3 | sort { clickcount, id } | take 2 | select { id, clickcount }`,
		"US",
		int64(200),
		int64(500),
	)
	tieScan := findIndexScan(tieOp)
	if tieScan == nil || !tieScan.OrderedWithTies || tieScan.OrderedLimit != 2 {
		t.Fatalf("expected OrderedWithTies=true OrderedLimit=2 on tieScan, got %#v", tieScan)
	}
	if len(tieRows) != 2 || tieRows[0][0] != int64(2) || tieRows[1][0] != int64(3) {
		t.Fatalf("tie rows = %v, want ids [2, 3]", tieRows)
	}

	// 4. Empty range (low > high) returns zero rows.
	_, emptyRows := planAndDrainExec(t, prov,
		`from events | filter country == $1 && clickcount >= $2 && clickcount <= $3 | select { id }`,
		"US", int64(400), int64(350))
	if len(emptyRows) != 0 {
		t.Fatalf("expected empty range to return 0 rows, got %v", emptyRows)
	}
}

func TestPlanner_CompositeEqRange_UpperOnlyNullAndOverlay(t *testing.T) {
	tbl := newTestTable(t,
		[]string{"id", "tenant", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "tenant", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "score", TypeID: encoding.TypeInt, IsNullable: true},
		},
	)
	var nextID uint32 = 300
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_t_s", Columns: []string{"tenant", "score"}}, index.NewTree(299, alloc))
	if _, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "t1", nil},
		{int64(2), "t1", int64(10)},
		{int64(3), "t1", int64(50)},
		{int64(4), "t2", int64(5)},
	}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	prov := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	// Upper-only range score <= 20 must exclude score == NULL (0x00 sentinel).
	_, rows := planAndDrainExec(t, prov,
		`from items | filter tenant == "t1" && score <= 20 | select { id }`)
	if len(rows) != 1 || rows[0][0] != int64(2) {
		t.Fatalf("upper-only rows = %v, want [[2]]", rows)
	}

	// Workspace overlay: uncommitted insert in range must appear in results and sort stays intact.
	ws := table.NewWorkspace(nil)
	staged := table.StagedProvider(prov, ws)
	view, err := staged.GetTable("items")
	if err != nil {
		t.Fatalf("staged GetTable: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(5), "t1", int64(15)}}, nil); err != nil {
		t.Fatalf("staged InsertRows: %v", err)
	}
	ovOp, ovRows := planAndDrainExec(t, staged,
		`from items | filter tenant == "t1" && score >= 5 && score <= 30 | sort { score } | select { id, score }`)
	if !hasSortOperator(ovOp) {
		t.Fatalf("expected SortOperator kept when workspace overlay is present")
	}
	if len(ovRows) != 2 || ovRows[0][0] != int64(2) || ovRows[1][0] != int64(5) {
		t.Fatalf("overlay rows = %v, want [[2 10] [5 15]]", ovRows)
	}
}

func TestPlanner_CompositeEqRange_EstimatesAndFallbackSort(t *testing.T) {
	tbl, prov := newCompositeRangeProvider(t)

	// 1. Estimate rows through compositeEstimateBounds for eq+range and eq-only scans.
	op, _ := planAndDrainExec(t, prov,
		`from events | filter country == "US" && clickcount >= 200 && clickcount <= 300 | select { id }`)
	scan := findIndexScan(op)
	if scan == nil {
		t.Fatal("expected IndexScanOperator")
	}
	est, ok := estimateIndexScanRows(scan)
	if !ok || est != 4 {
		t.Fatalf("estimateIndexScanRows(eq+range) = (%d, %v), want (4, true)", est, ok)
	}

	// 2. Fallback sort when IndexScanOperator has OrderFields set but tree is nil.
	_ = tbl
	sortedOp := mustPlan(t,
		`from events | filter country == "US" && clickcount >= 200 && clickcount <= 300 | sort { -clickcount }`,
		prov, nil, nil)
	sortedScan := findIndexScan(sortedOp)
	if sortedScan == nil || len(sortedScan.OrderFields) == 0 {
		t.Fatalf("expected sorted IndexScanOperator with OrderFields, got %#v", sortedScan)
	}
	sortedScan.IndexName = "nonexistent_index"
	fallbackRows := drainOpExec(t, sortedScan)
	want := []int64{300, 200, 200, 200}
	got := make([]int64, len(fallbackRows))
	for i, r := range fallbackRows {
		got[i] = r[2].(int64)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fallback sort clickcounts = %v, want %v", got, want)
	}
}
