package catalog

import (
	"bytes"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/page"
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
		errors.Is(err, page.ErrSlotDeleted)
}

// FuzzDecodeSysRows drives all five sys_* row decoders with arbitrary bytes.
// Contract: parsed fields or ErrCorruptedCatalog — never a panic, and returned
// names/strings must never exceed the input row length (they are subslices or
// copies of it).
func FuzzDecodeSysRows(f *testing.F) {
	// Valid rows produced by the encoders, as baseline seeds.
	validTables, _ := encodeSysTablesRow(
		make([]byte, 64), 7, []byte("users"), 42,
		TimestampTZFromTime(time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC)),
	)
	validCols := encodeSysColumnsRow(make([]byte, 64), 7, 3, []byte("email"), TypeVarchar, true, 8)
	validIdx := encodeSysIndexesRow(make([]byte, 64), 9, 7, []byte("idx_email"), 55, true)
	validTypes := encodeSysTypesRow(make([]byte, 128), 100, "address", []CompositeField{
		{ID: 1, Name: "street", TypeID: TypeVarchar, NotNull: true},
		{ID: 2, Name: "zip", TypeID: TypeInt, NotNull: true},
	})
	// encodeSysEnumsRow requires a pre-sized dst in production; pass exact size.
	enumRow := encodeSysEnumsRow(make([]byte, 128), 1, 2, "UserRole", "admin")

	for _, row := range [][]byte{validTables, validCols, validIdx, validTypes, enumRow} {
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

		if _, _, name, _, _, _, err := decodeSysColumnsRow(data); err == nil {
			if len(name) > len(data) {
				t.Fatalf("decodeSysColumnsRow name exceeds input: %d", len(name))
			}
		} else if !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysColumnsRow unexpected error: %v", err)
		}

		if _, _, name, _, _, err := decodeSysIndexesRow(data); err == nil {
			if len(name) > len(data) {
				t.Fatalf("decodeSysIndexesRow name exceeds input: %d", len(name))
			}
		} else if !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysIndexesRow unexpected error: %v", err)
		}

		if _, _, _, err := decodeSysTypesRow(data); err != nil && !errors.Is(err, ErrCorruptedCatalog) {
			t.Fatalf("decodeSysTypesRow unexpected error: %v", err)
		}

		if _, _, _, _, err := decodeSysEnumsRow(data); err != nil && !errors.Is(err, ErrCorruptedCatalog) {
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
		{Name: "id", TypeID: TypeInt},
		{Name: "name", TypeID: TypeVarchar},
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
// built by AddTable/AddEnumType/AddCompositeType, serialized, deserialized, and
// re-serialized must produce identical pages.
func FuzzDeserializeReserialize(f *testing.F) {
	f.Add(1)
	f.Add(7)
	f.Add(42)

	f.Fuzz(func(t *testing.T, seed int) {
		c := NewCatalog()
		nTables := seed%8 + 1
		for i := range nTables {
			if _, err := c.AddTable(
				"tbl"+string(rune('a'+i%26))+"_"+string(rune('0'+i%10)),
				uint32(100+i),
				[]ColumnDef{
					{Name: "id", TypeID: TypeInt},
					{Name: "val", TypeID: TypeVarchar},
				},
			); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.AddEnumType("Role", []string{"admin", "member", "guest"}); err != nil {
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
			ref := TypeID(100 + uint16(refs[int(i)%len(refs)])%uint16(n))
			comp := &CompositeTypeSchema{
				TypeID: TypeID(100 + uint16(i)),
				Name:   "t" + strconv.FormatUint(uint64(i), 10),
				Depth:  1,
				Fields: []CompositeField{
					{ID: 1, Name: "f" + strconv.FormatUint(uint64(i), 10), TypeID: ref, NotNull: true},
				},
			}
			c.restoreCompositeLocked(comp)
		}

		colType := TypeID(100 + uint16(refs[0])%uint16(n))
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
