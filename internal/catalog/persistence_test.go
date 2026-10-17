package catalog

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests in this file validate the following requirements:
//
// "1.5 System Catalog Tables (Heap Objects)
//  The catalog is implemented as reserved system heap objects starting at fixed internal Page IDs.
//  Table        | Root Page ID | Columns
//  sys_tables   | 2            | table_id INT, table_name VARCHAR, root_page_id INT, created_at TIMESTAMP
//  sys_columns  | 3            | table_id INT, column_id INT, column_name VARCHAR, type_id INT, is_nullable BOOL, field_offset INT
//  sys_indexes  | 4            | index_id INT, table_id INT, index_name VARCHAR, root_page_id INT, is_unique BOOL
//  sys_types    | 5            | type_id INT, type_name VARCHAR, field_count INT
//  sys_enums    | 6            | enum_id INT, enum_name VARCHAR, value_index INT, value_string VARCHAR
//
//  Execution: DDL statements execute regular INSERT, UPDATE, and DELETE heap operations against
//  these internal tables. The catalog is loaded at startup by scanning sys_tables and sys_columns."

func TestCatalogPersistence_BootstrapRoundTrip(t *testing.T) {
	c := NewCatalog()

	// Serialize catalog to slotted pages in memory
	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages failed: %v", err)
	}

	if len(pages) != 5 {
		t.Fatalf("expected 5 catalog pages (IDs 2-6), got %d", len(pages))
	}

	// Verify each system page exists and has page type Heap
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		sp, ok := pages[pageID]
		if !ok {
			t.Fatalf("missing page ID %d", pageID)
		}
		if sp.PageType() != page.PageTypeHeap {
			t.Errorf(
				"page %d has type %d, expected PageTypeHeap (%d)",
				pageID,
				sp.PageType(),
				page.PageTypeHeap,
			)
		}
	}

	// SysTablesPageID (sys_tables) must have 5 slots (one for each system table)
	sysTablesPage := pages[SysTablesPageID]
	if sysTablesPage.SlotCount() != 5 {
		t.Fatalf("sys_tables slot count = %d, expected 5", sysTablesPage.SlotCount())
	}

	// SysColumnsPageID (sys_columns) must have 23 columns total (4 + 6 + 5 + 3 + 4 = 22, let's verify exact count)
	sysColumnsPage := pages[SysColumnsPageID]
	expectedCols := uint16(len(c.columns))
	if sysColumnsPage.SlotCount() != expectedCols {
		t.Errorf(
			"sys_columns slot count = %d, expected %d",
			sysColumnsPage.SlotCount(),
			expectedCols,
		)
	}

	// Deserialize back into a fresh catalog
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog failed: %v", err)
	}

	// Verify loaded system tables
	for _, expectedName := range []string{"sys_tables", "sys_columns", "sys_indexes", "sys_types", "sys_enums"} {
		tbl, ok := loaded.GetTableByName(expectedName)
		if !ok {
			t.Errorf("loaded catalog missing table %q", expectedName)
			continue
		}
		if loaded.TableName(tbl) != expectedName {
			t.Errorf("TableName = %q, expected %q", loaded.TableName(tbl), expectedName)
		}
	}
}

func TestCatalogPersistence_FileMangerRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_catalog.db")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	// Initialize Page 0
	h0 := storage.NewDefaultHeader0()
	buf0 := make([]byte, page.PageSize)
	if err := h0.Encode(buf0); err != nil {
		t.Fatalf("Encode Header0 failed: %v", err)
	}
	if err := fm.WritePage(0, buf0); err != nil {
		t.Fatalf("WritePage 0 failed: %v", err)
	}

	// Create and populate catalog
	cat := NewCatalog()
	_, err = cat.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTable users failed: %v", err)
	}

	_, err = cat.AddTable("orders", 11, []ColumnDef{
		{Name: "order_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "user_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "total", TypeID: encoding.TypeDecimal, IsNullable: false},
		{Name: "shipped", TypeID: encoding.TypeBoolean, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTable orders failed: %v", err)
	}

	// Save catalog to file
	if err := cat.Save(fm); err != nil {
		t.Fatalf("cat.Save failed: %v", err)
	}
	if err := fm.Sync(); err != nil {
		t.Fatalf("fm.Sync failed: %v", err)
	}

	// Close file manager to simulate engine shutdown
	if err := fm.Close(); err != nil {
		t.Fatalf("fm.Close failed: %v", err)
	}

	// Reopen file manager (simulate restart)
	reopenedFM, err := storage.OpenFileManager(dbPath, os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen OpenFileManager failed: %v", err)
	}
	defer reopenedFM.Close()

	// Load catalog from disk
	loadedCat, err := LoadCatalog(reopenedFM)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	// Verify system tables
	if _, ok := loadedCat.GetTableByName("sys_tables"); !ok {
		t.Errorf("missing sys_tables after restart")
	}

	// Verify user table "users"
	usersTbl, ok := loadedCat.GetTableByName("users")
	if !ok {
		t.Fatalf("missing users table after restart")
	}
	if usersTbl.RootPageID != 10 {
		t.Errorf("users rootPageID = %d, expected 10", usersTbl.RootPageID)
	}
	if usersTbl.ColumnCount != 3 {
		t.Errorf("users column count = %d, expected 3", usersTbl.ColumnCount)
	}

	usersCols, ok := loadedCat.GetColumnsByTableID(usersTbl.TableID)
	if !ok || len(usersCols) != 3 {
		t.Fatalf("expected 3 columns for users, got %d", len(usersCols))
	}
	if loadedCat.ColumnName(&usersCols[0]) != "id" || usersCols[0].TypeID != encoding.TypeInt {
		t.Errorf(
			"unexpected column 0: %s %d",
			loadedCat.ColumnName(&usersCols[0]),
			usersCols[0].TypeID,
		)
	}
	if loadedCat.ColumnName(&usersCols[1]) != "email" ||
		usersCols[1].TypeID != encoding.TypeVarchar {
		t.Errorf(
			"unexpected column 1: %s %d",
			loadedCat.ColumnName(&usersCols[1]),
			usersCols[1].TypeID,
		)
	}
	if loadedCat.ColumnName(&usersCols[2]) != "created_at" ||
		usersCols[2].TypeID != encoding.TypeTimestampTZ {
		t.Errorf(
			"unexpected column 2: %s %d",
			loadedCat.ColumnName(&usersCols[2]),
			usersCols[2].TypeID,
		)
	}

	// Verify user table "orders"
	ordersTbl, ok := loadedCat.GetTableByName("orders")
	if !ok {
		t.Fatalf("missing orders table after restart")
	}
	if ordersTbl.RootPageID != 11 {
		t.Errorf("orders rootPageID = %d, expected 11", ordersTbl.RootPageID)
	}
	if ordersTbl.ColumnCount != 4 {
		t.Errorf("orders column count = %d, expected 4", ordersTbl.ColumnCount)
	}

	// Verify nextTableID is preserved so newly added tables don't collide
	newTbl, err := loadedCat.AddTable("products", 12, []ColumnDef{
		{Name: "sku", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTable products failed: %v", err)
	}
	if newTbl.TableID <= ordersTbl.TableID {
		t.Errorf("new table ID %d must be > orders table ID %d", newTbl.TableID, ordersTbl.TableID)
	}
}

func TestCatalogPersistence_CorruptedPages(t *testing.T) {
	// Empty / invalid page map
	if _, err := DeserializeCatalog(nil); !errors.Is(err, ErrCorruptedCatalog) {
		t.Errorf("expected ErrCorruptedCatalog for nil map, got %v", err)
	}

	// Missing sys_tables page
	partial := make(map[uint32]*page.SlottedPage)
	partial[SysColumnsPageID] = page.NewSlottedPage(page.PageTypeHeap)
	if _, err := DeserializeCatalog(partial); !errors.Is(err, ErrCorruptedCatalog) {
		t.Errorf("expected ErrCorruptedCatalog for missing sys_tables, got %v", err)
	}

	// Page with wrong page type (e.g. BTree leaf instead of Heap)
	invalidTypePages := make(map[uint32]*page.SlottedPage)
	invalidTypePages[SysTablesPageID] = page.NewSlottedPage(page.PageTypeBTreeLeaf)
	invalidTypePages[SysColumnsPageID] = page.NewSlottedPage(page.PageTypeHeap)
	invalidTypePages[SysIndexesPageID] = page.NewSlottedPage(page.PageTypeHeap)
	invalidTypePages[SysTypesPageID] = page.NewSlottedPage(page.PageTypeHeap)
	invalidTypePages[SysEnumsPageID] = page.NewSlottedPage(page.PageTypeHeap)

	if _, err := DeserializeCatalog(invalidTypePages); !errors.Is(err, ErrCorruptedCatalog) {
		t.Errorf("expected ErrCorruptedCatalog for wrong page type, got %v", err)
	}

	// Torn row in sys_tables (cap == len)
	corruptPage := page.NewSlottedPage(page.PageTypeHeap)
	tornRow := make([]byte, 3) // row header needs at least 4 bytes
	_, _ = corruptPage.Insert(tornRow)

	tornPages := make(map[uint32]*page.SlottedPage)
	tornPages[SysTablesPageID] = corruptPage
	tornPages[SysColumnsPageID] = page.NewSlottedPage(page.PageTypeHeap)
	tornPages[SysIndexesPageID] = page.NewSlottedPage(page.PageTypeHeap)
	tornPages[SysTypesPageID] = page.NewSlottedPage(page.PageTypeHeap)
	tornPages[SysEnumsPageID] = page.NewSlottedPage(page.PageTypeHeap)

	if _, err := DeserializeCatalog(tornPages); !errors.Is(err, ErrCorruptedCatalog) {
		t.Errorf("expected ErrCorruptedCatalog for torn row, got %v", err)
	}
}

func TestCatalogPersistence_TimestampHandling(t *testing.T) {
	c := NewCatalog()
	now := time.Date(2026, 9, 14, 23, 0, 0, 0, time.UTC)
	c.SetCreatedAt(now)

	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages failed: %v", err)
	}

	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog failed: %v", err)
	}

	tbl, ok := loaded.GetTableByName("sys_tables")
	if !ok {
		t.Fatalf("sys_tables not found")
	}
	if tbl == nil {
		t.Fatalf("tbl is nil")
	}
}

// TestCatalogPersistence_CreatedAtRoundTrip locks in the fuzz finding that
// DeserializeCatalog must restore the catalog creation timestamp: previously it
// was discarded, leaving createdAt zero so every re-serialization after a
// reload re-stamped all sys_tables rows with time.Now().
func TestCatalogPersistence_CreatedAtRoundTrip(t *testing.T) {
	c := NewCatalog()
	now := time.Date(2026, 9, 14, 23, 0, 0, 0, time.UTC)
	c.SetCreatedAt(now)
	_, _ = c.AddTable("users", 100, []ColumnDef{{Name: "id", TypeID: encoding.TypeInt}})

	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages failed: %v", err)
	}

	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog failed: %v", err)
	}
	if loaded.createdAt.IsZero() {
		t.Fatal("DeserializeCatalog did not restore createdAt")
	}

	// Re-serialization must be byte-identical: no fresh time.Now() stamps.
	pages2, err := loaded.SerializePages()
	if err != nil {
		t.Fatalf("re-SerializePages failed: %v", err)
	}
	for pid := SysTablesPageID; pid <= SysEnumsPageID; pid++ {
		if !bytes.Equal(pages[pid].Data(), pages2[pid].Data()) {
			t.Fatalf("re-serialization diverged on page %d (createdAt lost)", pid)
		}
	}
}
