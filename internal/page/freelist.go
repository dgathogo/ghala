package page

import (
	"bytes"
	"encoding/binary"
)

var zeroFreeListReserved [8]byte

// MaxFreeListEntries returns the maximum number of free page IDs that fit in a trunk page of usableSize bytes.
func MaxFreeListEntries(usableSize int) int {
	if usableSize < EnvelopeSize || usableSize > PageSize {
		return 0
	}
	return (usableSize - EnvelopeSize) / 4
}

// ReadFreeListTrunkHeader validates and decodes the KindFreeListTrunk header from usable.
func ReadFreeListTrunkHeader(usable []byte) (nextTrunk ID, entryCount uint32, err error) {
	if len(usable) < EnvelopeSize || len(usable) > PageSize {
		return 0, 0, ErrCorruptPage
	}
	if Kind(usable[0]) != KindFreeListTrunk {
		return 0, 0, ErrInvalidPageKind
	}
	if usable[1] != 0 || binary.LittleEndian.Uint16(usable[2:4]) != 0 {
		return 0, 0, ErrCorruptPage
	}
	nextTrunk = ID(binary.LittleEndian.Uint32(usable[16:20]))
	if nextTrunk == ControlPageID {
		return 0, 0, ErrCorruptPage
	}
	entryCount = binary.LittleEndian.Uint32(usable[20:24])
	if !bytes.Equal(usable[24:32], zeroFreeListReserved[:]) {
		return 0, 0, ErrCorruptPage
	}
	maxEntries := MaxFreeListEntries(len(usable))
	if entryCount > uint32(maxEntries) {
		return 0, 0, ErrCorruptPage
	}
	return nextTrunk, entryCount, nil
}

// WriteFreeListTrunkHeader writes the trunk header fields and zeroes unused payload bytes.
func WriteFreeListTrunkHeader(usable []byte, nextTrunk ID, entryCount uint32) error {
	if len(usable) < EnvelopeSize || len(usable) > PageSize {
		return ErrCorruptPage
	}
	if Kind(usable[0]) != KindFreeListTrunk {
		return ErrInvalidPageKind
	}
	if nextTrunk == ControlPageID {
		return ErrCorruptPage
	}
	maxEntries := MaxFreeListEntries(len(usable))
	if entryCount > uint32(maxEntries) {
		return ErrCorruptPage
	}

	usable[1] = 0
	usable[2] = 0
	usable[3] = 0
	binary.LittleEndian.PutUint32(usable[16:20], uint32(nextTrunk))
	binary.LittleEndian.PutUint32(usable[20:24], entryCount)
	clear(usable[24:32])
	clear(usable[EnvelopeSize+int(entryCount)*4:])
	return nil
}

// ReadFreeListTrunkEntry validates the trunk header and index, then returns the free PageID at idx.
func ReadFreeListTrunkEntry(usable []byte, idx uint32) (ID, error) {
	_, entryCount, err := ReadFreeListTrunkHeader(usable)
	if err != nil {
		return 0, err
	}
	if idx >= entryCount {
		return 0, ErrCorruptPage
	}
	off := EnvelopeSize + int(idx)*4
	id := ID(binary.LittleEndian.Uint32(usable[off : off+4]))
	if id == SuperblockPageID || id > MaxPageID {
		return 0, ErrCorruptPage
	}
	return id, nil
}

// WriteFreeListTrunkEntry validates the trunk header, index, and freeID, then writes the entry at idx.
func WriteFreeListTrunkEntry(usable []byte, idx uint32, freeID ID) error {
	_, entryCount, err := ReadFreeListTrunkHeader(usable)
	if err != nil {
		return err
	}
	if idx >= entryCount {
		return ErrCorruptPage
	}
	if freeID == SuperblockPageID || freeID > MaxPageID {
		return ErrCorruptPage
	}
	off := EnvelopeSize + int(idx)*4
	binary.LittleEndian.PutUint32(usable[off:off+4], uint32(freeID))
	return nil
}
