package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for CompositeValue assembly, flattening, and field resolution:
// - Flattening a CompositeValue into physical leaf slice based on leaf schema
// - Assembling physical leaves back into a typed CompositeValue
// - Resolving fields from a CompositeValue by FieldID and case-folded field name
// - Parent nullness vs leaf nullness
// - 3VL equality for CompositeValue: leaf-by-leaf typed comparison, never equal to NULL

func TestCompositeValue_FlattenAndAssemble(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("failed to add composite type: %v", err)
	}

	tbl, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "location", TypeID: addrType.TypeID},
	})
	if err != nil {
		t.Fatalf("failed to add table: %v", err)
	}

	leaves, ok := cat.GetLeavesByTableID(tbl.TableID)
	if !ok || len(leaves) != 2 {
		t.Fatalf("expected 2 leaves, got %d (ok=%v)", len(leaves), ok)
	}

	// 1. Construct a valid CompositeValue
	compVal := &CompositeValue{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			1: "Main St",
			2: int64(94105),
		},
	}

	// 2. Flatten into leaf slots
	leafVals, parentNull, err := FlattenComposite(compVal, addrType, leaves)
	if err != nil {
		t.Fatalf("flatten error: %v", err)
	}
	if parentNull {
		t.Fatal("expected parentNull=false")
	}
	if len(leafVals) != 2 || leafVals[0] != "Main St" || leafVals[1] != int64(94105) {
		t.Fatalf("unexpected leafVals: %v", leafVals)
	}

	// 3. Assemble leaves back into CompositeValue
	assembled, err := AssembleComposite(leafVals, addrType, leaves, false)
	if err != nil {
		t.Fatalf("assemble error: %v", err)
	}
	if assembled == nil || assembled.Null {
		t.Fatal("expected non-nil non-null assembled composite")
	}
	if assembled.Fields[1] != "Main St" || assembled.Fields[2] != int64(94105) {
		t.Fatalf("assembled fields mismatch: %+v", assembled.Fields)
	}

	// 4. Parent NULL composite
	leafValsNull, parentNull2, err := FlattenComposite(nil, addrType, leaves)
	if err != nil {
		t.Fatalf("flatten nil error: %v", err)
	}
	if !parentNull2 {
		t.Fatal("expected parentNull2=true for nil composite")
	}
	for i, v := range leafValsNull {
		if v != nil {
			t.Errorf("leaf %d: expected nil, got %v", i, v)
		}
	}

	// Test ToMap
	m := compVal.ToMap(addrType)
	if m == nil || m["street"] != "Main St" || m["zip"] != int64(94105) {
		t.Fatalf("unexpected ToMap result: %v", m)
	}
	if (*CompositeValue)(nil).ToMap(addrType) != nil {
		t.Fatal("expected nil map for nil composite")
	}
}

func TestCompositeValue_Equality(t *testing.T) {
	compA := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compB := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compDiff := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Other St", 2: int64(94105)},
	}
	compWithNull := &CompositeValue{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: nil},
	}

	// Equal values -> true
	res, isNull := CompareComposites(compA, compB)
	if isNull || res != 0 {
		t.Errorf("compA == compB: got res=%d, isNull=%v; want res=0, isNull=false", res, isNull)
	}

	// Different values -> false
	res, isNull = CompareComposites(compA, compDiff)
	if isNull || res == 0 {
		t.Errorf("compA == compDiff: got res=%d, isNull=%v; want non-zero", res, isNull)
	}

	// Any NULL leaf -> 3VL unknown (isNull = true)
	_, isNull = CompareComposites(compA, compWithNull)
	if !isNull {
		t.Error("compA == compWithNull: expected isNull=true under 3VL")
	}

	// Parent NULL -> never equal, always isNull = true
	_, isNull = CompareComposites(nil, compA)
	if !isNull {
		t.Error("nil == compA: expected isNull=true")
	}
	_, isNull = CompareComposites(nil, nil)
	if !isNull {
		t.Error("nil == nil: expected isNull=true (equality with NULL is never true)")
	}
}
