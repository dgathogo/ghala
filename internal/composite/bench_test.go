package composite

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Benchmarks for the composite value layer. Flatten and Assemble run once per
// composite column on every row read and write, so their per-call cost is on
// the hot path; ToMap runs once per row on the driver projection path.

// benchComposite builds a nested composite type (address { street, geo { lat,
// lon } }) on a table and returns the address and geo schemas plus the table's
// flattened leaves — the shape the storage layer flattens and assembles.
func benchComposite(
	b *testing.B,
) (*catalog.CompositeTypeSchema, *catalog.CompositeTypeSchema, []catalog.LeafColumnSchema) {
	b.Helper()
	cat := catalog.NewCatalog()
	geo, err := cat.AddCompositeType("geo", []catalog.ColumnDef{
		{Name: "lat", TypeID: encoding.TypeDouble},
		{Name: "lon", TypeID: encoding.TypeDouble},
	})
	if err != nil {
		b.Fatal(err)
	}
	addr, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "geo", TypeID: geo.TypeID},
	})
	if err != nil {
		b.Fatal(err)
	}
	tbl, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "location", TypeID: addr.TypeID},
	})
	if err != nil {
		b.Fatal(err)
	}
	leaves, ok := cat.GetLeavesByTableID(tbl.TableID)
	if !ok {
		b.Fatal("no leaves for users")
	}
	return addr, geo, leaves
}

// fieldID resolves a field's durable ID by name so the benchmarks never
// hardcode the declaration-order IDs.
func fieldID(b *testing.B, s *catalog.CompositeTypeSchema, name string) catalog.FieldID {
	b.Helper()
	for _, f := range s.Fields {
		if f.Name == name {
			return f.ID
		}
	}
	b.Fatalf("field %q not found in %s", name, s.Name)
	return 0
}

// benchRecord builds a nested address Record with a populated geo sub-record.
func benchRecord(b *testing.B, addr, geo *catalog.CompositeTypeSchema) *Record {
	b.Helper()
	return &Record{
		TypeID: addr.TypeID,
		Fields: map[catalog.FieldID]any{
			fieldID(b, addr, "street"): "123 Main Street",
			fieldID(b, addr, "geo"): &Record{
				Fields: map[catalog.FieldID]any{
					fieldID(b, geo, "lat"): 37.7749,
					fieldID(b, geo, "lon"): -122.4194,
				},
			},
		},
	}
}

// BenchmarkFlatten measures mapping a nested Record into its ordered leaf
// values, walking each leaf's field path.
func BenchmarkFlatten(b *testing.B) {
	addr, geo, leaves := benchComposite(b)
	rec := benchRecord(b, addr, geo)

	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := Flatten(rec, addr, leaves); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkAssemble measures reconstructing a nested Record from ordered leaf
// values, scaffolding the nested sub-record along the field path.
func BenchmarkAssemble(b *testing.B) {
	addr, _, leaves := benchComposite(b)
	leafValues := []any{"123 Main Street", 37.7749, -122.4194}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := Assemble(leafValues, addr, leaves, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkToMap measures projecting a nested Record to a map[string]any for
// driver row projection, including the per-call field-name map build.
func BenchmarkToMap(b *testing.B) {
	addr, geo, _ := benchComposite(b)
	rec := benchRecord(b, addr, geo)

	b.ReportAllocs()
	for b.Loop() {
		if m := rec.ToMap(addr); m == nil {
			b.Fatal("nil map")
		}
	}
}
