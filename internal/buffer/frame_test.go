// Package buffer tests: in-memory page frames.
//
// Semantics under test:
//   - A frame owns a fixed page-sized byte buffer plus the metadata the buffer
//     pool needs to manage it: the page ID it currently caches, a pin count, a
//     dirty flag, and the log sequence number of the last change to its data.
//   - A freshly created frame is unpinned, clean, has page ID 0, LSN 0, and
//     zeroed data.
//   - Data exposes exactly one page of bytes; writes through it are visible.
//   - Pin increments the pin count; Unpin decrements it and rejects dropping
//     below zero with a sentinel comparable via errors.Is.
//   - The dirty flag and LSN round-trip through their setters.
//   - Reset returns a frame to the freshly created state so it can be reused
//     for a different page.
package buffer

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestFrame_NewFrameIsCleanAndUnpinned(t *testing.T) {
	f := NewFrame()

	if got := f.PageID(); got != 0 {
		t.Fatalf("page id = %d, want 0", got)
	}
	if got := f.PinCount(); got != 0 {
		t.Fatalf("pin count = %d, want 0", got)
	}
	if f.IsDirty() {
		t.Fatal("new frame must be clean")
	}
	if got := f.LSN(); got != 0 {
		t.Fatalf("lsn = %d, want 0", got)
	}
	if len(f.Data()) != page.PageSize {
		t.Fatalf("data length = %d, want %d", len(f.Data()), page.PageSize)
	}
	for i, b := range f.Data() {
		if b != 0 {
			t.Fatalf("data[%d] = %d, want 0", i, b)
		}
	}
}

func TestFrame_DataWritesAreVisible(t *testing.T) {
	f := NewFrame()
	f.Data()[0] = 0xAB
	f.Data()[page.PageSize-1] = 0xCD

	if f.Data()[0] != 0xAB || f.Data()[page.PageSize-1] != 0xCD {
		t.Fatal("writes through Data were not visible")
	}
}

func TestFrame_PinCountRoundTrip(t *testing.T) {
	f := NewFrame()

	f.Pin()
	f.Pin()
	if got := f.PinCount(); got != 2 {
		t.Fatalf("pin count = %d, want 2", got)
	}

	if err := f.Unpin(); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if got := f.PinCount(); got != 1 {
		t.Fatalf("pin count = %d, want 1", got)
	}
	if err := f.Unpin(); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if got := f.PinCount(); got != 0 {
		t.Fatalf("pin count = %d, want 0", got)
	}
}

func TestFrame_IsPinned(t *testing.T) {
	f := NewFrame()
	if f.IsPinned() {
		t.Fatal("new frame must not be pinned")
	}
	f.Pin()
	if !f.IsPinned() {
		t.Fatal("frame must be pinned after Pin")
	}
	if err := f.Unpin(); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if f.IsPinned() {
		t.Fatal("frame must not be pinned after Unpin")
	}
}

func TestFrame_UnpinBelowZeroRejected(t *testing.T) {
	f := NewFrame()
	if err := f.Unpin(); !errors.Is(err, ErrNotPinned) {
		t.Fatalf("unpin unpinned frame: got %v, want ErrNotPinned", err)
	}
}

func TestFrame_DirtyFlagRoundTrip(t *testing.T) {
	f := NewFrame()
	if f.IsDirty() {
		t.Fatal("new frame must be clean")
	}
	f.SetDirty(true)
	if !f.IsDirty() {
		t.Fatal("frame must be dirty after SetDirty(true)")
	}
	f.SetDirty(false)
	if f.IsDirty() {
		t.Fatal("frame must be clean after SetDirty(false)")
	}
}

func TestFrame_LSNRoundTrip(t *testing.T) {
	f := NewFrame()
	f.SetLSN(42)
	if got := f.LSN(); got != 42 {
		t.Fatalf("lsn = %d, want 42", got)
	}
}

func TestFrame_PageIDRoundTrip(t *testing.T) {
	f := NewFrame()
	f.SetPageID(page.ID(7))
	if got := f.PageID(); got != 7 {
		t.Fatalf("page id = %d, want 7", got)
	}
}

func TestFrame_ResetRestoresFreshState(t *testing.T) {
	f := NewFrame()
	f.SetPageID(page.ID(9))
	f.Pin()
	f.SetDirty(true)
	f.SetLSN(123)
	f.Data()[10] = 0xFF

	f.Reset()

	if got := f.PageID(); got != 0 {
		t.Fatalf("page id after reset = %d, want 0", got)
	}
	if got := f.PinCount(); got != 0 {
		t.Fatalf("pin count after reset = %d, want 0", got)
	}
	if f.IsDirty() {
		t.Fatal("frame must be clean after reset")
	}
	if got := f.LSN(); got != 0 {
		t.Fatalf("lsn after reset = %d, want 0", got)
	}
	for i, b := range f.Data() {
		if b != 0 {
			t.Fatalf("data[%d] = %d after reset, want 0", i, b)
		}
	}
}
