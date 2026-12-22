package stmt

import (
	"testing"
	"unsafe"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestStmtInternalDriftGuards(t *testing.T) {
	// 1. sanitizeReturningType / columnTypeAndDynFromValue handle empty TypeStruct.
	san, dyn := sanitizeReturningType(eval.ColumnType{Type: record.TypeStruct})
	if !dyn.dynamic || san.Type != record.TypeBool || !san.Nullable {
		t.Fatalf("sanitizeReturningType(empty struct) = (%+v, %+v), want (bool nullable, dynamic=true)", san, dyn)
	}
	ct, ds := columnTypeAndDynFromValue(record.StructValue(nil))
	if ct.Type != record.TypeBool || !ct.Nullable {
		t.Fatalf("columnTypeAndDynFromValue(empty struct) = %+v, want bool nullable", ct)
	}
	if !ds.dynamic {
		t.Fatal("columnTypeAndDynFromValue(empty struct).dynamic = false, want true")
	}

	// 2. Spool memory estimates use unsafe.Sizeof(record.Value{}), not hardcoded 32.
	slotSize := int64(unsafe.Sizeof(record.Value{}))
	if got := estimateValueHeapBytes(record.StructValue([]record.Value{record.IntValue(1)})); got != slotSize {
		t.Fatalf("estimateValueHeapBytes(1-field struct) = %d, want %d", got, slotSize)
	}
	if got := estimateSpoolTargetBytes(dmlSpoolTarget{
		rowKey:      1,
		pipelineRow: []record.Value{record.IntValue(1)},
	}); got != 64+slotSize {
		t.Fatalf("estimateSpoolTargetBytes(1 col) = %d, want %d", got, 64+slotSize)
	}

	// 3. ir.ExprType covers all IR expression variants.
	cases := []struct {
		expr ir.Expr
		want ir.Type
	}{
		{&ir.BlobLit{Type: ir.TypeBlob}, ir.TypeBlob},
		{&ir.ExcludedRef{Type: ir.TypeInt}, ir.TypeInt},
		{&ir.Param{Type: ir.TypeText}, ir.TypeText},
		{&ir.IsNull{Expr: &ir.ColumnRef{Type: ir.TypeInt}}, ir.TypeBool},
		{&ir.Array{Type: ir.TypeArray}, ir.TypeArray},
		{&ir.Tuple{Type: ir.TypeTuple}, ir.TypeTuple},
		{&ir.Range{Type: ir.TypeRange}, ir.TypeRange},
		{&ir.RowRef{Type: ir.TypeTuple}, ir.TypeTuple},
		{&ir.EnumRef{Type: ir.TypeEnum}, ir.TypeEnum},
	}
	for _, tc := range cases {
		if got := ir.ExprType(tc.expr); got != tc.want {
			t.Fatalf("ir.ExprType(%T) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}
