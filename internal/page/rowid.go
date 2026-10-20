package page

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// RowIDSize is the fixed size in bytes of an on-disk/in-memory 64-bit RowID.
	RowIDSize = 8

	// BackPointerSize is the size in bytes of a forwarding back-pointer (uint32 Page ID + uint16 Slot Index).
	BackPointerSize = 6

	// FlagTentative (bit 0) is reserved for workspace tentative row identities,
	// ensuring tentative RowIDs never collide with physical ones (flags == 0).
	FlagTentative uint16 = 0x0001
)

// ErrInvalidRowIDSize indicates a buffer is smaller than the required RowIDSize for RowID or BackPointerSize for BackPointer.
var ErrInvalidRowIDSize = errors.New("buffer size is smaller than required rowid size")

// RowID represents a fixed 64-bit record identifier in ZenithDB.
//
// Binary Bit Layout:
//   - Bits 32–63: uint32 Page ID
//   - Bits 16–31: uint16 Slot Index
//   - Bits 0–15:  uint16 Reserved / Flags (set to 0x0000 by default)
//
// Serialized in Little-Endian byte order in heap tuples, forwarding pointers,
// and secondary index leaves.
type RowID uint64

// NewRowID constructs a RowID from a Page ID and a Slot Index with default flags (0).
func NewRowID(pageID ID, slotIndex uint16) RowID {
	return RowID((uint64(pageID) << 32) | (uint64(slotIndex) << 16))
}

// NewRowIDWithFlags constructs a RowID with explicit lower 16-bit flags.
func NewRowIDWithFlags(pageID ID, slotIndex, flags uint16) RowID {
	return RowID((uint64(pageID) << 32) | (uint64(slotIndex) << 16) | uint64(flags))
}

// Uint64 returns the raw 64-bit unsigned integer value.
func (r RowID) Uint64() uint64 {
	return uint64(r)
}

// PageID extracts the 32-bit Page ID (bits 32–63).
func (r RowID) PageID() ID {
	return ID(r >> 32)
}

// SlotIndex extracts the 16-bit Slot Index (bits 16–31).
func (r RowID) SlotIndex() uint16 {
	return uint16((r >> 16) & 0xFFFF)
}

// Flags extracts the 16-bit flags/reserved field (bits 0–15).
func (r RowID) Flags() uint16 {
	return uint16(r & 0xFFFF)
}

// IsZero reports whether the RowID is zero.
func (r RowID) IsZero() bool {
	return r == 0
}

// String returns a human-readable representation in the format "RowID(page:slot)".
func (r RowID) String() string {
	return fmt.Sprintf("RowID(%d:%d)", r.PageID(), r.SlotIndex())
}

// Encode serializes the 64-bit RowID into buf in Little-Endian byte order with zero allocations.
func (r RowID) Encode(buf []byte) error {
	if len(buf) < RowIDSize {
		return ErrInvalidRowIDSize
	}
	binary.LittleEndian.PutUint64(buf[:RowIDSize], uint64(r))
	return nil
}

// Decode deserializes an 8-byte Little-Endian RowID into r with zero allocations.
func (r *RowID) Decode(buf []byte) error {
	if len(buf) < RowIDSize {
		return ErrInvalidRowIDSize
	}
	*r = RowID(binary.LittleEndian.Uint64(buf[:RowIDSize]))
	return nil
}

// DecodeRowID reads an 8-byte Little-Endian RowID from buf with zero allocations.
func DecodeRowID(buf []byte) (RowID, error) {
	if len(buf) < RowIDSize {
		return 0, ErrInvalidRowIDSize
	}
	return RowID(binary.LittleEndian.Uint64(buf[:RowIDSize])), nil
}

// EncodeBackPointer serializes a 6-byte back-pointer (uint32 Page ID + uint16 Slot Index) in Little-Endian order.
func (r RowID) EncodeBackPointer(buf []byte) error {
	if len(buf) < BackPointerSize {
		return ErrInvalidRowIDSize
	}
	binary.LittleEndian.PutUint32(buf[0:4], uint32(r.PageID()))
	binary.LittleEndian.PutUint16(buf[4:6], r.SlotIndex())
	return nil
}

// DecodeBackPointer deserializes a 6-byte Little-Endian back-pointer into a RowID (flags zeroed).
func DecodeBackPointer(buf []byte) (RowID, error) {
	if len(buf) < BackPointerSize {
		return 0, ErrInvalidRowIDSize
	}
	pageID := ID(binary.LittleEndian.Uint32(buf[0:4]))
	slotIndex := binary.LittleEndian.Uint16(buf[4:6])
	return NewRowID(pageID, slotIndex), nil
}
