package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for ALTER TABLE ADD COLUMN: the new column appends to the
// table's column range, keeps existing leaf IDs stable, and survives a reload.

func TestAddColumn_AppendsAndKeepsBounds(t *testing.T) {
	c := NewCatalog()
	a, err := c.AddTable("a", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "name", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable a: %v", err)
	}
	b, err := c.AddTable("b", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	if err != nil {
		t.Fatalf("AddTable b: %v", err)
	}

	if err := c.AddColumn(a.TableID, ColumnDef{
		Name: "age", TypeID: encoding.TypeInt, IsNullable: true,
	}); err != nil {
		t.Fatalf("AddColumn: %v", err)
	}

	cols, _ := c.GetColumnsByTableID(a.TableID)
	if len(cols) != 3 {
		t.Fatalf("table a has %d columns, want 3", len(cols))
	}
	if got := c.ColumnName(&cols[2]); got != "age" {
		t.Errorf("added column name = %q, want age", got)
	}
	if cols[2].ColumnID != 3 {
		t.Errorf("added column ColumnID = %d, want 3", cols[2].ColumnID)
	}
	if !cols[2].IsNullable {
		t.Error("added column should be nullable")
	}

	// The other table's bounds must stay correct after the insertion.
	bCols, _ := c.GetColumnsByTableID(b.TableID)
	if len(bCols) != 1 || c.ColumnName(&bCols[0]) != "id" {
		t.Errorf("table b columns = %+v, want just id", bCols)
	}
}

func TestAddColumn_KeepsLeafIDsStable(t *testing.T) {
	c := NewCatalog()
	addr, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "location", TypeID: addr.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	before, _ := c.GetLeavesByTableID(tbl.TableID)
	if len(before) != 2 {
		t.Fatalf("leaves before = %d, want 2", len(before))
	}

	if err := c.AddColumn(tbl.TableID, ColumnDef{
		Name: "age", TypeID: encoding.TypeInt, IsNullable: true,
	}); err != nil {
		t.Fatalf("AddColumn: %v", err)
	}

	after, _ := c.GetLeavesByTableID(tbl.TableID)
	if len(after) != 2 {
		t.Fatalf("leaves after = %d, want 2", len(after))
	}
	for i := range before {
		if before[i].ColumnID != after[i].ColumnID {
			t.Errorf("leaf %d ColumnID changed: %d -> %d", i, before[i].ColumnID, after[i].ColumnID)
		}
	}
	// The new logical column's ID is past every existing ID (logical + leaf).
	cols, _ := c.GetColumnsByTableID(tbl.TableID)
	added := cols[len(cols)-1]
	for _, l := range after {
		if added.ColumnID <= l.ColumnID {
			t.Errorf("added ColumnID %d collides with leaf %d", added.ColumnID, l.ColumnID)
		}
	}
}

func TestAddColumn_Rejects(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	// Duplicate name.
	dup := ColumnDef{Name: "id", TypeID: encoding.TypeInt}
	if err := c.AddColumn(tbl.TableID, dup); !errors.Is(err, ErrDuplicateColumnName) {
		t.Errorf("duplicate name error = %v, want ErrDuplicateColumnName", err)
	}
	// Unknown type.
	if err := c.AddColumn(tbl.TableID, ColumnDef{Name: "x", TypeID: 60000}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("unknown type error = %v, want ErrUnknownType", err)
	}
	// Missing table.
	if err := c.AddColumn(999, ColumnDef{Name: "x", TypeID: encoding.TypeInt}); !errors.Is(err, ErrTableNotFound) {
		t.Errorf("missing table error = %v, want ErrTableNotFound", err)
	}
	// Composite column.
	addr, _ := c.AddCompositeType("address", []ColumnDef{{Name: "zip", TypeID: encoding.TypeInt}})
	comp := ColumnDef{Name: "loc", TypeID: addr.TypeID}
	if err := c.AddColumn(tbl.TableID, comp); !errors.Is(err, ErrUnsupportedColumnType) {
		t.Errorf("composite error = %v, want ErrUnsupportedColumnType", err)
	}
}

func TestAddColumn_PersistsAcrossReload(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if err := c.AddColumn(tbl.TableID, ColumnDef{
		Name: "added_at", TypeID: encoding.TypeTimestampTZ,
		Default: ColumnDefault{Kind: DefaultNow},
	}); err != nil {
		t.Fatalf("AddColumn: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	lt, ok := loaded.GetTableByName("users")
	if !ok {
		t.Fatal("users missing after reload")
	}
	cols, _ := loaded.GetColumnsByTableID(lt.TableID)
	if len(cols) != 2 || loaded.ColumnName(&cols[1]) != "added_at" {
		t.Fatalf("columns after reload = %+v", cols)
	}
	if cols[1].Default.Kind != DefaultNow {
		t.Errorf("added column default = %+v, want DefaultNow", cols[1].Default)
	}
}

func TestDropTable_RecomputesRemainingBounds(t *testing.T) {
	c := NewCatalog()
	a, _ := c.AddTable("a", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "name", TypeID: encoding.TypeVarchar},
	})
	b, _ := c.AddTable("b", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "email", TypeID: encoding.TypeVarchar},
	})
	if err := c.DropTable(a.TableID); err != nil {
		t.Fatalf("DropTable: %v", err)
	}
	cols, ok := c.GetColumnsByTableID(b.TableID)
	if !ok || len(cols) != 2 {
		t.Fatalf("table b columns = %+v, want 2", cols)
	}
	if c.ColumnName(&cols[0]) != "id" || c.ColumnName(&cols[1]) != "email" {
		t.Errorf("table b columns after drop = %q, %q", c.ColumnName(&cols[0]), c.ColumnName(&cols[1]))
	}
}
