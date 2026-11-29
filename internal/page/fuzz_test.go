package page

import (
	"errors"
	"testing"
)

// Fuzz targets for the storage page layer — the last line of defense against a
// corrupted database file. Contracts:
//   - Wrap/Decode entry points return a value or a sentinel error — never panic.
//   - Hostile slot directories (offset/length pointing anywhere) must be caught
//     by Get's bounds validation, not read out of bounds.
//   - Decoded pages tolerate arbitrary slot directories without panic.

// sentinelPageErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelPageErr(err error) bool {
	return err == nil ||
		errors.Is(err, ErrInvalidPageSize) ||
		errors.Is(err, ErrInvalidPageType) ||
		errors.Is(err, ErrInvalidSlotIndex) ||
		errors.Is(err, ErrSlotDeleted) ||
		errors.Is(err, ErrRowTooLarge) ||
		errors.Is(err, ErrCorruptedPage) ||
		errors.Is(err, ErrInvalidRowIDSize)
}

// seedHeapPage builds a valid heap page with n entries for truncation seeds.
func seedHeapPage(t testing.TB, n int) []byte {
	buf := make([]byte, PageSize)
	sp, err := InitSlottedPage(buf, PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		payload := []byte{byte(i >> 8), byte(i), 0xAA, 0xBB}
		if _, err := sp.Insert(payload); err != nil {
			t.Fatal(err)
		}
	}
	return buf
}

// FuzzSlottedPage wraps arbitrary page-sized buffers as pages and reads every slot the
// directory claims. Contract: each slot yields payload or a sentinel error —
// hostile offsets must be caught by bounds validation, never over-read.
func FuzzSlottedPage(f *testing.F) {
	valid := seedHeapPage(f, 8)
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
			if _, err := WrapSlottedPage(data); !sentinelPageErr(err) {
				t.Fatalf("WrapSlottedPage(%d bytes) unexpected error: %v", len(data), err)
			}
		}
		buf := make([]byte, PageSize)
		copy(buf, data)
		sp, err := WrapSlottedPage(buf)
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

// FuzzRowIDDecode exercises the fixed-size RowID and back-pointer decoders on
// truncated and arbitrary buffers. Contract: each returns a value or
// ErrInvalidRowIDSize — never panics — and a successful decode re-encodes to a
// value that decodes back identically.
func FuzzRowIDDecode(f *testing.F) {
	f.Add([]byte{})
	f.Add(make([]byte, RowIDSize))
	f.Add(make([]byte, BackPointerSize))
	f.Add([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})

	f.Fuzz(func(t *testing.T, data []byte) {
		if id, err := DecodeRowID(data); !sentinelPageErr(err) {
			t.Fatalf("DecodeRowID unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, RowIDSize)
			if e := id.Encode(buf); e != nil {
				t.Fatalf("RowID.Encode: %v", e)
			}
			if got, _ := DecodeRowID(buf); got != id {
				t.Fatalf("RowID round trip: got %v want %v", got, id)
			}
		}

		if bp, err := DecodeBackPointer(data); !sentinelPageErr(err) {
			t.Fatalf("DecodeBackPointer unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, BackPointerSize)
			if e := bp.EncodeBackPointer(buf); e != nil {
				t.Fatalf("EncodeBackPointer: %v", e)
			}
			if got, _ := DecodeBackPointer(buf); got != bp {
				t.Fatalf("back-pointer round trip: got %v want %v", got, bp)
			}
		}
	})
}
