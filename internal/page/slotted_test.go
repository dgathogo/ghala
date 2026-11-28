package page

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
)

func TestSlottedPage_Constants(t *testing.T) {
	if PageTypeHeap != 1 {
		t.Fatalf("expected PageTypeHeap to be 1, got %d", PageTypeHeap)
	}
	if PageTypeBTreeLeaf != 2 {
		t.Fatalf("expected PageTypeBTreeLeaf to be 2, got %d", PageTypeBTreeLeaf)
	}
	if PageTypeBTreeInterior != 3 {
		t.Fatalf("expected PageTypeBTreeInterior to be 3, got %d", PageTypeBTreeInterior)
	}
	if SlottedHeaderSize != 32 {
		t.Fatalf("expected SlottedHeaderSize to be 32, got %d", SlottedHeaderSize)
	}
	if SlotSize != 4 {
		t.Fatalf("expected SlotSize to be 4, got %d", SlotSize)
	}
	if MaxPayloadSize != PageSize-SlottedHeaderSize-SlotSize {
		t.Fatalf("expected MaxPayloadSize to be %d, got %d", PageSize-SlottedHeaderSize-SlotSize, MaxPayloadSize)
	}
	if MaxRowSize != 8100 {
		t.Fatalf("expected MaxRowSize to be 8100, got %d", MaxRowSize)
	}
}

func TestSlottedPage_HeaderRoundTrip(t *testing.T) {
	buf := make([]byte, PageSize)
	sp, err := InitSlottedPage(buf, PageTypeHeap)
	if err != nil {
		t.Fatalf("InitSlottedPage failed: %v", err)
	}

	sp.SetNextPageID(42)
	sp.SetPrevPageID(21)
	sp.SetPageLSN(9999)

	if sp.PageType() != PageTypeHeap {
		t.Errorf("expected page type %d, got %d", PageTypeHeap, sp.PageType())
	}
	if sp.SlotCount() != 0 {
		t.Errorf("expected slot count 0, got %d", sp.SlotCount())
	}
	if sp.FreeSpacePointer() != PageSize {
		t.Errorf("expected free space pointer %d, got %d", PageSize, sp.FreeSpacePointer())
	}
	if sp.NextPageID() != 42 {
		t.Errorf("expected next page ID 42, got %d", sp.NextPageID())
	}
	if sp.PrevPageID() != 21 {
		t.Errorf("expected prev page ID 21, got %d", sp.PrevPageID())
	}
	if sp.PageLSN() != 9999 {
		t.Errorf("expected page LSN 9999, got %d", sp.PageLSN())
	}

	// Verify Little-Endian raw binary layout in header
	rawPageType := binary.LittleEndian.Uint16(buf[0:2])
	if rawPageType != PageTypeHeap {
		t.Errorf("raw page type mismatch: expected %d, got %d", PageTypeHeap, rawPageType)
	}
	rawSlotCount := binary.LittleEndian.Uint16(buf[2:4])
	if rawSlotCount != 0 {
		t.Errorf("raw slot count mismatch: expected 0, got %d", rawSlotCount)
	}
	rawFreeSpacePtr := binary.LittleEndian.Uint16(buf[4:6])
	if rawFreeSpacePtr != PageSize {
		t.Errorf("raw free space pointer mismatch: expected %d, got %d", PageSize, rawFreeSpacePtr)
	}
	rawNext := binary.LittleEndian.Uint32(buf[8:12])
	if rawNext != 42 {
		t.Errorf("raw next page ID mismatch: expected 42, got %d", rawNext)
	}
	rawPrev := binary.LittleEndian.Uint32(buf[12:16])
	if rawPrev != 21 {
		t.Errorf("raw prev page ID mismatch: expected 21, got %d", rawPrev)
	}
	rawLSN := binary.LittleEndian.Uint32(buf[16:20])
	if rawLSN != 9999 {
		t.Errorf("raw page LSN mismatch: expected 9999, got %d", rawLSN)
	}

	// Wrap existing buffer and verify
	wrapped, err := WrapSlottedPage(buf)
	if err != nil {
		t.Fatalf("WrapSlottedPage failed: %v", err)
	}
	if wrapped.NextPageID() != 42 || wrapped.PrevPageID() != 21 || wrapped.PageLSN() != 9999 {
		t.Errorf("wrapped page header mismatch")
	}
}

func TestSlottedPage_InsertAndGet(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	payload1 := []byte("hello zenithdb slotted page")
	payload2 := []byte("second payload for testing slot layout")

	slot0, err := sp.Insert(payload1)
	if err != nil {
		t.Fatalf("insert payload1 failed: %v", err)
	}
	if slot0 != 0 {
		t.Fatalf("expected slot 0, got %d", slot0)
	}

	// Payload 1 should grow backward from the end of the page
	expectedOffset0 := uint16(PageSize - len(payload1))
	if sp.FreeSpacePointer() != expectedOffset0 {
		t.Fatalf("expected free space pointer %d, got %d", expectedOffset0, sp.FreeSpacePointer())
	}

	slot1, err := sp.Insert(payload2)
	if err != nil {
		t.Fatalf("insert payload2 failed: %v", err)
	}
	if slot1 != 1 {
		t.Fatalf("expected slot 1, got %d", slot1)
	}

	expectedOffset1 := expectedOffset0 - uint16(len(payload2))
	if sp.FreeSpacePointer() != expectedOffset1 {
		t.Fatalf("expected free space pointer %d, got %d", expectedOffset1, sp.FreeSpacePointer())
	}

	// Verify reads
	got1, err := sp.Get(slot0)
	if err != nil {
		t.Fatalf("get slot0 failed: %v", err)
	}
	if !bytes.Equal(got1, payload1) {
		t.Fatalf("payload1 mismatch: expected %q, got %q", payload1, got1)
	}

	got2, err := sp.Get(slot1)
	if err != nil {
		t.Fatalf("get slot1 failed: %v", err)
	}
	if !bytes.Equal(got2, payload2) {
		t.Fatalf("payload2 mismatch: expected %q, got %q", payload2, got2)
	}

	// Out of bounds get
	if _, err := sp.Get(2); !errors.Is(err, ErrInvalidSlotIndex) {
		t.Fatalf("expected ErrInvalidSlotIndex for slot 2, got %v", err)
	}
}

func TestSlottedPage_SlotAtSetSlotAt(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)
	payload := []byte("slot accessor payload")
	idx, err := sp.Insert(payload)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// SlotAt must expose the live slot written by Insert.
	slot := sp.SlotAt(idx)
	if int(slot.Length) != len(payload) {
		t.Fatalf("slot length = %d, want %d", slot.Length, len(payload))
	}
	if slot.Offset == 0 {
		t.Fatal("slot offset must be non-zero for a live slot")
	}

	// SetSlotAt must overwrite the entry in place (here: mark it deleted).
	sp.SetSlotAt(idx, Slot{Offset: 0, Length: 0})
	if got := sp.SlotAt(idx); got != (Slot{}) {
		t.Fatalf("slot after SetSlotAt = %+v, want zero slot", got)
	}
	if _, err := sp.Get(idx); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("get after clearing slot: got %v, want ErrSlotDeleted", err)
	}
}

func TestSlottedPage_MaxRowBoundary(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	// Exact max row boundary
	maxPayload := make([]byte, MaxRowSize)
	for i := range maxPayload {
		maxPayload[i] = byte(i % 256)
	}

	slot, err := sp.Insert(maxPayload)
	if err != nil {
		t.Fatalf("inserting MaxRowSize payload failed: %v", err)
	}
	if slot != 0 {
		t.Fatalf("expected slot 0, got %d", slot)
	}

	got, err := sp.Get(slot)
	if err != nil {
		t.Fatalf("get max payload failed: %v", err)
	}
	if !bytes.Equal(got, maxPayload) {
		t.Fatal("max payload content mismatch")
	}

	// Exceeding MaxRowSize must return ErrRowTooLarge
	sp2 := NewSlottedPage(PageTypeHeap)
	oversizedPayload := make([]byte, MaxRowSize+1)
	_, err = sp2.Insert(oversizedPayload)
	if !errors.Is(err, ErrRowTooLarge) {
		t.Fatalf("expected ErrRowTooLarge for MaxRowSize+1 bytes, got %v", err)
	}
}

func TestSlottedPage_PageFull(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	chunk := make([]byte, 1000)
	for i := range 8 {
		_, err := sp.Insert(chunk)
		if err != nil {
			t.Fatalf("insert chunk %d failed: %v", i, err)
		}
	}

	// Contiguous space is now small (< 1000 bytes)
	_, err := sp.Insert(chunk)
	if !errors.Is(err, ErrPageFull) {
		t.Fatalf("expected ErrPageFull, got %v", err)
	}
}

func TestSlottedPage_DeleteAndCompact(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	p0 := []byte("row 0 - preserve")
	p1 := []byte("row 1 - delete me")
	p2 := []byte("row 2 - also preserve")

	s0, _ := sp.Insert(p0)
	s1, _ := sp.Insert(p1)
	s2, _ := sp.Insert(p2)

	initialFreeSpace := sp.FreeSpace()

	// Delete slot 1
	if err := sp.Delete(s1); err != nil {
		t.Fatalf("delete slot 1 failed: %v", err)
	}

	// Slot 1 should report deleted
	if _, err := sp.Get(s1); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("expected ErrSlotDeleted, got %v", err)
	}

	// Deleting already deleted slot should return ErrSlotDeleted
	if err := sp.Delete(s1); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("expected ErrSlotDeleted on re-delete, got %v", err)
	}

	// Deleting invalid slot
	if err := sp.Delete(99); !errors.Is(err, ErrInvalidSlotIndex) {
		t.Fatalf("expected ErrInvalidSlotIndex, got %v", err)
	}

	// Compact page to reclaim dead space from slot 1
	if err := sp.Compact(); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	// Free space should have grown by exactly len(p1)
	expectedNewFreeSpace := initialFreeSpace + uint16(len(p1))
	if sp.FreeSpace() != expectedNewFreeSpace {
		t.Fatalf("expected free space %d after compact, got %d", expectedNewFreeSpace, sp.FreeSpace())
	}

	// Preserved rows must still be intact and at their original slot indices
	got0, err := sp.Get(s0)
	if err != nil || !bytes.Equal(got0, p0) {
		t.Fatalf("row 0 corrupted after compact: %v", err)
	}

	got2, err := sp.Get(s2)
	if err != nil || !bytes.Equal(got2, p2) {
		t.Fatalf("row 2 corrupted after compact: %v", err)
	}
}

func TestSlottedPage_RowIDStabilityOnTrailingDeleteAndCompact(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	s0, _ := sp.Insert([]byte("row 0"))
	s1, _ := sp.Insert([]byte("row 1"))
	s2, _ := sp.Insert([]byte("row 2 (trailing)"))

	if s2 != 2 {
		t.Fatalf("expected s2 to be slot 2, got %d", s2)
	}

	// Delete trailing slot 2
	if err := sp.Delete(s2); err != nil {
		t.Fatalf("delete s2 failed: %v", err)
	}

	// Compact page
	if err := sp.Compact(); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	// Slot count must remain 3 to preserve RowID stability
	if sp.SlotCount() != 3 {
		t.Fatalf("expected slot count to remain 3 after compact, got %d", sp.SlotCount())
	}

	// Get(2) must return ErrSlotDeleted, NOT ErrInvalidSlotIndex
	if _, err := sp.Get(s2); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("expected ErrSlotDeleted for slot 2 after compact, got %v", err)
	}

	// Next insert must be assigned slot 3, NOT reusing deleted slot 2
	s3, err := sp.Insert([]byte("row 3 (new row)"))
	if err != nil {
		t.Fatalf("insert s3 failed: %v", err)
	}
	if s3 != 3 {
		t.Fatalf("expected new row to get slot 3, got %d (RowID reused!)", s3)
	}

	// Slot 2 must still be reported deleted
	if _, err := sp.Get(s2); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("expected slot 2 to remain ErrSlotDeleted, got %v", err)
	}

	// Live slots must be intact
	r0, _ := sp.Get(s0)
	r1, _ := sp.Get(s1)
	r3, _ := sp.Get(s3)
	if string(r0) != "row 0" || string(r1) != "row 1" || string(r3) != "row 3 (new row)" {
		t.Fatalf("row contents mismatch: %q, %q, %q", r0, r1, r3)
	}
}

func TestSlottedPage_Update(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	original := []byte("original payload")
	slot, err := sp.Insert(original)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// 1. Same-size update (in-place)
	sameSize := []byte("modified payload")
	if err := sp.Update(slot, sameSize); err != nil {
		t.Fatalf("same size update failed: %v", err)
	}
	got, _ := sp.Get(slot)
	if !bytes.Equal(got, sameSize) {
		t.Fatalf("expected %q, got %q", sameSize, got)
	}

	// 2. Smaller-size update
	smaller := []byte("smaller")
	if err := sp.Update(slot, smaller); err != nil {
		t.Fatalf("smaller update failed: %v", err)
	}
	got, _ = sp.Get(slot)
	if !bytes.Equal(got, smaller) {
		t.Fatalf("expected %q, got %q", smaller, got)
	}

	// 3. Larger-size update
	larger := []byte("substantially larger payload than the original")
	if err := sp.Update(slot, larger); err != nil {
		t.Fatalf("larger update failed: %v", err)
	}
	got, _ = sp.Get(slot)
	if !bytes.Equal(got, larger) {
		t.Fatalf("expected %q, got %q", larger, got)
	}

	// 4. Oversized update
	tooLarge := make([]byte, MaxRowSize+1)
	if err := sp.Update(slot, tooLarge); !errors.Is(err, ErrRowTooLarge) {
		t.Fatalf("expected ErrRowTooLarge, got %v", err)
	}

	// 5. Update deleted slot
	_ = sp.Delete(slot)
	if err := sp.Update(slot, sameSize); !errors.Is(err, ErrSlotDeleted) {
		t.Fatalf("expected ErrSlotDeleted, got %v", err)
	}

	// 6. Update out of range slot
	if err := sp.Update(99, sameSize); !errors.Is(err, ErrInvalidSlotIndex) {
		t.Fatalf("expected ErrInvalidSlotIndex, got %v", err)
	}
}

func TestSlottedPage_ValidationErrors(t *testing.T) {
	t.Run("short buffer wrap", func(t *testing.T) {
		shortBuf := make([]byte, PageSize-1)
		_, err := WrapSlottedPage(shortBuf)
		if !errors.Is(err, ErrInvalidPageSize) {
			t.Fatalf("expected ErrInvalidPageSize, got %v", err)
		}
	})

	t.Run("short buffer init", func(t *testing.T) {
		shortBuf := make([]byte, PageSize-1)
		_, err := InitSlottedPage(shortBuf, PageTypeHeap)
		if !errors.Is(err, ErrInvalidPageSize) {
			t.Fatalf("expected ErrInvalidPageSize, got %v", err)
		}
	})

	t.Run("invalid page type init", func(t *testing.T) {
		buf := make([]byte, PageSize)
		_, err := InitSlottedPage(buf, 99)
		if !errors.Is(err, ErrInvalidPageType) {
			t.Fatalf("expected ErrInvalidPageType, got %v", err)
		}
	})

	t.Run("corrupted free space pointer", func(t *testing.T) {
		buf := make([]byte, PageSize)
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		// Corrupt freeSpacePointer to be smaller than header
		binary.LittleEndian.PutUint16(buf[4:6], 10)
		_, err := WrapSlottedPage(buf)
		if !errors.Is(err, ErrCorruptedPage) {
			t.Fatalf("expected ErrCorruptedPage, got %v", err)
		}
		_ = sp
	})

	t.Run("corrupted slot count beyond page boundary", func(t *testing.T) {
		buf := make([]byte, PageSize)
		_, _ = InitSlottedPage(buf, PageTypeHeap)
		binary.LittleEndian.PutUint16(buf[2:4], 3000) // 3000 * 4 = 12000 > PageSize
		_, err := WrapSlottedPage(buf)
		if !errors.Is(err, ErrCorruptedPage) {
			t.Fatalf("expected ErrCorruptedPage, got %v", err)
		}
	})
}

// TestWrapSlottedPageValue_MatchesPointerForm pins that the value-returning
// wrapper validates a buffer exactly as the pointer form does, so a caller can
// use it on the hot decode path without changing behavior.
func TestWrapSlottedPageValue_MatchesPointerForm(t *testing.T) {
	valid := make([]byte, PageSize)
	if _, err := InitSlottedPage(valid, PageTypeHeap); err != nil {
		t.Fatalf("InitSlottedPage: %v", err)
	}
	if _, err := WrapSlottedPageValue(valid); err != nil {
		t.Fatalf("valid page: WrapSlottedPageValue: %v", err)
	}

	cases := []struct {
		name string
		buf  []byte
		want error
	}{
		{"short buffer", make([]byte, PageSize-1), ErrInvalidPageSize},
		{"invalid page type", make([]byte, PageSize), ErrInvalidPageType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ptrErr := WrapSlottedPage(tc.buf)
			_, valErr := WrapSlottedPageValue(tc.buf)
			if !errors.Is(ptrErr, tc.want) {
				t.Fatalf("WrapSlottedPage err = %v, want %v", ptrErr, tc.want)
			}
			if !errors.Is(valErr, tc.want) {
				t.Fatalf("WrapSlottedPageValue err = %v, want %v", valErr, tc.want)
			}
		})
	}
}

func TestSlottedPage_EncodeDecode(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)
	_, _ = sp.Insert([]byte("item 1"))
	_, _ = sp.Insert([]byte("item 2"))

	dst := make([]byte, PageSize)
	if err := sp.Encode(dst); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	decoded := NewSlottedPage(PageTypeHeap)
	if err := decoded.Decode(dst); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.SlotCount() != 2 {
		t.Fatalf("expected decoded slot count 2, got %d", decoded.SlotCount())
	}

	p1, _ := decoded.Get(0)
	p2, _ := decoded.Get(1)
	if string(p1) != "item 1" || string(p2) != "item 2" {
		t.Fatalf("decoded content mismatch: %q, %q", p1, p2)
	}
}

func TestSlottedPage_ConcurrentReads(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)
	p0 := []byte("concurrent read test payload alpha")
	p1 := []byte("concurrent read test payload beta")

	s0, _ := sp.Insert(p0)
	s1, _ := sp.Insert(p1)

	var wg sync.WaitGroup
	const readers = 16
	const readsPerReader = 100

	wg.Add(readers)
	for range readers {
		go func() {
			defer wg.Done()
			for range readsPerReader {
				got0, err0 := sp.Get(s0)
				if err0 != nil || !bytes.Equal(got0, p0) {
					t.Errorf("concurrent read s0 failed: %v", err0)
					return
				}
				got1, err1 := sp.Get(s1)
				if err1 != nil || !bytes.Equal(got1, p1) {
					t.Errorf("concurrent read s1 failed: %v", err1)
					return
				}
			}
		}()
	}

	wg.Wait()
}

// Contract: a hostile page whose SlotCount overflows uint16 when multiplied by
// SlotSize (e.g. 16384 * 4 == 0 in uint16) must be rejected with
// ErrCorruptedPage rather than passing validation and panicking on Get.
func TestWrapSlottedPage_RejectsSlotCountOverflow(t *testing.T) {
	buf := make([]byte, PageSize)
	sp, err := InitSlottedPage(buf, PageTypeHeap)
	if err != nil {
		t.Fatalf("InitSlottedPage: %v", err)
	}
	sp.SetSlotCount(16384) // 16384 * 4 overflows uint16 to 0
	if _, err := WrapSlottedPageValue(buf); !errors.Is(err, ErrCorruptedPage) {
		t.Fatalf("WrapSlottedPageValue(slotCount=16384): err = %v, want ErrCorruptedPage", err)
	}
}

// Contract: Compact must reject corrupted overlapping slots whose total live
// payload bytes would overwrite the slot directory.
func TestSlottedPage_CompactRejectsDirectoryOverwrite(t *testing.T) {
	buf := make([]byte, PageSize)
	sp, err := InitSlottedPage(buf, PageTypeHeap)
	if err != nil {
		t.Fatalf("InitSlottedPage: %v", err)
	}
	// Two corrupted slots pointing to the same 4090-byte slice: total live
	// bytes = 8180, leaving currPayloadPtr = 12 < dirEnd (32).
	sp.SetSlotCount(2)
	sp.SetFreeSpacePointer(100)
	sp.SetSlotAt(0, Slot{Offset: 100, Length: 4090})
	sp.SetSlotAt(1, Slot{Offset: 100, Length: 4090})
	if err := sp.Compact(); !errors.Is(err, ErrCorruptedPage) {
		t.Fatalf("Compact on overlapping oversized slots: err = %v, want ErrCorruptedPage", err)
	}
}
