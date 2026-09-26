package exec

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract tests for Phase F index semantics:
// - Creating an index on a leaf path (e.g. location.zip) resolves to physical leaf column ID and succeeds
// - Creating an index on a whole composite column is rejected with ErrInvalidOperation
// - Creating an index on an enum column validates and registers declaration-order key semantics

func TestIndex_LeafPathAndCompositeRejection(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	roleEnum, err := cat.AddEnumType("user_role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	tbl, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "role", TypeID: roleEnum.TypeID},
		{Name: "location", TypeID: addrType.TypeID},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	tableData := NewTableDataWithMeta(
		[]string{"id", "role", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "role", TypeID: roleEnum.TypeID, EnumValues: roleEnum.Values},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
	)

	provider := &MockTableProvider{
		tables: map[string]*TableData{
			"users": tableData,
		},
	}
	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	// 1. Whole-composite index must be rejected with ErrInvalidOperation
	wholeIdxStmt, err := prql.ParseDDL("create index idx_loc on users [ location ]")
	if err != nil {
		t.Fatalf("ParseDDL whole composite index failed: %v", err)
	}
	err = ddl.Execute(wholeIdxStmt)
	if !errors.Is(err, ErrInvalidOperation) {
		t.Fatalf("expected ErrInvalidOperation for whole composite index, got: %v", err)
	}

	// 2. Leaf path index on location.zip must succeed
	leafIdxStmt, err := prql.ParseDDL("create index idx_zip on users [ location.zip ]")
	if err != nil {
		t.Fatalf("ParseDDL leaf path index failed: %v", err)
	}
	if err := ddl.Execute(leafIdxStmt); err != nil {
		t.Fatalf("create index on leaf path failed: %v", err)
	}

	// Verify index is registered on tableData
	idxMeta, found := FindMatchingIndex(tableData, "location.zip")
	if !found {
		t.Fatal("expected idx_zip to be found on tableData")
	}
	if idxMeta.Name != "idx_zip" {
		t.Errorf("expected idx_zip, got %s", idxMeta.Name)
	}

	// 3. Enum index on role column must succeed
	enumIdxStmt, err := prql.ParseDDL("create index idx_role on users [ role ]")
	if err != nil {
		t.Fatalf("ParseDDL enum index failed: %v", err)
	}
	if err := ddl.Execute(enumIdxStmt); err != nil {
		t.Fatalf("create index on enum failed: %v", err)
	}
	_, foundEnum := FindMatchingIndex(tableData, "role")
	if !foundEnum {
		t.Fatal("expected idx_role to be found on tableData")
	}

	_ = tbl
}
