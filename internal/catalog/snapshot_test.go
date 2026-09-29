package catalog

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func TestCatalog_SnapshotRestore(t *testing.T) {
	cat := NewCatalog()

	// Add an enum and table
	e, err := cat.AddEnumType("Role", []string{"Admin", "User"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	_, err = cat.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "role", TypeID: e.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	// Snapshot state
	snap := cat.Snapshot()

	// Mutate catalog: add another table and another type
	_, err = cat.AddEnumType("Status", []string{"Active"})
	if err != nil {
		t.Fatalf("AddEnumType 2 failed: %v", err)
	}
	_, err = cat.AddTable("orders", 11, []ColumnDef{
		{Name: "order_id", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddTable 2 failed: %v", err)
	}

	if _, ok := cat.GetTableByName("orders"); !ok {
		t.Fatal("expected orders table")
	}

	// Restore snapshot
	cat.Restore(snap)

	// Verify orders and Status are gone
	if _, ok := cat.GetTableByName("orders"); ok {
		t.Fatal("expected orders table to be reverted")
	}
	if _, ok := cat.GetEnumTypeByName("status"); ok {
		t.Fatal("expected status enum to be reverted")
	}

	// Verify original users table and Role enum are intact
	if _, ok := cat.GetTableByName("users"); !ok {
		t.Fatal("expected users table to be preserved")
	}
	if _, ok := cat.GetEnumTypeByName("role"); !ok {
		t.Fatal("expected role enum to be preserved")
	}
}
