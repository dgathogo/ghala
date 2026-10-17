package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for restricted type drops and dependency tracking:
// - Dropping an enum or composite referenced by a table column is rejected with ErrTypeInUse
// - Dropping a composite referenced as a nested field in another composite is rejected with ErrTypeInUse
// - Dropping a table removes column dependencies, allowing previously-blocked type drop
// - Dropped types are tombstoned and cannot be used by new tables or types

func TestCatalog_DropDependencies(t *testing.T) {
	cat := NewCatalog()

	// 1. Create enum and composite
	roleEnum, err := cat.AddEnumType("role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	addrType, err := cat.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	// 2. Add table referencing both
	tbl, err := cat.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "role", TypeID: roleEnum.TypeID},
		{Name: "loc", TypeID: addrType.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	// 3. Attempt to drop role -> must fail with ErrTypeInUse
	if err := cat.DropType(roleEnum.Name); !errors.Is(err, ErrTypeInUse) {
		t.Fatalf("expected ErrTypeInUse when dropping role enum in use by table, got: %v", err)
	}

	// 4. Attempt to drop address -> must fail with ErrTypeInUse
	if err := cat.DropType(addrType.Name); !errors.Is(err, ErrTypeInUse) {
		t.Fatalf("expected ErrTypeInUse when dropping address type in use by table, got: %v", err)
	}

	// 5. Create nested composite referencing address
	contactType, err := cat.AddCompositeType("contact", []ColumnDef{
		{Name: "email", TypeID: encoding.TypeVarchar},
		{Name: "home_addr", TypeID: addrType.TypeID},
	})
	if err != nil {
		t.Fatalf("AddCompositeType contact failed: %v", err)
	}

	// Drop table users to clear table references to address
	if err := cat.DropTable(tbl.TableID); err != nil {
		t.Fatalf("DropTable failed: %v", err)
	}

	// address is still in use by contactType -> must fail
	if err := cat.DropType(addrType.Name); !errors.Is(err, ErrTypeInUse) {
		t.Fatalf(
			"expected ErrTypeInUse when dropping address type in use by contact composite, got: %v",
			err,
		)
	}

	// role is no longer in use by any table or type -> can be dropped
	if err := cat.DropType(roleEnum.Name); err != nil {
		t.Fatalf("expected role drop to succeed after table drop, got: %v", err)
	}

	// Dropped role is now a tombstone; re-querying or using it should fail
	if _, ok := cat.GetEnumTypeByID(roleEnum.TypeID); ok {
		t.Fatal("expected dropped role to not be retrievable via GetEnumTypeByID")
	}

	// Drop contactType -> address can now be dropped
	if err := cat.DropType(contactType.Name); err != nil {
		t.Fatalf("DropType contact failed: %v", err)
	}

	if err := cat.DropType(addrType.Name); err != nil {
		t.Fatalf("expected address drop to succeed after contact drop, got: %v", err)
	}
}
