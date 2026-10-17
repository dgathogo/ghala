package catalog

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func TestCatalogConstants(t *testing.T) {
	tests := []struct {
		name     string
		pageID   uint32
		expected uint32
	}{
		{"SysTablesPageID", SysTablesPageID, 2},
		{"SysColumnsPageID", SysColumnsPageID, 3},
		{"SysIndexesPageID", SysIndexesPageID, 4},
		{"SysTypesPageID", SysTypesPageID, 5},
		{"SysEnumsPageID", SysEnumsPageID, 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pageID != tt.expected {
				t.Errorf("expected %s = %d, got %d", tt.name, tt.expected, tt.pageID)
			}
		})
	}
}

func TestCatalogBootstrapSystemTables(t *testing.T) {
	c := NewCatalog()

	expectedTables := []struct {
		id          uint32
		name        string
		rootPageID  uint32
		columnCount int
	}{
		{SysTablesTableID, "sys_tables", SysTablesPageID, 4},
		{SysColumnsTableID, "sys_columns", SysColumnsPageID, 6},
		{SysIndexesTableID, "sys_indexes", SysIndexesPageID, 5},
		{SysTypesTableID, "sys_types", SysTypesPageID, 3},
		{SysEnumsTableID, "sys_enums", SysEnumsPageID, 4},
	}

	for _, tt := range expectedTables {
		t.Run(tt.name, func(t *testing.T) {
			tbl, ok := c.GetTableByName(tt.name)
			if !ok {
				t.Fatalf("table %q not found in bootstrap catalog", tt.name)
			}
			if tbl.TableID != tt.id {
				t.Errorf("table %q ID mismatch: expected %d, got %d", tt.name, tt.id, tbl.TableID)
			}
			if tbl.RootPageID != tt.rootPageID {
				t.Errorf(
					"table %q root page mismatch: expected %d, got %d",
					tt.name,
					tt.rootPageID,
					tbl.RootPageID,
				)
			}
			if int(tbl.ColumnCount) != tt.columnCount {
				t.Errorf(
					"table %q column count mismatch: expected %d, got %d",
					tt.name,
					tt.columnCount,
					tbl.ColumnCount,
				)
			}

			// Also verify GetTableByID
			tblByID, ok := c.GetTableByID(tt.id)
			if !ok {
				t.Fatalf("table with ID %d not found via GetTableByID", tt.id)
			}
			if tblByID.TableID != tt.id {
				t.Errorf("expected table ID %d, got %d", tt.id, tblByID.TableID)
			}

			// Verify TableName resolver
			name := c.TableName(tbl)
			if name != tt.name {
				t.Errorf("TableName mismatch: expected %q, got %q", tt.name, name)
			}

			// Verify IsSystemTable
			if !c.IsSystemTable(tt.id) {
				t.Errorf("expected IsSystemTable(%d) to be true", tt.id)
			}
		})
	}
}

func TestCatalogBootstrapColumnDefinitions(t *testing.T) {
	c := NewCatalog()

	t.Run("sys_tables columns", func(t *testing.T) {
		cols, ok := c.GetColumnsByTableID(SysTablesTableID)
		if !ok {
			t.Fatal("columns for sys_tables not found")
		}
		expected := []struct {
			name     string
			typeID   encoding.TypeID
			nullable bool
		}{
			{"table_id", encoding.TypeInt, false},
			{"table_name", encoding.TypeVarchar, false},
			{"root_page_id", encoding.TypeInt, false},
			{"created_at", encoding.TypeTimestampTZ, false},
		}
		if len(cols) != len(expected) {
			t.Fatalf("expected %d columns, got %d", len(expected), len(cols))
		}
		for i, exp := range expected {
			name := c.ColumnName(&cols[i])
			if name != exp.name {
				t.Errorf("col %d name: expected %q, got %q", i, exp.name, name)
			}
			if cols[i].TypeID != exp.typeID {
				t.Errorf("col %d type: expected %d, got %d", i, exp.typeID, cols[i].TypeID)
			}
			if cols[i].IsNullable != exp.nullable {
				t.Errorf(
					"col %d nullable: expected %v, got %v",
					i,
					exp.nullable,
					cols[i].IsNullable,
				)
			}
		}
	})

	t.Run("sys_columns columns", func(t *testing.T) {
		cols, ok := c.GetColumnsByTableID(SysColumnsTableID)
		if !ok {
			t.Fatal("columns for sys_columns not found")
		}
		expected := []struct {
			name   string
			typeID encoding.TypeID
		}{
			{"table_id", encoding.TypeInt},
			{"column_id", encoding.TypeInt},
			{"column_name", encoding.TypeVarchar},
			{"type_id", encoding.TypeInt},
			{"is_nullable", encoding.TypeBoolean},
			{"field_offset", encoding.TypeInt},
		}
		if len(cols) != len(expected) {
			t.Fatalf("expected %d columns, got %d", len(expected), len(cols))
		}
		for i, exp := range expected {
			name := c.ColumnName(&cols[i])
			if name != exp.name {
				t.Errorf("col %d name: expected %q, got %q", i, exp.name, name)
			}
			if cols[i].TypeID != exp.typeID {
				t.Errorf("col %d type: expected %d, got %d", i, exp.typeID, cols[i].TypeID)
			}
		}
	})

	t.Run("sys_indexes columns", func(t *testing.T) {
		cols, ok := c.GetColumnsByTableID(SysIndexesTableID)
		if !ok {
			t.Fatal("columns for sys_indexes not found")
		}
		expectedNames := []string{"index_id", "table_id", "index_name", "root_page_id", "is_unique"}
		if len(cols) != len(expectedNames) {
			t.Fatalf("expected %d columns, got %d", len(expectedNames), len(cols))
		}
		for i, expName := range expectedNames {
			if c.ColumnName(&cols[i]) != expName {
				t.Errorf("col %d expected %q, got %q", i, expName, c.ColumnName(&cols[i]))
			}
		}
	})

	t.Run("sys_types columns", func(t *testing.T) {
		cols, ok := c.GetColumnsByTableID(SysTypesTableID)
		if !ok {
			t.Fatal("columns for sys_types not found")
		}
		expectedNames := []string{"type_id", "type_name", "field_count"}
		if len(cols) != len(expectedNames) {
			t.Fatalf("expected %d columns, got %d", len(expectedNames), len(cols))
		}
		for i, expName := range expectedNames {
			if c.ColumnName(&cols[i]) != expName {
				t.Errorf("col %d expected %q, got %q", i, expName, c.ColumnName(&cols[i]))
			}
		}
	})

	t.Run("sys_enums columns", func(t *testing.T) {
		cols, ok := c.GetColumnsByTableID(SysEnumsTableID)
		if !ok {
			t.Fatal("columns for sys_enums not found")
		}
		expectedNames := []string{"enum_id", "enum_name", "value_index", "value_string"}
		if len(cols) != len(expectedNames) {
			t.Fatalf("expected %d columns, got %d", len(expectedNames), len(cols))
		}
		for i, expName := range expectedNames {
			if c.ColumnName(&cols[i]) != expName {
				t.Errorf("col %d expected %q, got %q", i, expName, c.ColumnName(&cols[i]))
			}
		}
	})
}

func TestCatalogUserTableRegistration(t *testing.T) {
	c := NewCatalog()

	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "username", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "balance", TypeID: encoding.TypeDecimal, IsNullable: false},
	}

	tbl, err := c.AddTable("users", 10, cols)
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	if tbl.TableID <= SysEnumsTableID {
		t.Errorf("expected user table ID > %d, got %d", SysEnumsTableID, tbl.TableID)
	}
	if c.IsSystemTable(tbl.TableID) {
		t.Errorf("user table should not be marked as system table")
	}

	// Lookup by name
	foundTbl, ok := c.GetTableByName("users")
	if !ok {
		t.Fatal("users table not found by name")
	}
	if foundTbl.TableID != tbl.TableID {
		t.Errorf("table ID mismatch: expected %d, got %d", tbl.TableID, foundTbl.TableID)
	}
	if foundTbl.RootPageID != 10 {
		t.Errorf("root page ID mismatch: expected 10, got %d", foundTbl.RootPageID)
	}

	// Lookup columns
	tableCols, ok := c.GetColumnsByTableID(tbl.TableID)
	if !ok {
		t.Fatal("columns not found for users table")
	}
	if len(tableCols) != 4 {
		t.Fatalf("expected 4 columns, got %d", len(tableCols))
	}
	for i, exp := range cols {
		if c.ColumnName(&tableCols[i]) != exp.Name {
			t.Errorf(
				"col %d name mismatch: expected %q, got %q",
				i,
				exp.Name,
				c.ColumnName(&tableCols[i]),
			)
		}
		if tableCols[i].TypeID != exp.TypeID {
			t.Errorf(
				"col %d type mismatch: expected %d, got %d",
				i,
				exp.TypeID,
				tableCols[i].TypeID,
			)
		}
		if tableCols[i].IsNullable != exp.IsNullable {
			t.Errorf(
				"col %d nullable mismatch: expected %v, got %v",
				i,
				exp.IsNullable,
				tableCols[i].IsNullable,
			)
		}
	}

	// Duplicate table name rejection
	_, err = c.AddTable("users", 11, cols)
	if !errors.Is(err, ErrTableAlreadyExists) {
		t.Errorf("expected ErrTableAlreadyExists, got %v", err)
	}
}

func TestCatalogNotFoundHandling(t *testing.T) {
	c := NewCatalog()

	if _, ok := c.GetTableByName("nonexistent"); ok {
		t.Error("expected false for nonexistent table name")
	}
	if _, ok := c.GetTableByID(9999); ok {
		t.Error("expected false for nonexistent table ID")
	}
	if _, ok := c.GetColumnsByTableID(9999); ok {
		t.Error("expected false for nonexistent table columns")
	}
}

func TestCatalog_BoundsCheckingAndSafety(t *testing.T) {
	c := NewCatalog()

	// 1. Table with NameOffset beyond arena length must not panic
	corruptTbl1 := &TableSchema{
		TableID:    100,
		NameOffset: 999999,
		NameLen:    10,
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("TableName panicked on out-of-bounds NameOffset: %v", r)
		}
	}()
	if name := c.TableName(corruptTbl1); name != "" {
		t.Errorf("expected empty string for out-of-bounds NameOffset, got %q", name)
	}

	// 2. Table with NameOffset + NameLen exceeding arena length
	corruptTbl2 := &TableSchema{
		TableID:    101,
		NameOffset: uint32(len(c.arena) - 2),
		NameLen:    10,
	}
	if name := c.TableName(corruptTbl2); name != "" {
		t.Errorf("expected empty string for overflowing NameLen, got %q", name)
	}

	// 3. Column with NameOffset beyond arena length
	corruptCol := &ColumnSchema{
		ColumnID:   1,
		NameOffset: 999999,
		NameLen:    10,
	}
	if name := c.ColumnName(corruptCol); name != "" {
		t.Errorf("expected empty string for out-of-bounds col NameOffset, got %q", name)
	}

	// 4. Lifetime across arena reallocation
	tbl, err := c.AddTable("persistent_table", 20, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	initialName := c.TableName(tbl)
	if initialName != "persistent_table" {
		t.Fatalf("expected persistent_table, got %q", initialName)
	}

	// Force arena reallocation by adding many tables with large names
	for i := range 100 {
		_, err := c.AddTable(
			fmt.Sprintf("table_with_very_long_name_to_force_arena_growth_%04d", i),
			uint32(100+i),
			nil,
		)
		if err != nil {
			t.Fatalf("AddTable %d failed: %v", i, err)
		}
	}

	// TableName on the original tbl descriptor must still resolve correctly
	nameAfterGrowth := c.TableName(tbl)
	if nameAfterGrowth != "persistent_table" {
		t.Errorf("TableName after arena growth = %q, expected persistent_table", nameAfterGrowth)
	}
	// String captured prior to reallocation must also retain its value without memory corruption
	if initialName != "persistent_table" {
		t.Errorf("initialName corrupted after arena reallocation: %q", initialName)
	}
}
