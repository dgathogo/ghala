package page

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

const (
	// PageTypeHeap identifies a heap data storage page.
	PageTypeHeap uint16 = 1

	// PageTypeBTreeLeaf identifies a B+Tree leaf index page.
	PageTypeBTreeLeaf uint16 = 2

	// PageTypeBTreeInterior identifies a B+Tree interior index page.
	PageTypeBTreeInterior uint16 = 3

	// PageTypeOverflow identifies an overflow page holding a chunk of a large
	// row payload. Overflow pages chain through the header's Next Page ID.
	PageTypeOverflow uint16 = 4

	// PageTypeFree identifies a reclaimed page on the persistent freelist chain.
	PageTypeFree uint16 = 5

	// SlottedHeaderSize is the fixed size in bytes of a slotted page header.
	SlottedHeaderSize = 32

	// SlotSize is the fixed size in bytes of a slot entry in the slot directory.
	SlotSize = 4
)

var (
	// ErrInvalidPageType indicates a page header type does not match the expected type.
	ErrInvalidPageType = errors.New("invalid page type")

	// ErrPageFull indicates insufficient free space to insert the slot and payload.
	ErrPageFull = errors.New("slotted page is full")

	// ErrInvalidSlotIndex indicates the requested slot index is out of range.
	ErrInvalidSlotIndex = errors.New("invalid slot index")

	// ErrSlotDeleted indicates the requested slot has been deleted.
	ErrSlotDeleted = errors.New("slot is deleted")

	// ErrCorruptedPage indicates the slotted page layout or header is corrupted.
	ErrCorruptedPage = errors.New("corrupted slotted page")

	// ErrChecksumMismatch indicates a slotted page failed its CRC32 checksum check.
	ErrChecksumMismatch = errors.New("slotted page checksum mismatch")
)

// Slot represents an entry in the slot directory pointing to a row payload.
type Slot struct {
	Offset uint16
	Length uint16
}

// SlottedPage wraps a PageSize-byte page buffer implementing slotted page architecture.
//
// Header (SlottedHeaderSize Bytes Little-Endian):
//   - Bytes 0-1:   Page Type (PageTypeHeap, PageTypeBTreeLeaf, PageTypeBTreeInterior)
//   - Bytes 2-3:   Slot Count (N)
//   - Bytes 4-5:   Free Space Pointer (Offset to the end of free contiguous space)
//   - Bytes 6-7:   Reserved / Alignment padding
//   - Bytes 8-11:  Next Page ID (uint32)
//   - Bytes 12-15: Prev Leaf Page ID (uint32)
//   - Bytes 16-23: Page LSN (uint64)
//   - Bytes 24-27: Reserved (uint32)
//   - Bytes 28-31: CRC32-IEEE Checksum (uint32, computed with bytes 28-31 zeroed)
//
// Slot Directory:
//   - Starts at SlottedHeaderSize, contains N SlotSize-byte slots: [Offset uint16, Length uint16]
//
// Payload:
//   - Grows backward from the end of the page toward the slot directory.
type SlottedPage struct {
	data []byte
}

// InitSlottedPage initializes a new slotted page in buf with the given pageType.
func InitSlottedPage(buf []byte, pageType uint16) (*SlottedPage, error) {
	if len(buf) < PageSize {
		return nil, ErrInvalidPageSize
	}
	if pageType != PageTypeHeap && pageType != PageTypeBTreeLeaf &&
		pageType != PageTypeBTreeInterior && pageType != PageTypeOverflow &&
		pageType != PageTypeFree {
		return nil, ErrInvalidPageType
	}

	clear(buf[:PageSize])
	sp := &SlottedPage{data: buf[:PageSize]}
	sp.SetPageType(pageType)
	sp.SetSlotCount(0)
	sp.SetFreeSpacePointer(PageSize)
	return sp, nil
}

// WrapSlottedPage validates and wraps an existing PageSize-byte buffer as a
// SlottedPage. The wrapper is returned by pointer, so it is heap-allocated; a
// caller that wraps a page and discards the wrapper (a row decode) can use
// WrapSlottedPageValue to keep it on the stack instead.
func WrapSlottedPage(buf []byte) (*SlottedPage, error) {
	sp, err := WrapSlottedPageValue(buf)
	if err != nil {
		return nil, err
	}
	return &sp, nil
}

// WrapSlottedPageValue is WrapSlottedPage returning the wrapper by value, so a
// caller that does not let it escape avoids the heap allocation the pointer form
// pays on every call. It validates the buffer exactly as WrapSlottedPage does.
func WrapSlottedPageValue(buf []byte) (SlottedPage, error) {
	if len(buf) < PageSize {
		return SlottedPage{}, ErrInvalidPageSize
	}

	sp := SlottedPage{data: buf[:PageSize]}

	pageType := sp.PageType()
	if pageType != PageTypeHeap && pageType != PageTypeBTreeLeaf &&
		pageType != PageTypeBTreeInterior && pageType != PageTypeOverflow &&
		pageType != PageTypeFree {
		return SlottedPage{}, ErrInvalidPageType
	}

	slotCount := sp.SlotCount()
	freeSpacePtr := sp.FreeSpacePointer()

	slotDirEnd := SlottedHeaderSize + int(slotCount)*SlotSize
	if slotDirEnd > int(freeSpacePtr) || int(freeSpacePtr) > PageSize {
		return SlottedPage{}, ErrCorruptedPage
	}

	return sp, nil
}

// NewSlottedPage allocates a new in-memory SlottedPage.
func NewSlottedPage(pageType uint16) *SlottedPage {
	buf := make([]byte, PageSize)
	sp, _ := InitSlottedPage(buf, pageType)
	return sp
}

// Data returns the underlying page-sized slice.
func (sp *SlottedPage) Data() []byte {
	return sp.data
}

// PageType returns the uint16 page type from the header.
func (sp *SlottedPage) PageType() uint16 {
	return binary.LittleEndian.Uint16(sp.data[0:2])
}

// SetPageType updates the uint16 page type in the header.
func (sp *SlottedPage) SetPageType(t uint16) {
	binary.LittleEndian.PutUint16(sp.data[0:2], t)
}

// SlotCount returns the number of slots in the slot directory.
func (sp *SlottedPage) SlotCount() uint16 {
	return binary.LittleEndian.Uint16(sp.data[2:4])
}

// SetSlotCount updates the slot count in the header.
func (sp *SlottedPage) SetSlotCount(count uint16) {
	binary.LittleEndian.PutUint16(sp.data[2:4], count)
}

// FreeSpacePointer returns the offset to the lower boundary of payload data.
func (sp *SlottedPage) FreeSpacePointer() uint16 {
	return binary.LittleEndian.Uint16(sp.data[4:6])
}

// SetFreeSpacePointer updates the free space pointer in the header.
func (sp *SlottedPage) SetFreeSpacePointer(ptr uint16) {
	binary.LittleEndian.PutUint16(sp.data[4:6], ptr)
}

// NextPageID returns the Next Page ID from the header.
func (sp *SlottedPage) NextPageID() ID {
	return ID(binary.LittleEndian.Uint32(sp.data[8:12]))
}

// SetNextPageID updates the Next Page ID in the header.
func (sp *SlottedPage) SetNextPageID(id ID) {
	binary.LittleEndian.PutUint32(sp.data[8:12], uint32(id))
}

// PrevPageID returns the Prev Leaf Page ID from the header.
func (sp *SlottedPage) PrevPageID() ID {
	return ID(binary.LittleEndian.Uint32(sp.data[12:16]))
}

// SetPrevPageID updates the Prev Leaf Page ID in the header.
func (sp *SlottedPage) SetPrevPageID(id ID) {
	binary.LittleEndian.PutUint32(sp.data[12:16], uint32(id))
}

// PageLSN returns the Page LSN from the header.
func (sp *SlottedPage) PageLSN() uint64 {
	return binary.LittleEndian.Uint64(sp.data[16:24])
}

// SetPageLSN updates the Page LSN in the header.
func (sp *SlottedPage) SetPageLSN(lsn uint64) {
	binary.LittleEndian.PutUint64(sp.data[16:24], lsn)
}

// Reserved returns the reserved header word (bytes 24-27). Index trees use it
// on the head leaf to name the interior entry point; other pages leave it
// zero.
func (sp *SlottedPage) Reserved() uint32 {
	return binary.LittleEndian.Uint32(sp.data[24:28])
}

// SetReserved updates the reserved header word (bytes 24-27).
func (sp *SlottedPage) SetReserved(v uint32) {
	binary.LittleEndian.PutUint32(sp.data[24:28], v)
}

// FreeSpace returns the contiguous free space available between the slot directory and the payload area.
func (sp *SlottedPage) FreeSpace() uint16 {
	slotDirEnd := SlottedHeaderSize + int(sp.SlotCount())*SlotSize
	freePtr := int(sp.FreeSpacePointer())
	if freePtr < slotDirEnd || freePtr > PageSize {
		return 0
	}
	return uint16(freePtr - slotDirEnd)
}

// TotalFreeSpace returns the total unallocated space including fragmented dead space from deleted slots.
func (sp *SlottedPage) TotalFreeSpace() uint16 {
	slotCount := sp.SlotCount()
	var livePayloadTotal int
	for i := range slotCount {
		slot := sp.getSlot(i)
		if slot.Length > 0 && slot.Offset > 0 {
			livePayloadTotal += int(slot.Length)
		}
	}
	used := SlottedHeaderSize + int(slotCount)*SlotSize + livePayloadTotal
	if used > PageSize {
		return 0
	}
	return uint16(PageSize - used)
}

// Clear removes all entries from the page, keeping its header identity
// (type, page links, page LSN). Rebuild paths use it to refill an existing
// page without changing its address.
func (sp *SlottedPage) Clear() error {
	count := sp.SlotCount()
	for i := range int(count) {
		sp.putSlot(uint16(i), Slot{Offset: 0, Length: 0})
	}
	sp.SetSlotCount(0)
	return sp.Compact()
}

// getSlot reads a slot entry at the given index without bounds checking.
func (sp *SlottedPage) getSlot(index uint16) Slot {
	offset := SlottedHeaderSize + int(index)*SlotSize
	return Slot{
		Offset: binary.LittleEndian.Uint16(sp.data[offset : offset+2]),
		Length: binary.LittleEndian.Uint16(sp.data[offset+2 : offset+4]),
	}
}

// putSlot writes a slot entry at the given index without bounds checking.
func (sp *SlottedPage) putSlot(index uint16, slot Slot) {
	offset := SlottedHeaderSize + int(index)*SlotSize
	binary.LittleEndian.PutUint16(sp.data[offset:offset+2], slot.Offset)
	binary.LittleEndian.PutUint16(sp.data[offset+2:offset+4], slot.Length)
}

// SlotAt returns the slot directory entry at index. It does not bounds-check
// index; callers must ensure index < SlotCount(). It exists so page layouts
// built on top of SlottedPage (such as B+Tree index pages) can manipulate the
// slot directory directly.
func (sp *SlottedPage) SlotAt(index uint16) Slot {
	return sp.getSlot(index)
}

// SetSlotAt overwrites the slot directory entry at index. It does not
// bounds-check index; callers must ensure index < SlotCount().
func (sp *SlottedPage) SetSlotAt(index uint16, slot Slot) {
	sp.putSlot(index, slot)
}

// Get returns a subslice to the payload data for the specified slot with zero allocations.
func (sp *SlottedPage) Get(index uint16) ([]byte, error) {
	if index >= sp.SlotCount() {
		return nil, ErrInvalidSlotIndex
	}
	slot := sp.getSlot(index)
	if slot.Offset == 0 && slot.Length == 0 {
		return nil, ErrSlotDeleted
	}

	freePtr := sp.FreeSpacePointer()
	if slot.Offset < freePtr || int(slot.Offset)+int(slot.Length) > PageSize {
		return nil, ErrCorruptedPage
	}

	return sp.data[slot.Offset : slot.Offset+slot.Length], nil
}

// Insert appends a new row payload to the page, writing the payload backward from
// the free space pointer. It appends at SlotCount() to keep RowIDs stable; only
// when the slot directory itself cannot grow further on a heap page does it
// reclaim a deleted slot so delete-heavy pages never brick.
func (sp *SlottedPage) Insert(payload []byte) (uint16, error) {
	payloadLen := len(payload)
	if payloadLen > MaxRowSize {
		return 0, ErrRowTooLarge
	}

	requiredSpace := uint16(SlotSize + payloadLen)
	if sp.FreeSpace() < requiredSpace {
		if sp.TotalFreeSpace() >= requiredSpace {
			if err := sp.Compact(); err != nil {
				return 0, err
			}
		}
	}

	slotIndex := sp.SlotCount()
	reuseSlot := false
	if sp.FreeSpace() < requiredSpace {
		// Fall back to reclaiming a dead slot on heap pages when the slot
		// directory cannot grow further.
		if sp.PageType() == PageTypeHeap && sp.FreeSpace() >= uint16(payloadLen) {
			for i := range slotIndex {
				s := sp.getSlot(i)
				if s.Offset == 0 && s.Length == 0 {
					slotIndex = i
					reuseSlot = true
					break
				}
			}
		}
		if !reuseSlot {
			return 0, ErrPageFull
		}
	}

	newFreePtr := sp.FreeSpacePointer() - uint16(payloadLen)
	copy(sp.data[newFreePtr:newFreePtr+uint16(payloadLen)], payload)

	sp.putSlot(slotIndex, Slot{
		Offset: newFreePtr,
		Length: uint16(payloadLen),
	})

	if !reuseSlot {
		sp.SetSlotCount(slotIndex + 1)
	}
	sp.SetFreeSpacePointer(newFreePtr)

	return slotIndex, nil
}

// InsertAt inserts a new row payload and places its slot directory entry at index pos,
// shifting existing slot directory entries [pos .. slotCount-1] to the right.
// The payload data is written to free space without moving or reallocating existing payloads.
func (sp *SlottedPage) InsertAt(pos uint16, payload []byte) (uint16, error) {
	slotIndex, err := sp.Insert(payload)
	if err != nil {
		return 0, err
	}
	if pos >= slotIndex {
		return slotIndex, nil
	}

	newSlot := sp.getSlot(slotIndex)
	for i := slotIndex; i > pos; i-- {
		sp.putSlot(i, sp.getSlot(i-1))
	}
	sp.putSlot(pos, newSlot)

	return pos, nil
}

// Delete marks a slot as deleted by setting its offset and length to 0.
func (sp *SlottedPage) Delete(index uint16) error {
	if index >= sp.SlotCount() {
		return ErrInvalidSlotIndex
	}
	slot := sp.getSlot(index)
	if slot.Offset == 0 && slot.Length == 0 {
		return ErrSlotDeleted
	}

	sp.putSlot(index, Slot{Offset: 0, Length: 0})
	return nil
}

// Update replaces the payload for an existing slot.
// If the payload size is unchanged, it overwrites in-place.
// If smaller, it overwrites in-place and updates the slot length.
// If larger, it places the payload in free space; if contiguous space is insufficient, it compacts first.
func (sp *SlottedPage) Update(index uint16, payload []byte) error {
	if index >= sp.SlotCount() {
		return ErrInvalidSlotIndex
	}
	slot := sp.getSlot(index)
	if slot.Offset == 0 && slot.Length == 0 {
		return ErrSlotDeleted
	}
	dirEnd := SlottedHeaderSize + int(sp.SlotCount())*SlotSize
	if int(slot.Offset) < dirEnd || int(slot.Offset)+int(slot.Length) > PageSize {
		return ErrCorruptedPage
	}

	payloadLen := len(payload)
	if payloadLen > MaxRowSize {
		return ErrRowTooLarge
	}

	oldLen := int(slot.Length)
	if payloadLen <= oldLen {
		copy(sp.data[slot.Offset:slot.Offset+uint16(payloadLen)], payload)
		slot.Length = uint16(payloadLen)
		sp.putSlot(index, slot)
		return nil
	}

	// Payload is expanding.
	delta := uint16(payloadLen)
	if sp.FreeSpace() < delta {
		if sp.TotalFreeSpace()+slot.Length < delta {
			return ErrPageFull
		}
		// Clear old slot so Compact reclaims its bytes for the expanded payload.
		sp.putSlot(index, Slot{Offset: 0, Length: 0})
		if err := sp.Compact(); err != nil {
			return err
		}
		if sp.FreeSpace() < delta {
			return ErrPageFull
		}
	}

	newFreePtr := sp.FreeSpacePointer() - uint16(payloadLen)
	copy(sp.data[newFreePtr:newFreePtr+uint16(payloadLen)], payload)

	sp.putSlot(index, Slot{
		Offset: newFreePtr,
		Length: uint16(payloadLen),
	})
	sp.SetFreeSpacePointer(newFreePtr)

	return nil
}

// SetSlotPayload writes payload into the slot at index, reviving a slot marked
// dead by Delete if necessary. It is used by transaction undo to restore a
// deleted or updated row without disturbing other slots.
func (sp *SlottedPage) SetSlotPayload(index uint16, payload []byte) error {
	if index >= sp.SlotCount() {
		return ErrInvalidSlotIndex
	}
	slot := sp.getSlot(index)
	if slot.Offset != 0 || slot.Length != 0 {
		return sp.Update(index, payload)
	}

	payloadLen := len(payload)
	if payloadLen > MaxRowSize {
		return ErrRowTooLarge
	}
	requiredSpace := uint16(payloadLen)
	if sp.FreeSpace() < requiredSpace {
		if sp.TotalFreeSpace() >= requiredSpace {
			if err := sp.Compact(); err != nil {
				return err
			}
		}
		if sp.FreeSpace() < requiredSpace {
			return ErrPageFull
		}
	}

	newFreePtr := sp.FreeSpacePointer() - uint16(payloadLen)
	copy(sp.data[newFreePtr:newFreePtr+uint16(payloadLen)], payload)
	sp.putSlot(index, Slot{Offset: newFreePtr, Length: uint16(payloadLen)})
	sp.SetFreeSpacePointer(newFreePtr)
	return nil
}

// Compact defragments the page by packing live payloads toward the end of the page and reclaiming dead space.
// Slot indices remain invariant to preserve RowID stability.
func (sp *SlottedPage) Compact() error {
	tempBuf := GetBuffer()
	defer PutBuffer(tempBuf)

	// Copy header
	copy(tempBuf[:SlottedHeaderSize], sp.data[:SlottedHeaderSize])

	slotCount := sp.SlotCount()
	dirEnd := SlottedHeaderSize + int(slotCount)*SlotSize
	if dirEnd > PageSize {
		return ErrCorruptedPage
	}
	currPayloadPtr := uint16(PageSize)

	for i := range slotCount {
		slot := sp.getSlot(i)
		if slot.Offset == 0 && slot.Length == 0 {
			// Keep deleted slot marker
			offset := SlottedHeaderSize + int(i)*SlotSize
			binary.LittleEndian.PutUint16(tempBuf[offset:offset+2], 0)
			binary.LittleEndian.PutUint16(tempBuf[offset+2:offset+4], 0)
			continue
		}

		// Validate slot bounds: live payloads must sit above the slot directory
		// and inside the page. Hostile/corrupted directories (e.g. from a
		// corrupted file) must fail cleanly instead of slicing out of bounds.
		if int(slot.Offset) < dirEnd || int(slot.Offset)+int(slot.Length) > PageSize {
			return ErrCorruptedPage
		}
		if int(currPayloadPtr)-int(slot.Length) < dirEnd {
			return ErrCorruptedPage
		}

		currPayloadPtr -= slot.Length
		copy(tempBuf[currPayloadPtr:currPayloadPtr+slot.Length], sp.data[slot.Offset:slot.Offset+slot.Length])

		offset := SlottedHeaderSize + int(i)*SlotSize
		binary.LittleEndian.PutUint16(tempBuf[offset:offset+2], currPayloadPtr)
		binary.LittleEndian.PutUint16(tempBuf[offset+2:offset+4], slot.Length)
	}

	binary.LittleEndian.PutUint16(tempBuf[2:4], slotCount)
	binary.LittleEndian.PutUint16(tempBuf[4:6], currPayloadPtr)

	copy(sp.data, tempBuf[:])
	return nil
}

var zeroPageCRC [4]byte

// ComputeChecksum computes the CRC32-IEEE checksum over the full PageSize page
// treating the checksum field (bytes 28-31) as zero.
func (sp *SlottedPage) ComputeChecksum() uint32 {
	crc := crc32.ChecksumIEEE(sp.data[:28])
	crc = crc32.Update(crc, crc32.IEEETable, zeroPageCRC[:])
	return crc32.Update(crc, crc32.IEEETable, sp.data[32:PageSize])
}

// StampChecksum writes the computed CRC32-IEEE checksum into bytes 28-31.
func (sp *SlottedPage) StampChecksum() {
	binary.LittleEndian.PutUint32(sp.data[28:32], sp.ComputeChecksum())
}

// VerifyChecksum checks the stored CRC32-IEEE checksum in bytes 28-31 when
// non-zero, returning ErrChecksumMismatch if the page has been corrupted.
func (sp *SlottedPage) VerifyChecksum() error {
	stored := binary.LittleEndian.Uint32(sp.data[28:32])
	if stored == 0 {
		return nil
	}
	if stored != sp.ComputeChecksum() {
		return ErrChecksumMismatch
	}
	return nil
}

// Encode writes the full slotted page into dst with zero allocations, stamping
// its CRC32-IEEE checksum.
func (sp *SlottedPage) Encode(dst []byte) error {
	if len(dst) < PageSize {
		return ErrInvalidPageSize
	}
	sp.StampChecksum()
	copy(dst[:PageSize], sp.data)
	return nil
}

// Decode loads and validates a slotted page from src, including its CRC32
// checksum when stamped.
func (sp *SlottedPage) Decode(src []byte) error {
	if len(src) < PageSize {
		return ErrInvalidPageSize
	}
	copy(sp.data, src[:PageSize])
	if _, err := WrapSlottedPage(sp.data); err != nil {
		return err
	}
	return sp.VerifyChecksum()
}
