package catalog

import (
	"testing"
)

func BenchmarkCatalog_GetTableByName(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tbl, ok := c.GetTableByName("sys_columns")
		if !ok || tbl.TableID != SysColumnsTableID {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_GetTableByID(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tbl, ok := c.GetTableByID(SysColumnsTableID)
		if !ok || tbl.TableID != SysColumnsTableID {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_GetColumnsByTableID(b *testing.B) {
	c := NewCatalog()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cols, ok := c.GetColumnsByTableID(SysColumnsTableID)
		if !ok || len(cols) != 6 {
			b.Fatal("lookup failed")
		}
	}
}

func BenchmarkCatalog_TableName(b *testing.B) {
	c := NewCatalog()
	tbl, _ := c.GetTableByID(SysTablesTableID)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		name := c.TableName(tbl)
		if len(name) == 0 {
			b.Fatal("name empty")
		}
	}
}
