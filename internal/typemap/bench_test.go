package typemap

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Benchmarks for the language↔storage type bridge. ToStorage and ToIR run per
// column when a statement is lowered; Schema runs once per table reference
// during resolution and rebuilds its unique-column map and composite field
// expansion each call.

func BenchmarkToStorage(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ToStorage(nil, prql.TypeText, ""); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkToStorageUserType measures resolving a declared user type by name,
// which case-folds the name and probes the catalog's composite/enum maps.
func BenchmarkToStorageUserType(b *testing.B) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	}); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := ToStorage(cat, prql.TypeUnknown, "address"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToIR(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if got := ToIR(encoding.TypeVarchar, nil); got != prql.TypeText {
			b.Fatalf("ToIR = %v, want TypeText", got)
		}
	}
}

// BenchmarkSchemaProvider_Schema measures building a table's front-end schema,
// including the unique-column map and the recursive composite field expansion.
func BenchmarkSchemaProvider_Schema(b *testing.B) {
	cat := catalog.NewCatalog()
	addr, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		b.Fatal(err)
	}
	tbl := table.NewTableWithMeta(
		[]string{"id", "name", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "location", TypeID: addr.TypeID},
		},
	)
	sp := NewSchemaProvider(&stubProvider{tables: map[string]*table.Table{"users": tbl}}, cat)

	b.ReportAllocs()
	for b.Loop() {
		cols, err := sp.Schema("users")
		if err != nil || len(cols) != 3 {
			b.Fatalf("Schema: cols=%d err=%v", len(cols), err)
		}
	}
}
