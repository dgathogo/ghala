package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests in this file validate the following requirements:
//
// "Flattened Composite Types (CREATE TYPE)
//  * Defined via CREATE TYPE address (street TEXT, zip INT).
//  * In CREATE TABLE person (id INT, location address), nested struct fields are
//    flattened into contiguous column offsets in the parent record.
//  * Nested Nulls: If a composite struct is NULL, all of its leaf field bits in the
//    Bitmap Null Vector are marked as 1 (NULL)."

func TestCompositeType_RegistrationAndLookup(t *testing.T) {
	c := NewCatalog()

	fields := []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	}

	comp, err := c.AddCompositeType("address", fields)
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	if comp == nil || comp.Name != "address" || len(comp.Fields) != 2 {
		t.Fatalf("invalid composite type returned: %+v", comp)
	}
	if comp.TypeID <= encoding.TypeComposite {
		t.Errorf(
			"expected user composite encoding.TypeID > %d, got %d",
			encoding.TypeComposite,
			comp.TypeID,
		)
	}

	// Lookup by name
	found, ok := c.GetCompositeTypeByName("address")
	if !ok || found.TypeID != comp.TypeID {
		t.Errorf("GetCompositeTypeByName failed: %+v", found)
	}

	// Lookup by ID
	foundByID, ok := c.GetCompositeTypeByID(comp.TypeID)
	if !ok || foundByID.Name != "address" {
		t.Errorf("GetCompositeTypeByID failed: %+v", foundByID)
	}

	// Duplicate registration error
	if _, err := c.AddCompositeType("address", fields); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("expected ErrTypeAlreadyExists, got %v", err)
	}

	// Empty fields error
	if _, err := c.AddCompositeType("empty_type", nil); !errors.Is(err, ErrEmptyCompositeType) {
		t.Errorf("expected ErrEmptyCompositeType, got %v", err)
	}
}

func TestCompositeType_Flattening(t *testing.T) {
	c := NewCatalog()

	// Define address (street VARCHAR, zip INT)
	addrType, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType address failed: %v", err)
	}

	// Define person (id INT, location address, active BOOL)
	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addrType.TypeID, IsNullable: true},
		{Name: "active", TypeID: encoding.TypeBoolean, IsNullable: false},
	}

	flattened, mappings, err := c.FlattenColumns(cols)
	if err != nil {
		t.Fatalf("FlattenColumns failed: %v", err)
	}

	// Expected 4 leaf columns: id, location.street, location.zip, active
	if len(flattened) != 4 {
		t.Fatalf("expected 4 flattened columns, got %d", len(flattened))
	}

	expectedCols := []struct {
		name   string
		typeID encoding.TypeID
	}{
		{"id", encoding.TypeInt},
		{"location.street", encoding.TypeVarchar},
		{"location.zip", encoding.TypeInt},
		{"active", encoding.TypeBoolean},
	}

	for i, exp := range expectedCols {
		got := flattened[i]
		if got.Name != exp.name || got.TypeID != exp.typeID {
			t.Errorf("column %d: got %s (%d), expected %s (%d)",
				i, got.Name, got.TypeID, exp.name, exp.typeID)
		}
	}

	// Verify mappings for location
	if len(mappings) != 1 {
		t.Fatalf("expected 1 composite mapping, got %d", len(mappings))
	}
	m := mappings[0]
	if m.ParentName != "location" || m.ParentIndex != 0 || m.StartLeafIndex != 1 ||
		m.LeafCount != 2 {
		t.Errorf("unexpected composite mapping: %+v", m)
	}
}

func TestCompositeType_NestedNullMapping(t *testing.T) {
	c := NewCatalog()

	addrType, _ := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: true},
	})

	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addrType.TypeID, IsNullable: true},
		{Name: "active", TypeID: encoding.TypeBoolean, IsNullable: false},
	}

	_, mappings, err := c.FlattenColumns(cols)
	if err != nil {
		t.Fatalf("FlattenColumns failed: %v", err)
	}

	nb := page.NewNullBitmap(4)
	nb.SetParentCount(len(mappings))

	// Case 1: Entire composite struct "location" is NULL
	SetCompositeNull(nb, mappings[0])

	// All leaf fields (indices 1 and 2) must be NULL
	if !nb.IsNull(1) || !nb.IsNull(2) {
		t.Errorf("leaf fields 1 and 2 must be NULL when parent is NULL")
	}
	// Parent-null flag must be set
	if !IsCompositeNull(nb, mappings[0]) {
		t.Errorf("IsCompositeNull must be true")
	}

	// Case 2: Individual child field is NULL, but struct itself is NOT NULL
	nb.Reset()
	nb.SetNull(2) // only zip is NULL

	if !nb.IsNull(2) {
		t.Errorf("leaf field 2 must be NULL")
	}
	if nb.IsNull(1) {
		t.Errorf("leaf field 1 should NOT be NULL")
	}
	if IsCompositeNull(nb, mappings[0]) {
		t.Errorf("IsCompositeNull must be false when only child is NULL")
	}
}

func TestCompositeType_PersistenceSysTypes(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "comp_test.db")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	c := NewCatalog()
	_, err = c.AddCompositeType("geo_point", []ColumnDef{
		{Name: "lat", TypeID: encoding.TypeDouble, IsNullable: false},
		{Name: "lon", TypeID: encoding.TypeDouble, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	// Save to disk (SysTypesPageID sys_types populated)
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Reload catalog from disk
	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	// Verify geo_point is recovered
	geo, ok := loaded.GetCompositeTypeByName("geo_point")
	if !ok {
		t.Fatalf("geo_point composite type missing after LoadCatalog")
	}
	if geo.Name != "geo_point" || len(geo.Fields) != 2 {
		t.Errorf("unexpected loaded geo_point: %+v", geo)
	}
	if geo.Fields[0].Name != "lat" || geo.Fields[1].Name != "lon" {
		t.Errorf("unexpected fields: %+v", geo.Fields)
	}
}

func TestCompositeType_RecursiveDetection(t *testing.T) {
	c := NewCatalog()

	// Nested composite type: address inside company
	addrType, _ := c.AddCompositeType("addr", []ColumnDef{
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})

	companyType, err := c.AddCompositeType("company", []ColumnDef{
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "hq", TypeID: addrType.TypeID, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType company failed: %v", err)
	}

	cols := []ColumnDef{
		{Name: "corp", TypeID: companyType.TypeID, IsNullable: false},
	}

	flattened, _, err := c.FlattenColumns(cols)
	if err != nil {
		t.Fatalf("FlattenColumns nested failed: %v", err)
	}
	if len(flattened) != 2 {
		t.Fatalf("expected 2 flattened columns (corp.name, corp.hq.zip), got %d", len(flattened))
	}
	if flattened[0].Name != "corp.name" || flattened[1].Name != "corp.hq.zip" {
		t.Errorf("unexpected flattened names: %s, %s", flattened[0].Name, flattened[1].Name)
	}
}
