package storage

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Fuzz targets for the storage file-header codecs. Contracts:
//   - Header0.Decode returns a decoded header or a sentinel error — never a panic.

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
		if again != got {
			t.Fatalf("header round-trip diverged:\n  got:   %+v\n  again: %+v", got, again)
		}
	})
}
