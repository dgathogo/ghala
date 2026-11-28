package catalog

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func TestCatalog_MultiPageChainedTablesRoundTrip(t *testing.T) {
	cat := NewCatalog()
	nextPage := uint32(100)
	cat.SetPageAllocator(func() (uint32, error) {
		id := nextPage
		nextPage++
		return id, nil
	})

	// Add enough tables and columns to exceed a single 8 KiB sys_tables and
	// sys_columns page.
	const numTables = 260
	for i := range numTables {
		name := fmt.Sprintf("catalog_overflow_table_%04d", i)
		cols := []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: fmt.Sprintf("payload_column_alpha_%04d", i), TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: fmt.Sprintf("payload_column_beta_%04d", i), TypeID: encoding.TypeVarchar, IsNullable: true},
		}
		if _, err := cat.AddTable(name, uint32(500+i), cols); err != nil {
			t.Fatalf("AddTable(%s): %v", name, err)
		}
	}

	mem := storage.NewMemIO()
	if err := cat.Save(mem); err != nil {
		t.Fatalf("Save multi-page catalog: %v", err)
	}
	if len(cat.OverflowPageIDs()) == 0 {
		t.Fatal("expected catalog continuation pages to be allocated")
	}

	loaded, err := LoadCatalog(mem)
	if err != nil {
		t.Fatalf("LoadCatalog multi-page: %v", err)
	}
	for i := range numTables {
		name := fmt.Sprintf("catalog_overflow_table_%04d", i)
		tbl, ok := loaded.GetTableByName(name)
		if !ok {
			t.Fatalf("loaded catalog missing table %s", name)
		}
		if tbl.ColumnCount != 3 {
			t.Fatalf("table %s ColumnCount = %d, want 3", name, tbl.ColumnCount)
		}
	}
	if len(loaded.OverflowPageIDs()) != len(cat.OverflowPageIDs()) {
		t.Fatalf("loaded overflow pages = %d, want %d", len(loaded.OverflowPageIDs()), len(cat.OverflowPageIDs()))
	}
}
