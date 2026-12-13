package catalog

import (
	"slices"
	"sync"
	"testing"

	"ghala.dev/internal/prql"
)

func TestCatalogSchemaCacheAndIsolation(t *testing.T) {
	b := NewBuilder(1, 2)
	tbl := TableDef{
		Name:       "items",
		RootPageID: 3,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: prql.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "name", Type: prql.TypeText},
		},
		PKColumns: []string{"id"},
	}
	if err := b.AddTable(tbl); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Warm the cache once, then assert repeated Schema calls do 0 allocations and stay race-free.
	cols0, err := cat.Schema("items")
	if err != nil || len(cols0) != 2 {
		t.Fatalf("Schema(items): %v, len=%d", err, len(cols0))
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				cols, err := cat.Schema("ITEMS")
				if err != nil || !slices.EqualFunc(cols, cols0, func(a, b prql.Column) bool {
					return a.Name == b.Name && a.Type == b.Type
				}) {
					t.Errorf("concurrent Schema mismatch: err=%v cols=%+v", err, cols)
					return
				}
			}
		})
	}
	wg.Wait()

	allocs := testing.AllocsPerRun(100, func() {
		cols, err := cat.Schema("items")
		if err != nil || len(cols) != 2 {
			t.Fatalf("Schema: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("warm cat.Schema allocs = %.1f, want 0", allocs)
	}

	// Fresh snapshot reflects schema changes independently.
	b2 := NewBuilder(2, 4)
	tbl2 := tbl
	tbl2.Columns = append(slices.Clone(tbl.Columns), ColumnDef{ColumnID: 3, Name: "qty", Type: prql.TypeInt})
	if err := b2.AddTable(tbl2); err != nil {
		t.Fatalf("AddTable 2: %v", err)
	}
	cat2, err := b2.Build()
	if err != nil {
		t.Fatalf("Build 2: %v", err)
	}
	cols2, err := cat2.Schema("items")
	if err != nil || len(cols2) != 3 {
		t.Fatalf("cat2.Schema = (%d, %v), want 3", len(cols2), err)
	}
	if colsAgain, _ := cat.Schema("items"); len(colsAgain) != 2 {
		t.Fatalf("cat.Schema polluted by cat2: len=%d", len(colsAgain))
	}
}
