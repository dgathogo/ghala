package composite

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for composite value assembly, flattening, and projection:
// - Flattening a Record into a physical leaf slice based on the leaf schema
// - Assembling physical leaves back into a typed Record
// - Parent nullness vs leaf nullness
// - ToMap projection by declared field name

func TestRecord_AssembleNestedAndParentNull(t *testing.T) {
	cat := catalog.NewCatalog()
	geo, err := cat.AddCompositeType("geo", []catalog.ColumnDef{
		{Name: "lat", TypeID: encoding.TypeDouble},
		{Name: "lon", TypeID: encoding.TypeDouble},
	})
	if err != nil {
		t.Fatalf("add geo: %v", err)
	}
	addr, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "geo", TypeID: geo.TypeID},
	})
	if err != nil {
		t.Fatalf("add address: %v", err)
	}
	tbl, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "location", TypeID: addr.TypeID},
	})
	if err != nil {
		t.Fatalf("add table: %v", err)
	}
	leaves, ok := cat.GetLeavesByTableID(tbl.TableID)
	if !ok {
		t.Fatal("no leaves for users")
	}

	// Assemble a nested record from flat leaves: the nested geo record must be
	// scaffolded along the leaf's field path.
	rec, err := Assemble([]any{"Main St", 1.5, 2.5}, addr, leaves, false)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if rec == nil {
		t.Fatal("nil record")
	}
	var geoRec *Record
	for _, f := range addr.Fields {
		if f.Name == "geo" {
			geoRec, _ = rec.Fields[f.ID].(*Record)
		}
	}
	if geoRec == nil {
		t.Fatal("nested geo record not scaffolded")
	}

	// A null parent short-circuits to a nil record.
	nullRec, err := Assemble(nil, addr, leaves, true)
	if err != nil {
		t.Fatalf("assemble parentNull: %v", err)
	}
	if nullRec != nil {
		t.Fatal("expected nil record for parentNull")
	}
}

func TestRecord_FlattenAndAssemble(t *testing.T) {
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

	// 1. Construct a valid Record
	compVal := &Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			1: "Main St",
			2: int64(94105),
		},
	}

	// 2. Flatten into leaf slots
	leafVals, parentNull, err := Flatten(compVal, addrType, leaves)
	if err != nil {
		t.Fatalf("flatten error: %v", err)
	}
	if parentNull {
		t.Fatal("expected parentNull=false")
	}
	if len(leafVals) != 2 || leafVals[0] != "Main St" || leafVals[1] != int64(94105) {
		t.Fatalf("unexpected leafVals: %v", leafVals)
	}

	// 3. Assemble leaves back into a Record
	assembled, err := Assemble(leafVals, addrType, leaves, false)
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
	leafValsNull, parentNull2, err := Flatten(nil, addrType, leaves)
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

	// 5. ToMap projection
	m := compVal.ToMap(addrType)
	if m == nil || m["street"] != "Main St" || m["zip"] != int64(94105) {
		t.Fatalf("unexpected ToMap result: %v", m)
	}
	if (*Record)(nil).ToMap(addrType) != nil {
		t.Fatal("expected nil map for nil composite")
	}
}
