package index

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// sentinelIndexErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelIndexErr(err error) bool {
	return err == nil ||
		errors.Is(err, page.ErrInvalidPageSize) ||
		errors.Is(err, page.ErrInvalidPageType) ||
		errors.Is(err, page.ErrInvalidSlotIndex) ||
		errors.Is(err, page.ErrSlotDeleted) ||
		errors.Is(err, page.ErrRowTooLarge) ||
		errors.Is(err, page.ErrCorruptedPage) ||
		errors.Is(err, ErrWrongNodeType) ||
		errors.Is(err, page.ErrInvalidRowIDSize)
}

// seedLeafPage builds a valid B-Tree leaf page with n entries for fuzz seeds.
func seedLeafPage(t testing.TB, n int) []byte {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := range n {
		key := []byte{byte(i >> 8), byte(i)}
		if _, err := bp.InsertLeaf(key, page.NewRowID(page.ID(i), uint16(i))); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, page.PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

// seedInteriorPage builds a valid B-Tree interior page with n child separators.
func seedInteriorPage(t testing.TB, n int) []byte {
	bp := NewBTreePage(page.PageTypeBTreeInterior)
	for i := range n {
		key := []byte{byte(i >> 8), byte(i)}
		if _, err := bp.InsertInterior(key, page.ID(10+i)); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, page.PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

// FuzzBTreeDecode decodes arbitrary buffers as B-Tree pages (leaf and interior)
// and probes lookups. Contract: decode + binary-search + GetEntry on hostile
// slot data must return entries or sentinel errors — never panic.
func FuzzBTreeDecode(f *testing.F) {
	validLeaf := seedLeafPage(f, 8)
	validInternal := seedInteriorPage(f, 8)
	f.Add(validLeaf)
	f.Add(validInternal)

	shifted := make([]byte, page.PageSize)
	copy(shifted[page.SlottedHeaderSize:], validLeaf[page.SlottedHeaderSize:page.SlottedHeaderSize+64])
	f.Add(shifted)

	f.Add(make([]byte, page.PageSize))

	f.Fuzz(func(t *testing.T, data []byte) {
		buf := make([]byte, page.PageSize)
		copy(buf, data)
		sp, err := page.WrapSlottedPage(buf)
		if err != nil {
			return
		}
		bp, err := WrapBTreePage(sp)
		if !sentinelIndexErr(err) {
			t.Fatalf("WrapBTreePage unexpected error: %v", err)
		}
		if err != nil {
			return
		}

		probe := []byte{0x00, 0x04}
		if bp.IsLeaf() {
			if _, _, err := bp.LookupLeaf(probe); !sentinelIndexErr(err) {
				t.Fatalf("LookupLeaf unexpected error: %v", err)
			}
		} else {
			if _, _, err := bp.LookupInterior(probe); !sentinelIndexErr(err) {
				t.Fatalf("LookupInterior unexpected error: %v", err)
			}
		}
		for i := uint16(0); i < bp.Count() && i < 64; i++ {
			if _, _, err := bp.GetEntry(i); !sentinelIndexErr(err) {
				t.Fatalf("GetEntry(%d) unexpected error: %v", i, err)
			}
		}
	})
}
