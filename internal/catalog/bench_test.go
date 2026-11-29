package catalog

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func BenchmarkCatalog_GetTableByName(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	for b.Loop() {
		tbl, ok := c.GetTableByName("sys_columns")
		if !ok || tbl.TableID != SysColumnsTableID {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_GetTableByID(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	for b.Loop() {
		tbl, ok := c.GetTableByID(SysColumnsTableID)
		if !ok || tbl.TableID != SysColumnsTableID {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_GetColumnsByTableID(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	for b.Loop() {
		cols, ok := c.GetColumnsByTableID(SysColumnsTableID)
		if !ok || len(cols) != 6 {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_TableName(b *testing.B) {
	c := NewCatalog()
	tbl, _ := c.GetTableByID(SysTablesTableID)

	b.ReportAllocs()
	for b.Loop() {
		name := c.TableName(tbl)
		if len(name) == 0 {
			b.Fatal("name empty")
		}
	}
}

func BenchmarkCompositeType_FlattenColumns(b *testing.B) {
	c := NewCatalog()
	addrType, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		b.Fatal(err)
	}

	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addrType.TypeID, IsNullable: true},
		{Name: "active", TypeID: encoding.TypeBoolean, IsNullable: false},
	}

	b.ReportAllocs()
	for b.Loop() {
		flattened, mappings, err := c.FlattenColumns(cols)
		if err != nil || len(flattened) != 4 || len(mappings) != 1 {
			b.Fatal("unexpected flatten result")
		}
	}
}

func BenchmarkEnumType_EnumValueIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		idx, err := c.EnumValueIndex(enum.TypeID, "pending")
		if err != nil || idx != 2 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EnumValueByIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		val, err := c.EnumValueByIndex(enum.TypeID, 2)
		if err != nil || val != "pending" {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalog_SerializePages(b *testing.B) {
	c := NewCatalog()
	for i := range 10 {
		_, _ = c.AddTable("bench_table_"+string(rune('a'+i)), uint32(100+i), []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "data", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
		})
	}

	b.ReportAllocs()
	for b.Loop() {
		pages, err := c.SerializePages()
		if err != nil || len(pages) != 5 {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalog_DeserializeCatalog(b *testing.B) {
	c := NewCatalog()
	for i := range 10 {
		_, _ = c.AddTable("bench_table_"+string(rune('a'+i)), uint32(100+i), []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "data", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
		})
	}
	pages, err := c.SerializePages()
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		cat, err := DeserializeCatalog(pages)
		if err != nil || len(cat.tables) == 0 {
			b.Fatal(err)
		}
	}
}

// BenchmarkGetLeavesByTableID measures leaf retrieval including the
// defensive FieldPath copy.
func BenchmarkGetLeavesByTableID(b *testing.B) {
	c := NewCatalog()
	addr, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		b.Fatal(err)
	}
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addr.TypeID},
	})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		leaves, ok := c.GetLeavesByTableID(tbl.TableID)
		if !ok || len(leaves) != 2 {
			b.Fatalf("unexpected leaves: %d (ok=%v)", len(leaves), ok)
		}
	}
}
