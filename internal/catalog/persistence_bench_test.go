package catalog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

func BenchmarkCatalog_SerializePages(b *testing.B) {
	c := NewCatalog()
	for i := range 10 {
		_, _ = c.AddTable("bench_table_"+string(rune('a'+i)), uint32(100+i), []ColumnDef{
			{Name: "id", TypeID: TypeInt, IsNullable: false},
			{Name: "data", TypeID: TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: TypeTimestampTZ, IsNullable: false},
		})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pages, err := c.SerializePages()
		if err != nil || len(pages) != 5 {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalog_DeserializeCatalog(b *testing.B) {
	c := NewCatalog()
	for i := range 10 {
		_, _ = c.AddTable("bench_table_"+string(rune('a'+i)), uint32(100+i), []ColumnDef{
			{Name: "id", TypeID: TypeInt, IsNullable: false},
			{Name: "data", TypeID: TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: TypeTimestampTZ, IsNullable: false},
		})
	}
	pages, err := c.SerializePages()
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cat, err := DeserializeCatalog(pages)
		if err != nil || len(cat.tables) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalog_SaveAndLoad(b *testing.B) {
	tmpDir := b.TempDir()
	dbPath := filepath.Join(tmpDir, "bench_catalog.db")
	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatal(err)
	}
	defer fm.Close()

	c := NewCatalog()
	for i := range 5 {
		_, _ = c.AddTable("bench_"+string(rune('a'+i)), uint32(50+i), []ColumnDef{
			{Name: "id", TypeID: TypeInt, IsNullable: false},
			{Name: "val", TypeID: TypeVarchar, IsNullable: false},
		})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := c.Save(fm); err != nil {
			b.Fatal(err)
		}
		cat, err := LoadCatalog(fm)
		if err != nil || len(cat.tables) == 0 {
			b.Fatal(err)
		}
	}
}
