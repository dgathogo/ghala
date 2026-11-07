package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for ALTER TABLE DROP COLUMN: the column is removed from the
// table's range, other tables' bounds stay correct, and key columns are refused.

func TestDropColumn_RemovesAndKeepsBounds(t *testing.T) {
	c := NewCatalog()
	a, err := c.AddTable("a", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "name", TypeID: encoding.TypeVarchar},
		{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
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

	if err := c.DropColumn(a.TableID, "name"); err != nil {
		t.Fatalf("DropColumn: %v", err)
	}

	cols, _ := c.GetColumnsByTableID(a.TableID)
	if len(cols) != 2 {
		t.Fatalf("table a has %d columns, want 2", len(cols))
	}
	if c.ColumnName(&cols[0]) != "id" || c.ColumnName(&cols[1]) != "age" {
		t.Errorf("remaining columns = [%q %q], want [id age]",
			c.ColumnName(&cols[0]), c.ColumnName(&cols[1]))
	}

	// The other table's bounds must stay correct after the removal.
	bCols, _ := c.GetColumnsByTableID(b.TableID)
	if len(bCols) != 1 || c.ColumnName(&bCols[0]) != "id" {
		t.Errorf("table b columns = %+v, want just id", bCols)
	}
}

func TestDropColumn_Rejects(t *testing.T) {
	c := NewCatalog()
	a, err := c.AddTable("a", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "name", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	if err := c.DropColumn(a.TableID, "id"); !errors.Is(err, ErrInvalidColumnDrop) {
		t.Errorf("drop primary key: err = %v, want ErrInvalidColumnDrop", err)
	}
	if err := c.DropColumn(a.TableID, "missing"); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("drop missing: err = %v, want ErrColumnNotFound", err)
	}
}
