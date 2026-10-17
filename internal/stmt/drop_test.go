package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
)

// Contract tests for dropping declared types through the DDL executor:
//
//   - Dropping a composite type or an enum removes it from the unified type
//     registry: the name no longer resolves and its TypeID is gone.
//   - Dropping an unknown name fails with the catalog's type-not-found
//     sentinel. Both drop kinds share the registry but log different catalog
//     pages; without a WAL writer the purely in-memory path succeeds quietly.

func TestDDLExecutor_DropTypeAndEnum(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	createEnum := compileDDL(t, cat, `create enum mood { happy = 0, sad = 1 }`)
	if err := ddl.Execute(createEnum); err != nil {
		t.Fatalf("create enum: %v", err)
	}
	createType := compileDDL(t, cat, `create type address { street = text, zip = int }`)
	if err := ddl.Execute(createType); err != nil {
		t.Fatalf("create type: %v", err)
	}

	enumSchema, ok := cat.GetEnumTypeByName("mood")
	if !ok {
		t.Fatal("enum missing after create")
	}
	typeSchema, ok := cat.GetCompositeTypeByName("address")
	if !ok {
		t.Fatal("composite type missing after create")
	}

	dropEnum := compileDDL(t, cat, `drop enum mood`)
	if err := ddl.Execute(dropEnum); err != nil {
		t.Fatalf("drop enum: %v", err)
	}
	if _, ok := cat.GetEnumTypeByID(enumSchema.TypeID); ok {
		t.Fatal("enum still registered after drop")
	}

	dropType := compileDDL(t, cat, `drop type address`)
	if err := ddl.Execute(dropType); err != nil {
		t.Fatalf("drop type: %v", err)
	}
	if _, ok := cat.GetCompositeTypeByID(typeSchema.TypeID); ok {
		t.Fatal("composite type still registered after drop")
	}
}

func TestDDLExecutor_DropUnknownTypeFailsWithSentinel(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	dropEnum := compileDDL(t, cat, `drop enum nothere`)
	if err := ddl.Execute(dropEnum); !errors.Is(err, catalog.ErrTypeNotFound) {
		t.Fatalf("drop unknown enum = %v, want ErrTypeNotFound", err)
	}
	dropType := compileDDL(t, cat, `drop type nothere`)
	if err := ddl.Execute(dropType); !errors.Is(err, catalog.ErrTypeNotFound) {
		t.Fatalf("drop unknown type = %v, want ErrTypeNotFound", err)
	}
}
