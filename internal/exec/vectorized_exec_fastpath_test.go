package exec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func TestProjectOp_OwnershipSafePassThroughAndMemoryAccount(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(256<<10, nil)
	types := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: false},
		{Type: record.TypeText, Nullable: false},
	}
	prqlCols := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "name", Type: ir.TypeText},
	}

	const totalRows = 500
	rows := make([][]ir.Expr, totalRows)
	for i := range totalRows {
		rows[i] = []ir.Expr{
			&ir.Literal{Type: ir.TypeInt, Value: int64(i)},
			&ir.Literal{Type: ir.TypeText, Value: fmt.Sprintf("station-%04d", i)},
		}
	}
	src := &plan.PhysicalValues{Rows: rows, Columns: prqlCols}

	// 1. Pure pass-through with duplicate columns + upstream HasSel filter + Rebind.
	filtered := &plan.PhysicalFilter{
		Input: src,
		Predicate: &ir.Binary{
			Op: token.TokenGte, Left: &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
			Right: &ir.Param{Index: 1, Type: ir.TypeInt}, Type: ir.TypeBool,
		},
	}
	dupProj := &plan.PhysicalProject{
		Input: filtered,
		Exprs: []ir.Expr{
			&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
			&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
			&ir.ColumnRef{Index: 1, Name: "name", Type: ir.TypeText},
		},
		Columns: []ir.Column{
			{Name: "id1", Type: ir.TypeInt},
			{Name: "id2", Type: ir.TypeInt},
			{Name: "name", Type: ir.TypeText},
		},
	}
	cpDup, err := Build(&plan.PhysicalPlan{Root: dupProj, Schema: dupProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opDup, err := cpDup.NewExecution(&ExecContext{
		Mem:    mem,
		Params: eval.Params{record.IntValue(490)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := opDup.Open(ctx); err != nil {
		t.Fatal(err)
	}
	gotCount := 0
	for {
		c, nerr := opDup.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		gotCount += c.LogicalLen()
	}
	if gotCount != 10 {
		t.Fatalf("dupProj count = %d, want 10", gotCount)
	}
	if err := opDup.Rebind(eval.Params{record.IntValue(495)}); err != nil {
		t.Fatal(err)
	}
	if err := opDup.Open(ctx); err != nil {
		t.Fatal(err)
	}
	rebindCount := 0
	for {
		c, nerr := opDup.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		rebindCount += c.LogicalLen()
	}
	if rebindCount != 5 {
		t.Fatalf("dupProj rebind count = %d, want 5", rebindCount)
	}
	if err := opDup.Close(); err != nil {
		t.Fatal(err)
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opDup.Close = %d, want 0", mem.Used())
	}

	// 2. Mixed pass-through + computed expression, both with !HasSel and HasSel + error mid-column cleanup.
	mixedProj := &plan.PhysicalProject{
		Input: src,
		Exprs: []ir.Expr{
			&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
			&ir.Binary{
				Op: token.TokenPlus, Left: &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}, Type: ir.TypeInt,
			},
		},
		Columns: []ir.Column{
			{Name: "id", Type: ir.TypeInt},
			{Name: "next_id", Type: ir.TypeInt},
		},
	}
	cpMixed, err := Build(&plan.PhysicalPlan{Root: mixedProj, Schema: mixedProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opMixed, err := cpMixed.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opMixed.Open(ctx); err != nil {
		t.Fatal(err)
	}
	mixedRows := 0
	for {
		c, nerr := opMixed.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		if c.Cols[0].GetValue(0).Int64()+1 != c.Cols[1].GetValue(0).Int64() {
			t.Fatalf("mixedProj mismatch")
		}
		mixedRows += c.LogicalLen()
	}
	if mixedRows != totalRows {
		t.Fatalf("mixedRows = %d, want %d", mixedRows, totalRows)
	}
	if err := opMixed.Close(); err != nil {
		t.Fatal(err)
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opMixed.Close = %d, want 0", mem.Used())
	}

	// Regression: Close() must release memory reservations without clearing last returned Chunk Len/Cols.
	opInspect, err := cpMixed.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opInspect.Open(ctx); err != nil {
		t.Fatal(err)
	}
	lastCh, nerr := opInspect.Next(ctx)
	if nerr != nil || lastCh == nil || lastCh.LogicalLen() != totalRows {
		t.Fatalf("opInspect.Next = (%v, %v)", lastCh, nerr)
	}
	if err := opInspect.Close(); err != nil {
		t.Fatal(err)
	}
	if lastCh.LogicalLen() != totalRows || len(lastCh.Cols) != 2 {
		t.Fatalf("lastCh mutated on Close(): len=%d cols=%d", lastCh.LogicalLen(), len(lastCh.Cols))
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opInspect.Close = %d, want 0", mem.Used())
	}

	// 3. Error mid-projection must release previously evaluated columns.
	errProj := &plan.PhysicalProject{
		Input: src,
		Exprs: []ir.Expr{
			&ir.ColumnRef{Index: 1, Name: "name", Type: ir.TypeText},
			&ir.Binary{
				Op: token.TokenIntDiv, Left: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}, Type: ir.TypeInt,
			},
		},
		Columns: []ir.Column{
			{Name: "name", Type: ir.TypeText},
			{Name: "inv", Type: ir.TypeInt},
		},
	}
	cpErr, err := Build(&plan.PhysicalPlan{Root: errProj, Schema: errProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opErr, err := cpErr.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opErr.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if _, nerr := opErr.Next(ctx); !errors.Is(nerr, eval.ErrDivisionByZero) {
		t.Fatalf("errProj Next = %v, want ErrDivisionByZero", nerr)
	}
	_ = opErr.Close()
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opErr failure = %d, want 0", mem.Used())
	}

	// 4. Pass-through Project alloc check over HasSel input chunk.
	inChunk, err := eval.NewChunk(types, totalRows, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range totalRows {
		_ = inChunk.AppendRow([]record.Value{record.IntValue(int64(i)), record.TextValue("row")})
	}
	defer inChunk.Close()
	_ = inChunk.SetSelection([]uint32{1, 3, 5, 7, 9})

	oneShotChild := &fixedChunkOp{chunk: inChunk, schema: types}
	projCompiled, err := compileProjectNode(&plan.PhysicalProject{
		Input: &plan.PhysicalValues{Columns: prqlCols},
		Exprs: []ir.Expr{
			&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt},
			&ir.ColumnRef{Index: 1, Name: "name", Type: ir.TypeText},
		},
		Columns: prqlCols,
	})
	if err != nil {
		t.Fatal(err)
	}
	pOp := &projectOp{
		opBase: newOpBase(&execEnv{}, prqlColsToTypes(prqlCols), nil),
		tmpl:   projCompiled,
		child:  oneShotChild,
	}
	allocs := testing.AllocsPerRun(25, func() {
		oneShotChild.emitted = false
		c, nerr := pOp.Next(ctx)
		if nerr != nil || c == nil || c.LogicalLen() != 5 {
			t.Fatalf("pOp.Next = (%v, %v)", c, nerr)
		}
	})
	_ = pOp.Close()
	if allocs > 2 {
		t.Fatalf("pass-through projectOp.Next allocs = %.1f, want <= 2", allocs)
	}
}

func prqlColsToTypes(cols []ir.Column) []eval.ColumnType { return eval.ColumnTypesFromPRQL(cols, nil) }

type fixedChunkOp struct {
	chunk   *eval.Chunk
	schema  []eval.ColumnType
	emitted bool
}

func (f *fixedChunkOp) Open(context.Context) error { f.emitted = false; return nil }
func (f *fixedChunkOp) Next(context.Context) (*eval.Chunk, error) {
	if f.emitted {
		return nil, nil
	}
	f.emitted = true
	return f.chunk, nil
}
func (f *fixedChunkOp) Close() error              { return nil }
func (f *fixedChunkOp) Schema() []eval.ColumnType { return f.schema }
func (f *fixedChunkOp) Children() []Operator      { return nil }
func (f *fixedChunkOp) Explain() ExplainNode      { return ExplainNode{Name: "Fixed"} }
func (f *fixedChunkOp) Stats() OperatorStats      { return OperatorStats{} }
func (f *fixedChunkOp) Rebind(eval.Params) error  { f.emitted = false; return nil }

func TestCollectStats_GatedDurationAndPreservedCounters(t *testing.T) {
	ctx := context.Background()
	cols := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
	}
	pNode := &plan.PhysicalProject{
		Input: &plan.PhysicalValues{
			Rows: [][]ir.Expr{
				{&ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
				{&ir.Literal{Type: ir.TypeInt, Value: int64(2)}},
			},
			Columns: cols,
		},
		Exprs:   []ir.Expr{&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}},
		Columns: cols,
	}

	cpNormal, err := Build(&plan.PhysicalPlan{Root: pNode, Schema: cols})
	if err != nil {
		t.Fatal(err)
	}
	opNoStats, err := cpNormal.NewExecution(&ExecContext{CollectStats: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := opNoStats.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		c, nerr := opNoStats.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
	}
	stOff := opNoStats.Stats()
	_ = opNoStats.Close()
	if stOff.Duration != 0 || stOff.RowsOut != 2 || stOff.RowsIn != 2 || stOff.ChunksOut != 1 {
		t.Fatalf("CollectStats=false stats = %+v, want Duration==0 and accurate row/chunk counts", stOff)
	}

	opWithStats, err := cpNormal.NewExecution(&ExecContext{CollectStats: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := opWithStats.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		c, nerr := opWithStats.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
	}
	stOn := opWithStats.Stats()
	_ = opWithStats.Close()
	if stOn.Duration <= 0 || stOn.RowsOut != 2 {
		t.Fatalf("CollectStats=true stats = %+v, want Duration > 0 and RowsOut == 2", stOn)
	}
}
