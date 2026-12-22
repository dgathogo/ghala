package exec_test

import (
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
)

func TestHashAggDynamicKeys_ExactBigIntAndWidening(t *testing.T) {
	const big1 int64 = (1 << 53) + 1
	cols := []ir.Column{
		{Name: "k", Type: ir.TypeUnknown},
	}
	b1 := makeValuesNode(cols, [][]ir.Expr{
		{&ir.Literal{Type: ir.TypeNull}},
	})
	b2 := makeValuesNode(cols, [][]ir.Expr{
		{&ir.Literal{Type: ir.TypeInt, Value: big1}},
		{&ir.Literal{Type: ir.TypeInt, Value: big1}},
	})
	b3 := makeValuesNode(cols, [][]ir.Expr{
		{&ir.Literal{Type: ir.TypeFloat, Value: float64(1 << 53)}},
	})
	b4 := makeValuesNode(cols, [][]ir.Expr{
		{&ir.Literal{Type: ir.TypeInt, Value: big1}},
	})
	setop1 := &plan.PhysicalSetOp{
		Kind:     "append",
		Left:     b1,
		Right:    b2,
		LeftMap:  []int{0},
		RightMap: []int{0},
		Columns:  cols,
	}
	setop2 := &plan.PhysicalSetOp{
		Kind:     "append",
		Left:     setop1,
		Right:    b4,
		LeftMap:  []int{0},
		RightMap: []int{0},
		Columns:  cols,
	}
	setop3 := &plan.PhysicalSetOp{
		Kind:     "append",
		Left:     setop2,
		Right:    b3,
		LeftMap:  []int{0},
		RightMap: []int{0},
		Columns:  cols,
	}
	outCols := []ir.Column{
		{Name: "k", Type: ir.TypeUnknown},
		{Name: "n", Type: ir.TypeInt},
	}
	agg := &plan.PhysicalHashAggregate{
		Input: setop3,
		GroupKeys: []ir.Assignment{{
			Name:  "k",
			Value: &ir.ColumnRef{Name: "k", Index: 0, Type: ir.TypeUnknown},
		}},
		Aggs: []plan.AggregateCall{{
			Func: "std.count",
		}},
		PostExprs: []ir.Expr{
			&ir.ColumnRef{Name: "k", Index: 0, Type: ir.TypeUnknown},
			&ir.ColumnRef{Name: "n", Index: 1, Type: ir.TypeInt},
		},
		OutputCols: outCols,
	}
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	rows := runPhysicalPlan(t, &plan.PhysicalPlan{Root: agg, Schema: outCols}, &exec.ExecContext{Mem: mem})
	// Expect 3 distinct groups: NULL (count 1), big1 (count 3, emitted as rounded float 2^53),
	// and float(2^53) (count 1).
	if len(rows) != 3 {
		t.Fatalf("got %d groups (%v), want 3 (NULL, big1, float 2^53)", len(rows), rows)
	}
	var nullCount, bigCount, total int64
	var nonNullCounts []int64
	for _, r := range rows {
		cnt := r[1].Int64()
		total += cnt
		if r[0].IsNull() {
			nullCount = cnt
			continue
		}
		if r[0].Float64() != float64(1<<53) {
			t.Fatalf("unexpected non-null emitted key: %v", r[0])
		}
		nonNullCounts = append(nonNullCounts, cnt)
		if cnt == 3 {
			bigCount = cnt
		}
	}
	if nullCount != 1 || bigCount != 3 || len(nonNullCounts) != 2 || total != 5 {
		t.Fatalf("unexpected group counts: null=%d big=%d nonNull=%v total=%d",
			nullCount, bigCount, nonNullCounts, total)
	}
	if mem.Used() != 0 {
		t.Fatalf("WorkMem leak: %d", mem.Used())
	}
}

func TestWindow_ExpandingFrameRangeAndBroadcast(t *testing.T) {
	cols := []ir.Column{
		{Name: "p", Type: ir.TypeInt},
		{Name: "k", Type: ir.TypeInt},
		{Name: "v", Type: ir.TypeInt},
	}
	inRows := [][]ir.Expr{
		{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(10)},
		},
		{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(20)},
		},
		{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(2)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(30)},
		},
	}
	var endZero float64
	outCols := append(cols, ir.Column{Name: "s", Type: ir.TypeInt})
	win := &plan.PhysicalWindow{
		Input: makeValuesNode(cols, inRows),
		PartitionKeys: []ir.Assignment{{
			Name:  "p",
			Value: &ir.ColumnRef{Name: "p", Index: 0, Type: ir.TypeInt},
		}},
		OrderBy: []ir.SortField{{Expr: &ir.ColumnRef{Name: "k", Index: 1, Type: ir.TypeInt}}},
		Frame:   &ir.WindowFrame{Kind: ir.FrameRange, End: &endZero},
		Calls: []plan.WindowCall{{
			Name: "s",
			Func: "std.sum",
			Args: []ir.CallArg{{Value: &ir.ColumnRef{Name: "v", Index: 2, Type: ir.TypeInt}}},
		}},
		Outputs: []plan.WindowOutput{
			{Column: cols[0], InputCol: 0, CallIdx: -1},
			{Column: cols[1], InputCol: 1, CallIdx: -1},
			{Column: cols[2], InputCol: 2, CallIdx: -1},
			{Column: outCols[3], InputCol: -1, CallIdx: 0},
		},
		OutputCols: outCols,
	}
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	rows := runPhysicalPlan(t, &plan.PhysicalPlan{Root: win, Schema: outCols}, &exec.ExecContext{Mem: mem})
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	// Peer group k=1 has sum 10+20=30; k=2 has sum 60.
	if rows[0][3].Int64() != 30 || rows[1][3].Int64() != 30 || rows[2][3].Int64() != 60 {
		t.Fatalf("unexpected expanding FrameRange sums: %v %v %v", rows[0][3], rows[1][3], rows[2][3])
	}
	if mem.Used() != 0 {
		t.Fatalf("WorkMem leak: %d", mem.Used())
	}

	// Unframed broadcast window sum over partition.
	winAll := *win
	winAll.Frame = nil
	rowsAll := runPhysicalPlan(t, &plan.PhysicalPlan{Root: &winAll, Schema: outCols}, &exec.ExecContext{Mem: mem})
	for i, r := range rowsAll {
		if r[3].Int64() != 60 {
			t.Fatalf("broadcast row %d = %v, want 60", i, r[3])
		}
	}
	if mem.Used() != 0 {
		t.Fatalf("WorkMem leak: %d", mem.Used())
	}
}
