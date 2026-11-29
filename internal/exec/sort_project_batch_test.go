package exec

import (
	"context"
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestTypedSortAndBatchOutput(t *testing.T) {
	const n = 150
	rows := make([][]any, 0, n)
	cats := []string{"charlie", "alpha", "bravo"}
	for i := range n {
		rows = append(rows, []any{
			int64(i + 1),
			int64((n - i) % 17),
			cats[i%len(cats)],
			float64(n-i) + 0.5,
		})
	}
	tbl := newSeededTable(t,
		[]string{"id", "score", "cat", "rating"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "score", TypeID: encoding.TypeInt},
			{Name: "cat", TypeID: encoding.TypeVarchar},
			{Name: "rating", TypeID: encoding.TypeDouble},
		},
		rows,
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	// Two-key typed sort {-score, cat} + ProjectOperator draining via NextBatch.
	plan := mustPlan(t, `from items | sort {-score, cat} | select {id, score, cat}`, prov, nil, nil)
	if !BatchesPage(plan) {
		t.Fatalf("expected Sort->Project plan to support page batching")
	}
	batchRows := drainPlanBatch(t, plan)
	rowByRow := drainPlanRows(t, plan)
	if len(batchRows) != n || len(rowByRow) != n {
		t.Fatalf("row counts = %d / %d, want %d", len(batchRows), len(rowByRow), n)
	}
	for i := range n {
		if !slices.Equal(batchRows[i], rowByRow[i]) {
			t.Fatalf("row %d mismatch: batch=%v row=%v", i, batchRows[i], rowByRow[i])
		}
		if i > 0 {
			prevScore, prevCat := batchRows[i-1][1].(int64), batchRows[i-1][2].(string)
			curScore, curCat := batchRows[i][1].(int64), batchRows[i][2].(string)
			if prevScore < curScore || (prevScore == curScore && prevCat > curCat) {
				t.Fatalf("out of order at %d: prev=(%d,%s) cur=(%d,%s)", i, prevScore, prevCat, curScore, curCat)
			}
		}
	}

	// Single float64 sort including NaN triggers clean fallback without error.
	mixed := newSeededTable(t,
		[]string{"id", "val"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "val", TypeID: encoding.TypeDouble, IsNullable: true},
		},
		[][]any{
			{int64(1), 2.5},
			{int64(2), nil},
			{int64(3), math.NaN()},
			{int64(4), 1.25},
		},
	)
	sortMixed := NewSortOperator(NewTableScanOperator("mixed", mixed), []prql.SortField{
		{Expr: &prql.ColumnRef{Name: "val", Index: 1}, Desc: false},
	})
	gotMixed := drainPlanRows(t, sortMixed)
	if len(gotMixed) != 4 {
		t.Fatalf("mixed len = %d, want 4", len(gotMixed))
	}
}

func TestLimitAndProjectBatchWithCompiledCase(t *testing.T) {
	const n = 250
	rows := make([][]any, 0, n)
	for i := range n {
		var clicks any = int64(i * 50)
		if i%25 == 0 {
			clicks = nil
		}
		rows = append(rows, []any{
			int64(i + 1),
			"s" + strconv.Itoa(i+1),
			clicks,
		})
	}
	tbl := newSeededTable(t,
		[]string{"id", "name", "clicks"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "clicks", TypeID: encoding.TypeInt, IsNullable: true},
		},
		rows,
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}

	q := `from stations | take 21..180 | derive { tier = case [ clicks > $1 => "high", 3000 < clicks => "mid", true => "low" ] } | select { id, tier }`
	params1 := []any{int64(7000)}
	plan := mustPlan(t, q, prov, nil, params1)
	if err := plan.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if !BatchesPage(plan) {
		t.Fatalf("expected TableScan->Limit->Project to support page batching")
	}
	_ = plan.Close()

	gotBatch := drainPlanBatch(t, plan)
	if len(gotBatch) != 160 {
		t.Fatalf("got %d rows, want 160", len(gotBatch))
	}
	// Row id=21 has i=20 -> clicks = 1000 -> low.
	if gotBatch[0][0].(int64) != 21 || gotBatch[0][1].(string) != "low" {
		t.Fatalf("first row = %v, want [21 low]", gotBatch[0])
	}
	// Row id=26 has i=25 -> clicks = nil -> low (default branch).
	if gotBatch[5][0].(int64) != 26 || gotBatch[5][1].(string) != "low" {
		t.Fatalf("null clicks row = %v, want [26 low]", gotBatch[5])
	}
	// Row id=151 has i=150 -> clicks = nil -> low; row id=152 has i=151 -> clicks = 7550 -> high.
	if gotBatch[131][0].(int64) != 152 || gotBatch[131][1].(string) != "high" {
		t.Fatalf("high row = %v, want [152 high]", gotBatch[131])
	}

	// Rebind parameter threshold and verify compiled Case recompiles in Init.
	if !IsRebindable(plan) || !RebindParams(plan, []any{int64(8000)}) {
		t.Fatalf("expected plan rebindable")
	}
	gotRebound := drainPlanRows(t, plan)
	// Row id=152 (clicks=7550) should now be "mid" instead of "high".
	if gotRebound[131][1].(string) != "mid" {
		t.Fatalf("rebound tier for clicks=7550 = %v, want mid", gotRebound[131][1])
	}

	// Non-batching child keeps ProjectOperator.BatchesPage() == false.
	perRowChild := &perRowDummyOp{schema: []string{"id"}}
	proj := NewProjectOperator(perRowChild, []prql.Expr{&prql.ColumnRef{Name: "id", Index: 0}}, []string{"id"}, nil)
	if BatchesPage(proj) {
		t.Fatalf("expected ProjectOperator over non-batch child to report BatchesPage=false")
	}
	lim := NewLimitOperator(perRowChild, 5, 0)
	if BatchesPage(lim) {
		t.Fatalf("expected LimitOperator over non-batch child to report BatchesPage=false")
	}
}

type perRowDummyOp struct {
	schema []string
}

func (p *perRowDummyOp) Init(context.Context) error {
	return nil
}

func (p *perRowDummyOp) Next(context.Context) (*Tuple, error) {
	return nil, context.Canceled
}

func (p *perRowDummyOp) Close() error {
	return nil
}

func (p *perRowDummyOp) Schema() []string {
	return p.schema
}
