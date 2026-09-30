package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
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

func BenchmarkCatalog_NewCatalog(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c := NewCatalog()
		if len(c.tables) != 5 {
			b.Fatal("expected 5 system tables")
		}
	}
}

func BenchmarkCompositeType_AddCompositeType(b *testing.B) {
	fields := []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	}
	c := NewCatalog()
	// Reset the catalog periodically rather than every iteration: the reset (two
	// map allocations plus base-type registration) would otherwise dominate the
	// measurement, and per-iteration StopTimer/StartTimer is far more expensive
	// still. Unique names avoid duplicate registration between resets.
	const batch = 64
	names := make([]string, batch)
	for i := range names {
		names[i] = fmt.Sprintf("address_%d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if i%batch == 0 {
			c.ResetUserEntitiesForTest()
		}
		if _, err := c.AddCompositeType(names[i%batch], fields); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkCompositeType_FlattenColumns(b *testing.B) {
	c := NewCatalog()
	addrType, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		b.Fatal(err)
	}

	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addrType.TypeID, IsNullable: true},
		{Name: "active", TypeID: encoding.TypeBoolean, IsNullable: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		flattened, mappings, err := c.FlattenColumns(cols)
		if err != nil || len(flattened) != 4 || len(mappings) != 1 {
			b.Fatal("unexpected flatten result")
		}
	}
}

func BenchmarkCompositeType_SetCompositeNull(b *testing.B) {
	nb := page.NewNullBitmap(4)
	nb.SetParentCount(1)
	mapping := CompositeFieldMapping{
		ParentName:     "location",
		ParentIndex:    0,
		StartLeafIndex: 1,
		LeafCount:      2,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		nb.Reset()
		SetCompositeNull(nb, mapping)
		if !IsCompositeNull(nb, mapping) {
			b.Fatal("expected composite null")
		}
	}
}

func BenchmarkEnumType_AddEnumType(b *testing.B) {
	values := []string{"red", "green", "blue", "yellow", "purple"}
	c := NewCatalog()
	// See BenchmarkCompositeType_AddCompositeType for why the reset is batched.
	const batch = 64
	names := make([]string, batch)
	for i := range names {
		names[i] = fmt.Sprintf("color_%d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if i%batch == 0 {
			c.ResetUserEntitiesForTest()
		}
		if _, err := c.AddEnumType(names[i%batch], values); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkEnumType_EnumValueIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		idx, err := c.EnumValueIndex(enum.TypeID, "pending")
		if err != nil || idx != 2 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EnumValueByIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := c.EnumValueByIndex(enum.TypeID, 2)
		if err != nil || val != "pending" {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EncodeDecode(b *testing.B) {
	buf := make([]byte, encoding.EnumSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeEnum(buf, 42, 7); err != nil {
			b.Fatal(err)
		}
		enumID, valueIndex, err := DecodeEnum(buf)
		if err != nil || enumID != 42 || valueIndex != 7 {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalog_SerializePages(b *testing.B) {
	c := NewCatalog()
	for i := range 10 {
		_, _ = c.AddTable("bench_table_"+string(rune('a'+i)), uint32(100+i), []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "data", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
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
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "data", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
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
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "val", TypeID: encoding.TypeVarchar, IsNullable: false},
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
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "score", TypeID: encoding.TypeDouble, IsNullable: false},
	}

	cat := NewCatalog()
	_ = cat.Save(fm)

	tableNames := make([]string, 50)
	for i := range 50 {
		tableNames[i] = fmt.Sprintf("tbl_%d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if i%50 == 49 {
			b.StopTimer()
			cat = NewCatalog()
			_ = cat.Save(fm)
			b.StartTimer()
		}
		tableName := tableNames[i%50]
		_, err := cat.AddTableDDL(w, fm, uint32(i+1), tableName, uint32(100+i), cols, false)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCatalogWAL_Replay(b *testing.B) {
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
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "val", TypeID: encoding.TypeVarchar, IsNullable: false},
	}

	for i := range 10 {
		_, _ = cat.AddTableDDL(w, nil, uint32(i+1), fmt.Sprintf("tbl_%d", i), uint32(100+i), cols, false)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		replayed, err := wal.Replay(walData, fm)
		if err != nil || replayed == 0 {
			b.Fatal(err)
		}
	}
}

// BenchmarkAddTableWithLeaves measures table creation with a composite
// column, including leaf materialization. The catalog is reset in batches (see
// BenchmarkCompositeType_AddCompositeType) so the reset does not dominate.
func BenchmarkAddTableWithLeaves(b *testing.B) {
	fields := []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	}
	cols := []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: 0},
	}
	c := NewCatalog()
	const batch = 64
	typeNames := make([]string, batch)
	tableNames := make([]string, batch)
	for i := range batch {
		typeNames[i] = fmt.Sprintf("address_%d", i)
		tableNames[i] = fmt.Sprintf("users_%d", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if i%batch == 0 {
			c.ResetUserEntitiesForTest()
		}
		addr, err := c.AddCompositeType(typeNames[i%batch], fields)
		if err != nil {
			b.Fatal(err)
		}
		cols[1].TypeID = addr.TypeID
		if _, err := c.AddTable(tableNames[i%batch], 10, cols); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

// BenchmarkGetLeavesByTableID measures leaf retrieval including the
// defensive FieldPath copy.
func BenchmarkGetLeavesByTableID(b *testing.B) {
	c := NewCatalog()
	addr, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		b.Fatal(err)
	}
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "location", TypeID: addr.TypeID},
	})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		leaves, ok := c.GetLeavesByTableID(tbl.TableID)
		if !ok || len(leaves) != 2 {
			b.Fatalf("unexpected leaves: %d (ok=%v)", len(leaves), ok)
		}
	}
}
