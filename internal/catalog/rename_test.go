package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// TestRenameTable covers renaming a table: the name changes, foreign-key
// references to it follow, and the change survives a serialize/deserialize
// round trip.
func TestRenameTable(t *testing.T) {
	c := NewCatalog()
	users, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	if err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	posts, err := c.AddTable("posts", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name:       "user_id",
			TypeID:     encoding.TypeInt,
			ForeignKey: &ForeignKey{RefTable: "users", RefColumn: "id"},
		},
	})
	if err != nil {
		t.Fatalf("AddTable posts: %v", err)
	}

	if err := c.RenameTable(users.TableID, "people"); err != nil {
		t.Fatalf("RenameTable: %v", err)
	}
	if _, ok := c.GetTableByName("people"); !ok {
		t.Error("renamed table not found by its new name")
	}
	if _, ok := c.GetTableByName("users"); ok {
		t.Error("old table name still resolves")
	}

	// The foreign key that referenced the old name follows the rename.
	cols, ok := c.GetColumnsByTableID(posts.TableID)
	if !ok {
		t.Fatal("posts columns not found")
	}
	if cols[1].ForeignKey == nil || cols[1].ForeignKey.RefTable != "people" {
		t.Errorf("fk RefTable = %+v, want people", cols[1].ForeignKey)
	}

	// The rename survives a round trip.
	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages: %v", err)
	}
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog: %v", err)
	}
	if _, ok := loaded.GetTableByName("people"); !ok {
		t.Error("renamed table lost across reload")
	}
	lcols, _ := loaded.GetColumnsByTableID(posts.TableID)
	if lcols[1].ForeignKey == nil || lcols[1].ForeignKey.RefTable != "people" {
		t.Errorf("reloaded fk RefTable = %+v, want people", lcols[1].ForeignKey)
	}
}

// TestRenameTable_Rejects covers the rename guards.
func TestRenameTable_Rejects(t *testing.T) {
	c := NewCatalog()
	users, err := c.AddTable("users", 10, []ColumnDef{{Name: "id", TypeID: encoding.TypeInt}})
	if err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if _, err := c.AddTable("posts", 11, []ColumnDef{{Name: "id", TypeID: encoding.TypeInt}}); err != nil {
		t.Fatalf("AddTable posts: %v", err)
	}

	if err := c.RenameTable(users.TableID, "posts"); !errors.Is(err, ErrTableAlreadyExists) {
		t.Errorf("rename to an existing name = %v, want ErrTableAlreadyExists", err)
	}
	if err := c.RenameTable(9999, "x"); !errors.Is(err, ErrTableNotFound) {
		t.Errorf("rename an unknown table = %v, want ErrTableNotFound", err)
	}
	if err := c.RenameTable(SysTablesTableID, "x"); !errors.Is(err, ErrSystemTableLocked) {
		t.Errorf("rename a system table = %v, want ErrSystemTableLocked", err)
	}
}
