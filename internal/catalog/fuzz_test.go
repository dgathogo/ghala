package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Fuzz targets for catalog metadata deserialization. Contracts:
//   - Row decoders return parsed fields or ErrCorruptedCatalog — never panic.
//   - DeserializeCatalog on hostile page sets returns a catalog or
//     ErrCorruptedCatalog — never panic, never allocate unboundedly.
//   - A catalog deserialized from valid pages must re-serialize losslessly.

// sentinelCatalogErr reports whether err is an acceptable outcome for hostile input.
func sentinelCatalogErr(err error) bool {
	return err == nil ||
		errors.Is(err, ErrCorruptedCatalog) ||
		errors.Is(err, ErrNameTooLong) ||
		errors.Is(err, ErrTooManyColumns) ||
		errors.Is(err, ErrArenaOverflow) ||
		errors.Is(err, page.ErrInvalidPageSize) ||
		errors.Is(err, page.ErrInvalidPageType) ||
		errors.Is(err, page.ErrInvalidSlotIndex) ||
		errors.Is(err, page.ErrSlotDeleted) ||
		errors.Is(err, page.ErrCorruptedPage)
}

// FuzzDecodeSysRows drives all five sys_* row decoders with arbitrary bytes.
// Contract: parsed fields or ErrCorruptedCatalog — never a panic, and returned
// names/strings must never exceed the input row length (they are subslices or
// copies of it).
func FuzzDecodeSysRows(f *testing.F) {
	// Valid rows produced by the encoders, as baseline seeds.
	validTables, _ := encodeSysTablesRow(
		make([]byte, 64), 7, []byte("users"), 42,
		encoding.TimestampTZFromTime(time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC)),
	)
	validCols, _ := encodeSysColumnRowV2(make([]byte, 64), ColumnSchema{
		TableID: 7, ColumnID: 3, TypeID: encoding.TypeVarchar, IsNullable: true, FieldOffset: 8,
	}, []byte("email"))
	validLeaf := encodeSysLeafRowV2(make([]byte, 64), LeafColumnSchema{
		TableID: 7, ColumnID: 4, ParentColumnID: 2, FieldPath: []FieldID{1},
		LogicalName: "loc.zip", TypeID: encoding.TypeInt, PhysicalOrdinal: 1,
	})
	validIdx := encodeSysIndexesRow(
		make([]byte, 64),
		9,
		7,
		[]byte("idx_email"),
		55,
		true,
		false,
		[]byte("email"),
	)
	validTypes := encodeSysCompositeRowV2(make([]byte, 128), &CompositeTypeSchema{
		TypeID: 100,
		Name:   "address",
		Fields: []CompositeField{
			{ID: 1, Name: "street", TypeID: encoding.TypeVarchar, NotNull: true},
			{ID: 2, Name: "zip", TypeID: encoding.TypeInt, NotNull: true},
		},
	})
	validTomb := encodeSysTombstoneRowV2(make([]byte, 8), 101)
	// Cyclic composite pair: each row references the other's TypeID. These
	// seeds pin the decoder + depth-computation path against the hostile-graph
	// case that once overflowed the stack.
	cycA := encodeSysCompositeRowV2(make([]byte, 128), &CompositeTypeSchema{
		TypeID: 100,
		Name:   "cyc_a",
		Fields: []CompositeField{{ID: 1, Name: "b_ref", TypeID: 101, NotNull: true}},
	})
	cycB := encodeSysCompositeRowV2(make([]byte, 128), &CompositeTypeSchema{
		TypeID: 101,
		Name:   "cyc_b",
		Fields: []CompositeField{{ID: 1, Name: "a_ref", TypeID: 100, NotNull: true}},
	})
	// encodeSysEnumsRow requires a pre-sized dst in production; pass exact size.
	enumRow := encodeSysEnumsRow(make([]byte, 128), 1, 2, "UserRole", "admin")

	for _, row := range [][]byte{validTables, validCols, validLeaf, validIdx, validTypes, validTomb, cycA, cycB, enumRow} {
		f.Add(row)
		// Truncations at every boundary of the first valid row.
		for i := 1; i < len(row) && i <= 48; i++ {
			f.Add(row[:i])
		}
	}
	// Hostile hand-built rows: huge name lengths, zero header, flag byte wrong.
	f.Add([]byte{0x01, 0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00})
	f.Add([]byte{0x7F, 0x00, 0x10, 0x00, 1, 2, 3, 4})
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		if id, name, _, _, err := decodeSysTablesRow(data); err == nil {
			if len(name) > len(data) {
				t.Fatalf("decodeSysTablesRow name exceeds input: %d", len(name))
			}
			_ = id
		} else if !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysTablesRow unexpected error: %v", err)
		}

		if parsed, err := decodeSysColumnRowV2(data); err == nil {
			if len(parsed.name) > len(data) {
				t.Fatalf("decodeSysColumnRowV2 name exceeds input: %d", len(parsed.name))
			}
		} else if !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysColumnRowV2 unexpected error: %v", err)
		}

		if _, _, name, _, _, _, _, err := decodeSysIndexesRow(data); err == nil {
			if len(name) > len(data) {
				t.Fatalf("decodeSysIndexesRow name exceeds input: %d", len(name))
			}
		} else if !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysIndexesRow unexpected error: %v", err)
		}

		if _, _, _, _, err := decodeSysTypeRowV2(
			data,
		); err != nil &&
			!errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysTypeRowV2 unexpected error: %v", err)
		}

		if _, _, _, _, err := decodeSysEnumsRow(
			data,
		); err != nil &&
			!errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysEnumsRow unexpected error: %v", err)
		}
	})
}

// buildPages splits fuzz input into five fixed-size slotted pages, wrapping each
// with WrapSlottedPage (hostile bytes may fail the wrap; those pages are nil).
func buildPages(fz []byte) map[uint32]*page.SlottedPage {
	pages := make(map[uint32]*page.SlottedPage, 5)
	for i := range 5 {
		buf := make([]byte, page.PageSize)
		end := (i + 1) * page.PageSize
		if len(fz) >= end {
			copy(buf, fz[i*page.PageSize:end])
		} else if len(fz) > i*page.PageSize {
			copy(buf, fz[i*page.PageSize:])
		}
		if sp, err := page.WrapSlottedPage(buf); err == nil {
			pages[SysTablesPageID+uint32(i)] = sp
		}
	}
	return pages
}

// FuzzDeserializeCatalog drives the full 5-page catalog reconstruction with
// hostile page contents: slot directories may claim thousands of slots, name
// lengths may exceed the arena, enum rows may lack NUL separators. Contract:
// a catalog or ErrCorruptedCatalog — never a panic or uncontrolled allocation.
func FuzzDeserializeCatalog(f *testing.F) {
	// Seed with a real serialized catalog (valid structure), then byte-flipped
	// and truncated variants.
	c := NewCatalog()
	_, _ = c.AddTable("users", 100, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "name", TypeID: encoding.TypeVarchar},
		{Name: "age", TypeID: encoding.TypeInt, Check: "age >= 0"},
	})
	_, _ = c.AddEnumType("UserRole", []string{"admin", "member"})
	validPages, err := c.SerializePages()
	if err != nil {
		f.Fatal(err)
	}

	flatten := func(pages map[uint32]*page.SlottedPage) []byte {
		var out []byte
		for pid := SysTablesPageID; pid <= SysEnumsPageID; pid++ {
			out = append(out, pages[pid].Data()...)
		}
		return out
	}
	valid := flatten(validPages)
	f.Add(valid)

	flipped := append([]byte(nil), valid...)
	flipped[0] ^= 0xFF // corrupt first page header
	f.Add(flipped)

	f.Add(valid[:page.PageSize+10])      // mid-page truncation
	f.Add([]byte(nil))                   // all-nil pages
	f.Add(make([]byte, 5*page.PageSize)) // zeroed pages (valid wrap, zero slots)

	f.Fuzz(func(t *testing.T, data []byte) {
		cat, err := DeserializeCatalog(buildPages(data))
		if err != nil {
			if !sentinelCatalogErr(err) {
				t.Fatalf("DeserializeCatalog unexpected error: %v", err)
			}
			return
		}
		if cat == nil {
			t.Fatal("DeserializeCatalog returned nil catalog and nil error")
		}
		// Re-serialization must not panic on the hostile catalog either.
		if _, err := cat.SerializePages(); err != nil && !sentinelCatalogErr(err) {
			t.Fatalf("SerializePages on deserialized catalog: %v", err)
		}
	})
}

// FuzzDeserializeReserialize is the lossless round-trip property: a catalog
// built from varied tables, columns, indexes, composite types, enums, and
// tombstones must serialize, deserialize, and re-serialize identically.
func FuzzDeserializeReserialize(f *testing.F) {
	f.Add([]byte{1, 2, 1, 1})
	f.Add([]byte{5, 3, 2, 0, 7, 11})
	f.Add([]byte{12, 6, 3, 1, 255, 42, 19})

	colTypes := []encoding.TypeID{
		encoding.TypeInt,
		encoding.TypeVarchar,
		encoding.TypeBoolean,
		encoding.TypeDouble,
		encoding.TypeTimestampTZ,
		encoding.TypeUUID,
	}

	f.Fuzz(func(t *testing.T, spec []byte) {
		if len(spec) == 0 {
			spec = []byte{1, 2, 0, 0}
		}
		c := NewCatalog()
		nTables := int(spec[0]%12) + 1
		for i := range nTables {
			nCols := int(spec[(i+1)%len(spec)]%6) + 1
			cols := make([]ColumnDef, nCols)
			cols[0] = ColumnDef{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsUnique: true}
			for j := 1; j < nCols; j++ {
				b := spec[(i+j)%len(spec)]
				cols[j] = ColumnDef{
					Name:       "col_" + strconv.Itoa(j),
					TypeID:     colTypes[int(b)%len(colTypes)],
					IsNullable: b&0x40 != 0,
				}
			}
			tName := "tbl_" + strconv.Itoa(i)
			tbl, err := c.AddTable(tName, uint32(100+i), cols)
			if err != nil {
				t.Fatal(err)
			}
			if nCols > 1 && spec[i%len(spec)]&1 == 0 {
				_, _ = c.AddIndex("idx_"+tName, tbl.TableID, uint32(200+i), false, false, []string{"col_1"})
			}
		}
		if _, err := c.AddEnumType("Role", []string{"admin", "member", "guest"}); err != nil {
			t.Fatal(err)
		}

		// Exercise v2 structures: composite types, physical leaves, tombstones.
		addr, err := c.AddCompositeType("addr", []ColumnDef{
			{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "zip", TypeID: encoding.TypeInt},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.AddTable("withaddr", 300, []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsUnique: true},
			{Name: "a", TypeID: addr.TypeID},
		}); err != nil {
			t.Fatal(err)
		}
		tmpEnum, err := c.AddEnumType("tmp", []string{"x"})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.tombstoneType(tmpEnum.TypeID); err != nil {
			t.Fatal(err)
		}

		pages, err := c.SerializePages()
		if err != nil {
			t.Fatal(err)
		}
		cat, err := DeserializeCatalog(pages)
		if err != nil {
			t.Fatalf("DeserializeCatalog failed on own output: %v", err)
		}

		pages2, err := cat.SerializePages()
		if err != nil {
			t.Fatal(err)
		}

		for pid := SysTablesPageID; pid <= SysEnumsPageID; pid++ {
			if !bytes.Equal(pages[pid].Data(), pages2[pid].Data()) {
				t.Fatalf("re-serialization diverged on page %d", pid)
			}
		}
	})
}

// FuzzLeafMaterialization drives AddTable's leaf walk over arbitrary composite
// type graphs — including self-references, cycles, and over-deep chains that
// only arise from hostile catalog restores (creation-time validation forbids
// them). Contract: no panic; the outcome is a materialized table or one of the
// documented sentinel errors.
func FuzzLeafMaterialization(f *testing.F) {
	f.Add(uint8(1), []byte{0})
	f.Add(uint8(3), []byte{1, 0, 2, 1})
	f.Add(uint8(8), []byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add(uint8(12), []byte{11, 10, 9, 8})

	f.Fuzz(func(t *testing.T, n uint8, refs []byte) {
		if n == 0 {
			n = 1
		}
		if len(refs) == 0 {
			refs = []byte{0}
		}

		c := NewCatalog()
		for i := range n {
			ref := encoding.TypeID(100 + uint16(refs[int(i)%len(refs)])%uint16(n))
			comp := &CompositeTypeSchema{
				TypeID: encoding.TypeID(100 + uint16(i)),
				Name:   "t" + strconv.FormatUint(uint64(i), 10),
				Depth:  1,
				Fields: []CompositeField{
					{
						ID:      1,
						Name:    "f" + strconv.FormatUint(uint64(i), 10),
						TypeID:  ref,
						NotNull: true,
					},
				},
			}
			c.restoreCompositeLocked(comp)
		}

		colType := encoding.TypeID(100 + uint16(refs[0])%uint16(n))
		_, err := c.AddTable("fuzz_table", 10, []ColumnDef{
			{Name: "col", TypeID: colType},
		})
		if err != nil &&
			!errors.Is(err, ErrRecursiveCompositeType) &&
			!errors.Is(err, ErrCompositeDepthExceeded) &&
			!errors.Is(err, ErrUnknownType) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// FuzzChainedCatalog populates a MemIO store spanning root and continuation
// pages from fuzz bytes and asserts LoadCatalog terminates (catching
// NextPageID cycles, truncated chains, and corrupted continuation pages)
// with a valid Catalog or a sentinel error.
func FuzzChainedCatalog(f *testing.F) {
	cat := NewCatalog()
	nextPage := uint32(10)
	cat.SetPageAllocator(func() (uint32, error) {
		id := nextPage
		nextPage++
		return id, nil
	})
	for i := range 220 {
		name := fmt.Sprintf("chain_tbl_%04d", i)
		cols := []ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: fmt.Sprintf("payload_alpha_%04d", i), TypeID: encoding.TypeVarchar, IsNullable: true},
		}
		if _, err := cat.AddTable(name, uint32(100+i), cols); err != nil {
			f.Fatal(err)
		}
	}
	mem := storage.NewMemIO()
	if err := cat.Save(mem); err != nil {
		f.Fatal(err)
	}
	pc, _ := mem.PageCount()
	var seedBuf bytes.Buffer
	pageBuf := make([]byte, page.PageSize)
	for pid := uint32(SysTablesPageID); pid < uint32(pc) && pid < 16; pid++ {
		if err := mem.ReadPage(page.ID(pid), pageBuf); err == nil {
			seedBuf.Write(pageBuf)
		}
	}
	validBytes := seedBuf.Bytes()
	f.Add(validBytes)

	// Self-loop cycle on the first sys_tables page.
	if len(validBytes) >= page.PageSize {
		cyc := append([]byte(nil), validBytes...)
		if sp, err := page.WrapSlottedPage(cyc[:page.PageSize]); err == nil {
			sp.SetNextPageID(page.ID(SysTablesPageID))
			sp.StampChecksum()
			f.Add(cyc)
		}
	}
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		fio := storage.NewMemIO()
		for idx := 0; idx*page.PageSize < len(data) && idx < 16; idx++ {
			chunk := make([]byte, page.PageSize)
			end := min((idx+1)*page.PageSize, len(data))
			copy(chunk, data[idx*page.PageSize:end])
			pid := SysTablesPageID + uint32(idx)
			if err := fio.WritePage(page.ID(pid), chunk); err != nil {
				t.Fatal(err)
			}
		}

		loaded, err := LoadCatalog(fio)
		if err != nil {
			if !sentinelCatalogErr(err) && !errors.Is(err, storage.ErrShortRead) && !errors.Is(err, page.ErrChecksumMismatch) {
				t.Fatalf("LoadCatalog unexpected error: %v", err)
			}
			return
		}
		if loaded == nil {
			t.Fatal("LoadCatalog returned nil catalog and nil error")
		}
	})
}
