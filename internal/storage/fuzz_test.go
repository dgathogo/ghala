package storage

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Fuzz targets for the storage file-header codecs. Contracts:
//   - Header0.Decode returns a decoded header or a sentinel error — never a panic.
//   - FreelistPage.Decode returns a decoded page or a sentinel error — never a panic,
//     and never a count beyond MaxFreelistEntries.

// sentinelHeader0Err reports whether err is an acceptable outcome for hostile bytes.
func sentinelHeader0Err(err error) bool {
	return err == nil ||
		errors.Is(err, ErrBufferTooSmall) ||
		errors.Is(err, ErrInvalidMagic) ||
		errors.Is(err, ErrChecksumMismatch) ||
		errors.Is(err, ErrInvalidVersion) ||
		errors.Is(err, page.ErrInvalidPageSize)
}

// FuzzHeader0 drives Header0.Decode with arbitrary bytes: bad magic, corrupted
// checksums, wrong versions, and truncated buffers must all yield sentinel
// errors, never panics.
func FuzzHeader0(f *testing.F) {
	valid := make([]byte, Header0Size)
	h := NewDefaultHeader0()
	if err := h.Encode(valid); err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add([]byte(nil))
	f.Add(make([]byte, Header0Size))
	f.Add(make([]byte, Header0Size-1))
	f.Add(make([]byte, Header0Size+1))
	// Truncations at every boundary and single-byte corruptions.
	for i := range Header0Size {
		f.Add(valid[:i])
		corrupt := append([]byte(nil), valid...)
		corrupt[i] ^= 0xFF
		f.Add(corrupt)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var got Header0
		err := got.Decode(data)
		if !sentinelHeader0Err(err) {
			t.Fatalf("Header0.Decode unexpected error type %T: %v", err, err)
		}
		if err != nil {
			return
		}
		// A successfully decoded header must round-trip through Encode.
		out := make([]byte, Header0Size)
		if err := got.Encode(out); err != nil {
			t.Fatalf("Encode of decoded header failed: %v", err)
		}
		var again Header0
		if err := again.Decode(out); err != nil {
			t.Fatalf("re-decode of re-encoded header failed: %v", err)
		}
	})
}

// sentinelFreelistErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelFreelistErr(err error) bool {
	return err == nil ||
		errors.Is(err, page.ErrInvalidPageSize) ||
		errors.Is(err, page.ErrInvalidPageType) ||
		errors.Is(err, ErrCorruptedFreelist)
}

// FuzzFreelistPage drives FreelistPage.Decode with arbitrary bytes: wrong page
// types, oversized entry counts, and truncated buffers must yield sentinel
// errors, never panics or out-of-range reads.
func FuzzFreelistPage(f *testing.F) {
	valid := make([]byte, page.PageSize)
	var fp FreelistPage
	fp.Init(0)
	if err := fp.Encode(valid); err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add([]byte(nil))
	f.Add(make([]byte, page.PageSize))
	f.Add(make([]byte, page.PageSize-1))

	// Entry counts at and beyond the capacity boundary.
	for _, count := range []uint16{0, 1, MaxFreelistEntries - 1, MaxFreelistEntries, MaxFreelistEntries + 1, 0xFFFF} {
		seed := append([]byte(nil), valid...)
		binary.LittleEndian.PutUint16(seed[2:4], count)
		f.Add(seed)
	}
	// A page whose type field is not the freelist type.
	wrongType := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(wrongType[0:2], page.PageTypeHeap)
	f.Add(wrongType)

	f.Fuzz(func(t *testing.T, data []byte) {
		var got FreelistPage
		err := got.Decode(data)
		if !sentinelFreelistErr(err) {
			t.Fatalf("FreelistPage.Decode unexpected error type %T: %v", err, err)
		}
		if err != nil {
			return
		}
		if got.Count() > MaxFreelistEntries {
			t.Fatalf("decoded count %d exceeds max %d", got.Count(), MaxFreelistEntries)
		}
		// A successfully decoded page must round-trip through Encode.
		out := make([]byte, page.PageSize)
		if err := got.Encode(out); err != nil {
			t.Fatalf("Encode of decoded freelist failed: %v", err)
		}
		var again FreelistPage
		if err := again.Decode(out); err != nil {
			t.Fatalf("re-decode of re-encoded freelist failed: %v", err)
		}
		if again.Count() != got.Count() {
			t.Fatalf("count changed across round-trip: %d -> %d", got.Count(), again.Count())
		}
	})
}
