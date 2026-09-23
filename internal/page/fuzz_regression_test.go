package page

import (
	"encoding/binary"
	"errors"
	"testing"
)

// TestSlottedPage_CompactRejectsHostileSlots locks in the fuzz finding that
// Compact must validate slot bounds before moving payload bytes: previously a
// slot directory pointing outside the page caused a slice-bounds panic
// (stack: slice bounds out of range [57324:8182]).
func TestSlottedPage_CompactRejectsHostileSlots(t *testing.T) {
	// Craft a heap page with one live slot whose offset is far outside the page.
	sp := NewSlottedPage(PageTypeHeap)
	slot0Offset := SlottedHeaderSize
	binary.LittleEndian.PutUint16(sp.data[slot0Offset:], 0xE000)   // offset 57324 > PageSize
	binary.LittleEndian.PutUint16(sp.data[slot0Offset+2:], 0x0010) // length 16
	sp.data[2] = 0x01                                              // slotCount = 1
	sp.data[3] = 0x00

	err := sp.Compact()
	if !errors.Is(err, ErrCorruptedPage) {
		t.Fatalf("expected ErrCorruptedPage for out-of-range slot, got %v", err)
	}
}

// TestSlottedPage_CompactRejectsOverflowingSlots locks in the second half of
// the finding: the running payload pointer must not underflow when the sum of
// live slot lengths exceeds the page payload area.
func TestSlottedPage_CompactRejectsOverflowingSlots(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	// Two live slots whose combined lengths exceed the payload area but each
	// individually stays inside page bounds.
	slotCount := uint16(2)
	sp.data[2] = byte(slotCount)
	sp.data[3] = 0x00

	writeSlot := func(i int, offset, length uint16) {
		dirPos := SlottedHeaderSize + i*SlotSize
		sp.data[dirPos] = byte(offset)
		sp.data[dirPos+1] = byte(offset >> 8)
		sp.data[dirPos+2] = byte(length)
		sp.data[dirPos+3] = byte(length >> 8)
	}

	// Offsets are in-bounds (above directory end, inside page); lengths sum to
	// more than the available payload area.
	writeSlot(0, uint16(SlottedHeaderSize+SlotSize*2), 4000)
	writeSlot(1, uint16(SlottedHeaderSize+SlotSize*2+4000), 6000)

	if err := sp.Compact(); !errors.Is(err, ErrCorruptedPage) {
		t.Fatalf("expected ErrCorruptedPage for overflowing slot lengths, got %v", err)
	}
}
