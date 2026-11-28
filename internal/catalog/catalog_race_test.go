package catalog

import (
	"fmt"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract: concurrent GetTableByName, GetTableByID, and GetColumnsByTableID
// never race with AddColumn / AddTable mutating internal slices.
func TestCatalog_ConcurrentReadAndAlterNoRace(t *testing.T) {
	cat := NewCatalog()
	tbl, err := cat.AddTable("t1", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	if err != nil {
		t.Fatalf("AddTable t1: %v", err)
	}
	if _, err := cat.AddTable("t2", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	}); err != nil {
		t.Fatalf("AddTable t2: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			if got, ok := cat.GetTableByName("t1"); ok {
				_ = got.ColumnCount
			}
			if got, ok := cat.GetTableByID(tbl.TableID); ok {
				_ = got.ColumnStart
			}
			if cols, ok := cat.GetColumnsByTableID(tbl.TableID); ok {
				for _, col := range cols {
					_ = col.ColumnID
				}
			}
		}
	})
	wg.Go(func() {
		for i := range 20 {
			_ = cat.AddColumn(tbl.TableID, ColumnDef{
				Name:       fmt.Sprintf("c%d", i),
				TypeID:     encoding.TypeInt,
				IsNullable: true,
			})
		}
	})
	wg.Wait()
}
