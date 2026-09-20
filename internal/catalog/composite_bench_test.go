package catalog

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func BenchmarkCompositeType_AddCompositeType(b *testing.B) {
	fields := []ColumnDef{
		{Name: "street", TypeID: TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: TypeInt, IsNullable: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		c := NewCatalog()
		if _, err := c.AddCompositeType("address", fields); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompositeType_FlattenColumns(b *testing.B) {
	c := NewCatalog()
	addrType, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: TypeInt, IsNullable: false},
	})
	if err != nil {
		b.Fatal(err)
	}

	cols := []ColumnDef{
		{Name: "id", TypeID: TypeInt, IsNullable: false},
		{Name: "location", TypeID: addrType.TypeID, IsNullable: true},
		{Name: "active", TypeID: TypeBoolean, IsNullable: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		flattened, mappings, err := c.FlattenColumns(cols)
		if err != nil || len(flattened) != 4 || len(mappings) != 1 {
			b.Fatal("unexpected flatten result")
		}
	}
}

func BenchmarkCompositeType_SetCompositeNull(b *testing.B) {
	nb := page.NewNullBitmap(4)
	nb.SetParentCount(1)
	mapping := CompositeFieldMapping{
		ParentName:     "location",
		ParentIndex:    0,
		StartLeafIndex: 1,
		LeafCount:      2,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		nb.Reset()
		SetCompositeNull(nb, mapping)
		if !IsCompositeNull(nb, mapping) {
			b.Fatal("expected composite null")
		}
	}
}
