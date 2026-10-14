package exec

import (
	"fmt"
	"testing"
	"testing/quick"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Property tests for ZenithDB custom types:
// 1. Flatten ⇄ Assemble round trip: for any valid scalar values in a composite,
//    flattening to physical leaves and assembling back yields identical field values.
// 2. Parent-NULL transitions: a NULL composite flattens to all-nil leaves and parentNull=true.
// 3. Composite comparison consistency: any composite with identical values compares equal (res=0, isNull=false).

func TestProperty_FlattenAssembleRoundTrip(t *testing.T) {
	cat := catalog.NewCatalog()
	pointType, err := cat.AddCompositeType("point", []catalog.ColumnDef{
		{Name: "x", TypeID: encoding.TypeInt},
		{Name: "y", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	tbl, err := cat.AddTable("geo", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "pt", TypeID: pointType.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	leaves, ok := cat.GetLeavesByTableID(tbl.TableID)
	if !ok || len(leaves) != 2 {
		t.Fatalf("expected 2 leaves, got %d", len(leaves))
	}

	f := func(x, y int64) bool {
		comp := &composite.Record{
			TypeID: pointType.TypeID,
			Fields: map[catalog.FieldID]any{
				1: x,
				2: y,
			},
		}

		leafVals, parentNull, err := composite.Flatten(comp, pointType, leaves)
		if err != nil || parentNull {
			return false
		}
		if len(leafVals) != 2 || leafVals[0] != x || leafVals[1] != y {
			return false
		}

		assembled, err := composite.Assemble(leafVals, pointType, leaves, false)
		if err != nil || assembled == nil {
			return false
		}
		return assembled.Fields[1] == x && assembled.Fields[2] == y
	}

	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Errorf("quick check failed: %v", err)
	}
}

func TestProperty_ParentNullTransitions(t *testing.T) {
	cat := catalog.NewCatalog()
	pointType, _ := cat.AddCompositeType("pt_null", []catalog.ColumnDef{
		{Name: "x", TypeID: encoding.TypeInt},
		{Name: "y", TypeID: encoding.TypeInt},
	})
	tbl, _ := cat.AddTable("geo_null", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "pt", TypeID: pointType.TypeID},
	})
	leaves, _ := cat.GetLeavesByTableID(tbl.TableID)

	// Nil composite flattens to parentNull=true and all-nil leaves
	leafVals, parentNull, err := composite.Flatten(nil, pointType, leaves)
	if err != nil {
		t.Fatalf("flatten nil error: %v", err)
	}
	if !parentNull {
		t.Error("expected parentNull=true")
	}
	for i, v := range leafVals {
		if v != nil {
			t.Errorf("leaf %d expected nil, got %v", i, v)
		}
	}

	// Assembling with parentNull=true returns nil
	assembled, err := composite.Assemble(leafVals, pointType, leaves, true)
	if err != nil {
		t.Fatalf("assemble error: %v", err)
	}
	if assembled != nil {
		t.Errorf("expected nil assembled composite, got %+v", assembled)
	}
}

func TestProperty_CompositeSelfEquality(t *testing.T) {
	f := func(x int64, s string) bool {
		comp1 := &composite.Record{
			TypeID: 100,
			Fields: map[catalog.FieldID]any{1: x, 2: s},
		}
		comp2 := &composite.Record{
			TypeID: 100,
			Fields: map[catalog.FieldID]any{1: x, 2: s},
		}

		res, unknown := CompareComposites(comp1, comp2)
		return !unknown && res == 0
	}

	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Errorf("composite self equality check failed: %v", err)
	}
}

func TestProperty_TypeIDAllocationMonotonic(t *testing.T) {
	cat := catalog.NewCatalog()

	var lastID encoding.TypeID
	for i := range 50 {
		typeName := fmt.Sprintf("type_%d", i)
		ct, err := cat.AddCompositeType(typeName, []catalog.ColumnDef{
			{Name: "f", TypeID: encoding.TypeInt},
		})
		if err != nil {
			t.Fatalf("AddCompositeType failed: %v", err)
		}
		if i > 0 && ct.TypeID <= lastID {
			t.Fatalf("expected monotonic TypeID: got %d, last %d", ct.TypeID, lastID)
		}
		lastID = ct.TypeID
	}
}
