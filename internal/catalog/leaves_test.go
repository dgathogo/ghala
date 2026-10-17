package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for the stable FieldID / ColumnID model:
//   - Composite fields receive stable 1-based FieldIDs in declaration order.
//   - AddTable materializes physical leaf columns for composite columns with
//     durable IDs, parent links, field paths, and physical ordinals.
//   - Leaf ColumnIDs share one per-table ID space with logical columns, so
//     ParentColumnID references are unambiguous. Names are never identity.

func TestCompositeFieldIDs(t *testing.T) {
	c := NewCatalog()

	comp, err := c.AddCompositeType("addr", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	if len(comp.Fields) != 2 {
		t.Fatalf("expected 2 fields, got %d", len(comp.Fields))
	}
	if comp.Fields[0].ID != 1 || comp.Fields[0].Name != "street" ||
		comp.Fields[0].TypeID != encoding.TypeVarchar {
		t.Errorf("field 0 mismatch: %+v", comp.Fields[0])
	}
	if comp.Fields[1].ID != 2 || comp.Fields[1].Name != "zip" ||
		comp.Fields[1].TypeID != encoding.TypeInt {
		t.Errorf("field 1 mismatch: %+v", comp.Fields[1])
	}
	// not_null mapping: IsNullable unset means the field is not-null (current
	// DDL default); IsNullable: true maps to NotNull: false.
	if comp.Fields[0].NotNull != false {
		t.Errorf("field 0 NotNull = %v, want false (declared nullable)", comp.Fields[0].NotNull)
	}
	if comp.Fields[1].NotNull != true {
		t.Errorf("field 1 NotNull = %v, want true", comp.Fields[1].NotNull)
	}
}

func TestAddTableMaterializesLeaves(t *testing.T) {
	c := NewCatalog()

	inner, err := c.AddCompositeType("inner", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(inner) failed: %v", err)
	}
	outer, err := c.AddCompositeType("outer", []ColumnDef{
		{Name: "inner", TypeID: inner.TypeID, IsNullable: true},
		{Name: "label", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(outer) failed: %v", err)
	}
	role, err := c.AddEnumType("role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "role", TypeID: role.TypeID, IsNullable: false},
		{Name: "place", TypeID: outer.TypeID, IsNullable: true},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	// Logical columns are unchanged: 3 rows, ColumnIDs 1..3.
	cols, ok := c.GetColumnsByTableID(tbl.TableID)
	if !ok || len(cols) != 3 {
		t.Fatalf("expected 3 logical columns, got %d (ok=%v)", len(cols), ok)
	}
	for i, col := range cols {
		if col.ColumnID != uint16(i+1) {
			t.Errorf("logical column %d ColumnID = %d, want %d", i, col.ColumnID, i+1)
		}
	}

	// Leaves: place.inner.street, place.inner.zip, place.label — the enum and
	// scalar columns produce no leaves.
	leaves, ok := c.GetLeavesByTableID(tbl.TableID)
	if !ok {
		t.Fatal("GetLeavesByTableID failed for known table")
	}
	if len(leaves) != 3 {
		t.Fatalf("expected 3 leaves, got %d (%+v)", len(leaves), leaves)
	}

	outerInnerID := outer.Fields[0].ID
	outerLabelID := outer.Fields[1].ID
	innerStreetID := inner.Fields[0].ID
	innerZipID := inner.Fields[1].ID

	expected := []LeafColumnSchema{
		{
			ParentColumnID:  3,
			FieldPath:       []FieldID{outerInnerID, innerStreetID},
			LogicalName:     "place.inner.street",
			TypeID:          encoding.TypeVarchar,
			Nullable:        true,
			PhysicalOrdinal: 0,
		},
		{
			ParentColumnID:  3,
			FieldPath:       []FieldID{outerInnerID, innerZipID},
			LogicalName:     "place.inner.zip",
			TypeID:          encoding.TypeInt,
			Nullable:        false, // zip field is not_null even though parent is nullable
			PhysicalOrdinal: 1,
		},
		{
			ParentColumnID:  3,
			FieldPath:       []FieldID{outerLabelID},
			LogicalName:     "place.label",
			TypeID:          encoding.TypeVarchar,
			Nullable:        false,
			PhysicalOrdinal: 2,
		},
	}
	for i, want := range expected {
		got := leaves[i]
		if got.ColumnID == 0 {
			t.Errorf("leaf %d has zero ColumnID", i)
		}
		// Leaf ColumnIDs continue the logical per-table space (1..3 used).
		if got.ColumnID <= uint16(len(cols)) {
			t.Errorf("leaf %d ColumnID %d collides with logical space", i, got.ColumnID)
		}
		if got.TableID != tbl.TableID {
			t.Errorf("leaf %d TableID = %d, want %d", i, got.TableID, tbl.TableID)
		}
		if got.ParentColumnID != want.ParentColumnID {
			t.Errorf(
				"leaf %d ParentColumnID = %d, want %d",
				i,
				got.ParentColumnID,
				want.ParentColumnID,
			)
		}
		if got.LogicalName != want.LogicalName {
			t.Errorf("leaf %d LogicalName = %q, want %q", i, got.LogicalName, want.LogicalName)
		}
		if got.TypeID != want.TypeID {
			t.Errorf("leaf %d encoding.TypeID = %d, want %d", i, got.TypeID, want.TypeID)
		}
		if got.Nullable != want.Nullable {
			t.Errorf("leaf %d Nullable = %v, want %v", i, got.Nullable, want.Nullable)
		}
		if got.PhysicalOrdinal != want.PhysicalOrdinal {
			t.Errorf(
				"leaf %d PhysicalOrdinal = %d, want %d",
				i,
				got.PhysicalOrdinal,
				want.PhysicalOrdinal,
			)
		}
		if len(got.FieldPath) != len(want.FieldPath) {
			t.Fatalf("leaf %d FieldPath = %v, want %v", i, got.FieldPath, want.FieldPath)
		}
		for j := range want.FieldPath {
			if got.FieldPath[j] != want.FieldPath[j] {
				t.Errorf(
					"leaf %d FieldPath[%d] = %d, want %d",
					i,
					j,
					got.FieldPath[j],
					want.FieldPath[j],
				)
			}
		}
	}

	// Leaf ColumnIDs must be unique within the table.
	seen := make(map[uint16]bool, len(leaves))
	for _, l := range leaves {
		if seen[l.ColumnID] {
			t.Errorf("duplicate leaf ColumnID %d", l.ColumnID)
		}
		seen[l.ColumnID] = true
	}
}

func TestAddTableLeavesPerTableSpace(t *testing.T) {
	c := NewCatalog()

	addr, err := c.AddCompositeType("addr", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	if _, err := c.AddTable("t1", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "a", TypeID: addr.TypeID},
	}); err != nil {
		t.Fatalf("AddTable t1 failed: %v", err)
	}

	tbl2, err := c.AddTable("t2", 11, []ColumnDef{
		{Name: "b", TypeID: addr.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable t2 failed: %v", err)
	}

	// t2: 1 logical column (ColumnID 1), leaves start at 2 — independent of t1.
	leaves, ok := c.GetLeavesByTableID(tbl2.TableID)
	if !ok || len(leaves) != 2 {
		t.Fatalf("expected 2 leaves for t2, got %d (ok=%v)", len(leaves), ok)
	}
	if leaves[0].ColumnID != 2 || leaves[1].ColumnID != 3 {
		t.Errorf("t2 leaf ColumnIDs = %d, %d; want 2, 3", leaves[0].ColumnID, leaves[1].ColumnID)
	}
	if leaves[0].ParentColumnID != 1 || leaves[1].ParentColumnID != 1 {
		t.Errorf(
			"t2 leaf parents = %d, %d; want 1, 1",
			leaves[0].ParentColumnID,
			leaves[1].ParentColumnID,
		)
	}
}

func TestAddTableNoLeavesForScalarTables(t *testing.T) {
	c := NewCatalog()

	tbl, err := c.AddTable("plain", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "name", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	leaves, ok := c.GetLeavesByTableID(tbl.TableID)
	if !ok {
		t.Fatal("GetLeavesByTableID failed for known table")
	}
	if len(leaves) != 0 {
		t.Errorf("expected 0 leaves, got %d", len(leaves))
	}

	if _, ok := c.GetLeavesByTableID(999999); ok {
		t.Error("GetLeavesByTableID succeeded for unknown table")
	}
}

func TestAddTableRejectsUnknownColumnTypes(t *testing.T) {
	c := NewCatalog()

	if _, err := c.AddTable("bad", 10, []ColumnDef{
		{Name: "x", TypeID: encoding.TypeID(4242)},
	}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("unknown column type: expected ErrUnknownType, got %v", err)
	}

	// Reserved physical tags are not valid column types either.
	if _, err := c.AddTable("bad2", 10, []ColumnDef{
		{Name: "x", TypeID: encoding.TypeEnum},
	}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("reserved tag column type: expected ErrUnknownType, got %v", err)
	}
}

func TestAddTableRejectsDuplicateColumnNames(t *testing.T) {
	c := NewCatalog()

	if _, err := c.AddTable("dup", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "ID", TypeID: encoding.TypeVarchar},
	}); !errors.Is(err, ErrDuplicateColumnName) {
		t.Errorf("duplicate column names: expected ErrDuplicateColumnName, got %v", err)
	}
}

func TestGetLeavesReturnsCopiedFieldPaths(t *testing.T) {
	c := NewCatalog()

	addr, err := c.AddCompositeType("addr", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	tbl, err := c.AddTable("t", 10, []ColumnDef{
		{Name: "a", TypeID: addr.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	first, _ := c.GetLeavesByTableID(tbl.TableID)
	if len(first) != 1 {
		t.Fatalf("expected 1 leaf, got %d", len(first))
	}

	// Mutating a returned leaf must not corrupt catalog state.
	first[0].FieldPath[0] = FieldID(9999)

	second, _ := c.GetLeavesByTableID(tbl.TableID)
	if second[0].FieldPath[0] != addr.Fields[0].ID {
		t.Errorf("catalog FieldPath mutated through returned leaf: got %d, want %d",
			second[0].FieldPath[0], addr.Fields[0].ID)
	}
}

// TestLeafMaterializationRejectsHostileComposites verifies the leaf walk
// tolerates corrupt catalogs: cycles and over-deep chains (which only arise
// from hand-built pages, since creation-time validation forbids both) must
// produce errors, not unbounded recursion.
func TestLeafMaterializationRejectsHostileComposites(t *testing.T) {
	c := NewCatalog()

	// Cyclic pair: A -> B -> A, registered directly to bypass creation-time
	// validation (simulating a hostile catalog restore).
	a := &CompositeTypeSchema{TypeID: 100, Name: "a", Depth: 1, Fields: []CompositeField{
		{ID: 1, Name: "b_ref", TypeID: 101, NotNull: true},
	}}
	b := &CompositeTypeSchema{TypeID: 101, Name: "b", Depth: 1, Fields: []CompositeField{
		{ID: 1, Name: "a_ref", TypeID: 100, NotNull: true},
	}}
	c.restoreCompositeLocked(a)
	c.restoreCompositeLocked(b)

	if _, err := c.AddTable("cyclic", 10, []ColumnDef{
		{Name: "x", TypeID: encoding.TypeID(100)},
	}); !errors.Is(err, ErrRecursiveCompositeType) {
		t.Errorf("cyclic composite: expected ErrRecursiveCompositeType, got %v", err)
	}

	// Over-deep chain: depth 9 from the root (limit is 8).
	c2 := NewCatalog()
	prev := &CompositeTypeSchema{TypeID: 100, Name: "l1", Depth: 1, Fields: []CompositeField{
		{ID: 1, Name: "v", TypeID: encoding.TypeInt, NotNull: true},
	}}
	c2.restoreCompositeLocked(prev)
	for i := 2; i <= 12; i++ {
		name := "l" + string(rune('0'+i%10))
		next := &CompositeTypeSchema{
			TypeID: encoding.TypeID(99 + i),
			Name:   name,
			Depth:  i,
			Fields: []CompositeField{
				{ID: 1, Name: "n", TypeID: prev.TypeID, NotNull: true},
			},
		}
		c2.restoreCompositeLocked(next)
		prev = next
	}
	if _, err := c2.AddTable("deep", 10, []ColumnDef{
		{Name: "x", TypeID: prev.TypeID},
	}); !errors.Is(err, ErrCompositeDepthExceeded) {
		t.Errorf("over-deep composite: expected ErrCompositeDepthExceeded, got %v", err)
	}
}
