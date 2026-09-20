package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkCatalogWAL_AddTableDDL(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench.db")
	walPath := filepath.Join(dir, "bench.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatal(err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	cols := []ColumnDef{
		{Name: "id", TypeID: TypeInt, IsNullable: false},
		{Name: "name", TypeID: TypeVarchar, IsNullable: false},
		{Name: "score", TypeID: TypeDouble, IsNullable: false},
	}

	cat := NewCatalog()
	_ = cat.Save(fm)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if i%50 == 49 {
			cat = NewCatalog()
			_ = cat.Save(fm)
		}
		tableName := fmt.Sprintf("tbl_%d", i%50)
		_, err := cat.AddTableDDL(w, fm, uint32(i+1), tableName, uint32(100+i), cols)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalogWAL_ReplayCatalogWAL(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "replay.db")
	walPath := filepath.Join(dir, "replay.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatal(err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	cat := NewCatalog()
	_ = cat.Save(fm)

	cols := []ColumnDef{
		{Name: "id", TypeID: TypeInt, IsNullable: false},
		{Name: "val", TypeID: TypeVarchar, IsNullable: false},
	}

	for i := range 10 {
		_, _ = cat.AddTableDDL(w, nil, uint32(i+1), fmt.Sprintf("tbl_%d", i), uint32(100+i), cols)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		replayed, err := ReplayCatalogWAL(walData, fm)
		if err != nil || replayed == 0 {
			b.Fatal(err)
		}
	}
}
