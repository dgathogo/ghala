package typemap

// Tests in this file validate the language↔storage type bridge:
//
//   - ToIR maps every storage base TypeID to a front-end IR type (totality:
//     a new storage type without a ToIR case is a loud test failure, not a
//     silently unknown column).
//   - ToStorage maps every front-end IR type to its concrete storage TypeID,
//     resolves declared user-type names case-insensitively against the
//     catalog, and rejects unresolvable names with the catalog's
//     unknown-type sentinel.
//   - The two directions agree: mapping a storage type to IR and back yields
//     the original TypeID. This pins the pair against drift — adding a case
//     to one side without the other fails the round trip.
//   - Abstract types with no concrete storage encoding (array, tuple, range,
//     null) are rejected with the unimplemented sentinel rather than coerced.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestToIR_BaseTypesTotal(t *testing.T) {
	tests := []struct {
		name   string
		typeID encoding.TypeID
		want   prql.Type
	}{
		{"int", encoding.TypeInt, prql.TypeInt},
		{"double", encoding.TypeDouble, prql.TypeFloat},
		{"varchar", encoding.TypeVarchar, prql.TypeText},
		{"blob", encoding.TypeBlob, prql.TypeBlob},
		{"boolean", encoding.TypeBoolean, prql.TypeBool},
		{"uuid", encoding.TypeUUID, prql.TypeUUID},
		{"jsonb", encoding.TypeJSONB, prql.TypeJSON},
		{"timestamptz", encoding.TypeTimestampTZ, prql.TypeTimestamp},
		{"date", encoding.TypeDate, prql.TypeDate},
		{"time", encoding.TypeTime, prql.TypeTime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ToIR(tc.typeID, nil); got != tc.want {
				t.Errorf("ToIR(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestToStorage_BaseTypes(t *testing.T) {
	tests := []struct {
		name string
		ir   prql.Type
		want encoding.TypeID
	}{
		{"int", prql.TypeInt, encoding.TypeInt},
		{"float", prql.TypeFloat, encoding.TypeDouble},
		{"text", prql.TypeText, encoding.TypeVarchar},
		{"blob", prql.TypeBlob, encoding.TypeBlob},
		{"bool", prql.TypeBool, encoding.TypeBoolean},
		{"uuid", prql.TypeUUID, encoding.TypeUUID},
		{"timestamp", prql.TypeTimestamp, encoding.TypeTimestampTZ},
		{"date", prql.TypeDate, encoding.TypeDate},
		{"time", prql.TypeTime, encoding.TypeTime},
		{"json", prql.TypeJSON, encoding.TypeJSONB},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ToStorage(nil, tc.ir, "")
			if err != nil {
				t.Fatalf("ToStorage(%s): %v", tc.name, err)
			}
			if got != tc.want {
				t.Errorf("ToStorage(%s) = %d, want %d", tc.name, got, tc.want)
			}
		})
	}
}

func TestRoundTrip_BaseTypes(t *testing.T) {
	ids := []encoding.TypeID{
		encoding.TypeInt,
		encoding.TypeDouble,
		encoding.TypeVarchar,
		encoding.TypeBlob,
		encoding.TypeBoolean,
		encoding.TypeUUID,
		encoding.TypeJSONB,
		encoding.TypeTimestampTZ,
		encoding.TypeDate,
		encoding.TypeTime,
	}
	for _, id := range ids {
		ir := ToIR(id, nil)
		got, err := ToStorage(nil, ir, "")
		if err != nil {
			t.Fatalf("round trip of TypeID %d: ToStorage(%v): %v", id, ir, err)
		}
		if got != id {
			t.Errorf("round trip of TypeID %d: ToStorage(ToIR(%d)) = %d", id, id, got)
		}
	}
}

func TestToStorage_UserTypeResolvesByName(t *testing.T) {
	cat := catalog.NewCatalog()
	role, err := cat.AddEnumType("UserRole", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}
	addr, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}

	// Declared names resolve case-insensitively, matching the catalog's
	// case-folded namespace.
	got, err := ToStorage(cat, prql.TypeUnknown, "userrole")
	if err != nil {
		t.Fatalf("ToStorage(enum by name): %v", err)
	}
	if got != role.TypeID {
		t.Errorf("enum TypeID = %d, want %d", got, role.TypeID)
	}

	got, err = ToStorage(cat, prql.TypeUnknown, "ADDRESS")
	if err != nil {
		t.Fatalf("ToStorage(composite by name): %v", err)
	}
	if got != addr.TypeID {
		t.Errorf("composite TypeID = %d, want %d", got, addr.TypeID)
	}
}

func TestToStorage_UnknownTypeIsSentinel(t *testing.T) {
	if _, err := ToStorage(nil, prql.TypeUnknown, "not_a_type"); !errors.Is(err, catalog.ErrUnknownType) {
		t.Fatalf("ToStorage(unknown name) = %v, want catalog.ErrUnknownType", err)
	}
	if _, err := ToStorage(nil, prql.TypeUnknown, ""); !errors.Is(err, catalog.ErrUnknownType) {
		t.Fatalf("ToStorage(empty name) = %v, want catalog.ErrUnknownType", err)
	}
}

func TestToStorage_UnimplementedTypesAreSentinel(t *testing.T) {
	for _, ir := range []prql.Type{prql.TypeArray, prql.TypeTuple, prql.TypeRange, prql.TypeNull} {
		if _, err := ToStorage(nil, ir, ""); !errors.Is(err, ErrUnimplemented) {
			t.Errorf("ToStorage(%v) = %v, want ErrUnimplemented", ir, err)
		}
	}
}

// stubProvider serves metadata-only tables by name for the schema-adapter
// tests. Schema resolution reads column names and types, never row data.
type stubProvider struct {
	tables map[string]*table.Table
}

func (p *stubProvider) GetTable(name string) (table.View, error) {
	if tbl, ok := p.tables[name]; ok {
		return tbl, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

func (p *stubProvider) GetPhysical(name string) (*table.Table, error) {
	if tbl, ok := p.tables[name]; ok {
		return tbl, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

func TestSchemaProvider_SchemaFlatColumns(t *testing.T) {
	tbl := table.NewTableWithMeta(
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	sp := NewSchemaProvider(&stubProvider{tables: map[string]*table.Table{"users": tbl}}, nil)

	cols, err := sp.Schema("users")
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("column count = %d, want 2", len(cols))
	}
	if cols[0].Name != "id" || cols[0].Type != prql.TypeInt || cols[0].FieldID != 0 {
		t.Errorf("cols[0] = %+v, want id/int/field 0", cols[0])
	}
	if cols[1].Name != "name" || cols[1].Type != prql.TypeText {
		t.Errorf("cols[1] = %+v, want name/text", cols[1])
	}
}

func TestSchemaProvider_SchemaExpandsComposite(t *testing.T) {
	cat := catalog.NewCatalog()
	addr, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}

	tbl := table.NewTableWithMeta(
		[]string{"id", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addr.TypeID},
		},
	)
	sp := NewSchemaProvider(&stubProvider{tables: map[string]*table.Table{"users": tbl}}, cat)

	cols, err := sp.Schema("users")
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if cols[1].Type != prql.TypeComposite {
		t.Fatalf("location type = %v, want TypeComposite", cols[1].Type)
	}
	if len(cols[1].Fields) != 2 {
		t.Fatalf("composite field count = %d, want 2", len(cols[1].Fields))
	}
	for i, want := range addr.Fields {
		got := cols[1].Fields[i]
		if got.Name != want.Name || got.FieldID != int(want.ID) {
			t.Errorf("field %d = {%s, field %d}, want {%s, field %d}",
				i, got.Name, got.FieldID, want.Name, want.ID)
		}
	}
	if cols[1].Fields[0].Type != prql.TypeText {
		t.Errorf("street type = %v, want TypeText", cols[1].Fields[0].Type)
	}
}

func TestSchemaProvider_EnumAdaptation(t *testing.T) {
	cat := catalog.NewCatalog()
	role, err := cat.AddEnumType("UserRole", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}

	sp := NewSchemaProvider(&stubProvider{}, cat)
	et, ok := sp.Enum("userrole")
	if !ok {
		t.Fatal("Enum(userrole) not found; resolution must be case-insensitive")
	}
	if et.ID != int(role.TypeID) {
		t.Errorf("enum ID = %d, want %d", et.ID, role.TypeID)
	}
	if len(et.Members) != 2 || et.Members[0].Name != "admin" || et.Members[0].Value != 0 ||
		et.Members[1].Name != "member" || et.Members[1].Value != 1 {
		t.Errorf("members = %+v, want declared labels with declared values", et.Members)
	}

	if _, ok := sp.Enum("nothere"); ok {
		t.Error("unknown enum name must report not-found")
	}

	nilCat := NewSchemaProvider(&stubProvider{}, nil)
	if _, ok := nilCat.Enum("userrole"); ok {
		t.Error("a nil catalog must report not-found, not panic")
	}
}

func TestSchemaProvider_UnknownTableError(t *testing.T) {
	sp := NewSchemaProvider(&stubProvider{}, nil)
	if _, err := sp.Schema("nothere"); err == nil {
		t.Fatal("an unknown table must error")
	}
}
