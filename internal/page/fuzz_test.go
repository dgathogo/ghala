package page

import (
	"bytes"
	"errors"
	"testing"
)

// Fuzz targets for the storage page layer — the last line of defense against a
// corrupted database file. Contracts:
//   - Wrap/Decode entry points return a value or a sentinel error — never panic.
//   - Hostile slot directories (offset/length pointing anywhere) must be caught
//     by Get's bounds validation, not read out of bounds.
//   - Decoded B-Tree pages tolerate lookups with arbitrary keys without panic.

// sentinelPageErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelPageErr(err error) bool {
	return err == nil ||
		errors.Is(err, ErrInvalidPageSize) ||
		errors.Is(err, ErrInvalidPageType) ||
		errors.Is(err, ErrInvalidSlotIndex) ||
		errors.Is(err, ErrSlotDeleted) ||
		errors.Is(err, ErrRowTooLarge) ||
		errors.Is(err, ErrCorruptedPage) ||
		errors.Is(err, ErrInvalidKeySize) ||
		errors.Is(err, ErrWrongNodeType) ||
		errors.Is(err, ErrInvalidNullBitmapSize) ||
		errors.Is(err, ErrInvalidRowIDSize)
}

// seedLeafPage builds a valid leaf page with n entries for truncation seeds.
func seedLeafPage(t testing.TB, n int) []byte {
	bp := NewBTreePage(PageTypeBTreeLeaf)
	for i := range n {
		key := []byte{byte(i >> 8), byte(i)}
		if _, err := bp.InsertLeaf(key, NewRowID(ID(i), uint16(i))); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

// FuzzSlottedPage wraps arbitrary 8KB buffers as pages and reads every slot the
// directory claims. Contract: each slot yields payload or a sentinel error —
// hostile offsets must be caught by bounds validation, never over-read.
func FuzzSlottedPage(f *testing.F) {
	valid := seedLeafPage(f, 8)
	f.Add(valid)
	// Truncations won't wrap (size < PageSize); seed suffix offsets instead so
	// hostile directory bytes land inside a valid-size buffer.
	for _, off := range []int{0, 4, 8, SlottedHeaderSize, SlottedHeaderSize + 4, len(valid) - 8} {
		shifted := make([]byte, PageSize)
		copy(shifted[off:], valid[off:min(off+64, len(valid))])
		f.Add(shifted)
	}
	// Directory claiming max slots.
	claimAll := make([]byte, PageSize)
	claimAll[2] = 0xFF
	claimAll[3] = 0xFF
	f.Add(claimAll)
	// Slot entries pointing at the last byte of the page.
	edge := make([]byte, PageSize)
	edge[2] = 0x01 // one slot
	edge[SlottedHeaderSize] = 0xFF
	edge[SlottedHeaderSize+1] = 0xFF
	edge[SlottedHeaderSize+2] = 0xFF
	edge[SlottedHeaderSize+3] = 0xFF
	f.Add(edge)
	f.Add(make([]byte, PageSize))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) != PageSize {
			t.Skip()
		}
		sp, err := WrapSlottedPage(data)
		if err != nil {
			if !sentinelPageErr(err) {
				t.Fatalf("WrapSlottedPage unexpected error: %v", err)
			}
			return
		}

		count := int(sp.SlotCount())
		for i := range count {
			payload, err := sp.Get(uint16(i))
			if !sentinelPageErr(err) {
				t.Fatalf("Get(%d) unexpected error: %v", i, err)
			}
			if err == nil && len(payload) > MaxRowSize {
				t.Fatalf("Get(%d) payload %d exceeds MaxRowSize", i, len(payload))
			}
		}

		// Compact must also be safe on any wrapped page.
		if err := sp.Compact(); !sentinelPageErr(err) {
			t.Fatalf("Compact unexpected error: %v", err)
		}
	})
}

// FuzzBTreeDecode decodes arbitrary buffers as B-Tree pages and probes lookups.
// Contract: decode + binary-search + GetEntry on hostile slot data must return
// entries or sentinel errors — never panic on short payloads.
func FuzzBTreeDecode(f *testing.F) {
	valid := seedLeafPage(f, 8)
	f.Add(valid)

	shifted := make([]byte, PageSize)
	copy(shifted[SlottedHeaderSize:], valid[SlottedHeaderSize:SlottedHeaderSize+64])
	f.Add(shifted)

	f.Add(make([]byte, PageSize))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) != PageSize {
			t.Skip()
		}
		sp, err := WrapSlottedPage(data)
		if err != nil {
			return
		}
		bp, err := WrapBTreePage(sp)
		if !sentinelPageErr(err) {
			t.Fatalf("WrapBTreePage unexpected error: %v", err)
		}
		if err != nil {
			return
		}

		probe := []byte{0x00, 0x04}
		if _, _, err := bp.LookupLeaf(probe); !sentinelPageErr(err) {
			t.Fatalf("LookupLeaf unexpected error: %v", err)
		}
		for i := uint16(0); i < bp.Count() && i < 64; i++ {
			if _, _, err := bp.GetEntry(i); !sentinelPageErr(err) {
				t.Fatalf("GetEntry(%d) unexpected error: %v", i, err)
			}
		}
	})
}

// FuzzNullBitmap drives NullBitmap.Decode with arbitrary buffers and counts.
// Contract: sentinel error or clean decode; re-encode reproduces the input.
func FuzzNullBitmap(f *testing.F) {
	nb := NewNullBitmap(9)
	nb.SetParentCount(2)
	nb.SetNull(0)
	nb.SetNull(8)
	nb.SetParentNull(1)
	buf := make([]byte, nb.TotalByteCount())
	if err := nb.Encode(buf); err != nil {
		f.Fatal(err)
	}
	f.Add(buf)
	f.Add(buf[:3])
	f.Add([]byte{0xFF, 0xFF})
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, fields := range []int{0, 1, 9, MaxLeafFields} {
			var decoded NullBitmap
			err := decoded.Decode(data, fields, fields/8)
			if !sentinelPageErr(err) {
				t.Fatalf("Decode(fields=%d) unexpected error: %v", fields, err)
			}
			if err != nil {
				continue
			}
			// Re-encode must reproduce the consumed prefix byte-for-byte.
			out := make([]byte, decoded.TotalByteCount())
			if err := decoded.Encode(out); err != nil {
				t.Fatalf("Encode after Decode failed: %v", err)
			}
			if !bytes.Equal(out, data[:decoded.TotalByteCount()]) {
				t.Fatalf("bitmap round trip mismatch for fields=%d", fields)
			}
		}
	})
}
