package stmt

import (
	"testing"
	"unsafe"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

func TestStmtInternalDriftGuards(t *testing.T) {
	// 1. sanitizeReturningType / columnTypeFromValue / isConcreteValue handle empty TypeStruct.
	san, dyn := sanitizeReturningType(exec.ColumnType{Type: record.TypeStruct})
	if !dyn || san.Type != record.TypeBool || !san.Nullable {
		t.Fatalf("sanitizeReturningType(empty struct) = (%+v, %v), want (bool nullable, true)", san, dyn)
	}
	if ct := columnTypeFromValue(record.StructValue(nil)); ct.Type != record.TypeBool || !ct.Nullable {
		t.Fatalf("columnTypeFromValue(empty struct) = %+v, want bool nullable", ct)
	}
	if isConcreteValue(record.StructValue(nil)) {
		t.Fatal("isConcreteValue(empty struct) = true, want false")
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

	// 3. indexKeyExprType covers all IR expression variants.
	cases := []struct {
		expr prql.Expr
		want prql.Type
	}{
		{&prql.BlobLit{Type: prql.TypeBlob}, prql.TypeBlob},
		{&prql.ExcludedRef{Type: prql.TypeInt}, prql.TypeInt},
		{&prql.Param{Type: prql.TypeText}, prql.TypeText},
		{&prql.IsNull{Expr: &prql.ColumnRef{Type: prql.TypeInt}}, prql.TypeBool},
		{&prql.Array{Type: prql.TypeArray}, prql.TypeArray},
		{&prql.Tuple{Type: prql.TypeTuple}, prql.TypeTuple},
		{&prql.Range{Type: prql.TypeRange}, prql.TypeRange},
		{&prql.RowRef{Type: prql.TypeTuple}, prql.TypeTuple},
		{&prql.EnumRef{Type: prql.TypeEnum}, prql.TypeEnum},
	}
	for _, tc := range cases {
		if got := indexKeyExprType(tc.expr); got != tc.want {
			t.Fatalf("indexKeyExprType(%T) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}
