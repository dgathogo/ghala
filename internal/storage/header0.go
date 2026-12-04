package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"ghala.dev/internal/page"
)

const (
	// Header0Size is the fixed size in bytes of the Page 0 root header.
	Header0Size = 64

	// MagicString is the 16-byte magic identifier for Ghala files.
	MagicString = "GHALA_DB_FORMAT_"

	// FileVersion is the current supported Ghala file version. It advances
	// whenever the physical on-disk layout changes (row payload format, catalog
	// page layout, index key layout) or the set of base types grows (an older
	// build cannot interpret the new type's catalog entries), so files written by
	// an incompatible build are refused at open instead of failing mid-query on
	// a stale image. Version 14 stores full-text trigram RowID suffixes in
	// big-endian order for monotonic B+Tree leapfrog seeks.
	FileVersion = 14

	// ReservedPageCount is the total number of reserved system pages: the Page 0
	// header, then the five system catalog pages (sys_tables, sys_columns,
	// sys_indexes, sys_types, sys_enums) starting at page 2.
	ReservedPageCount page.ID = 7

	// FirstUserPageID is the first Page ID available for user table and index allocations.
	FirstUserPageID page.ID = ReservedPageCount
)

var (
	// ErrInvalidMagic indicates the file does not start with GHALA_DB_FORMAT_.
	ErrInvalidMagic = errors.New("invalid page 0 magic bytes")

	// ErrInvalidVersion indicates an unsupported database file version.
	ErrInvalidVersion = errors.New("unsupported database file version")

	// ErrChecksumMismatch indicates Page 0 header CRC32 validation failed.
	ErrChecksumMismatch = errors.New("page 0 header checksum mismatch")

	// ErrBufferTooSmall indicates a slice buffer is smaller than Header0Size (64 bytes).
	ErrBufferTooSmall = errors.New("buffer size is smaller than header size")
)

// Header0 represents the 64-byte fixed Page 0 root header of a Ghala database file.
type Header0 struct {
	Magic          [16]byte // Bytes 0–15: Magic string (MagicString)
	Version        uint16   // Bytes 16–17: File version (FileVersion)
	PageSize       uint16   // Bytes 18–19: Page size in bytes (PageSize)
	Checksum       uint32   // Bytes 20–23: CRC32-IEEE checksum (with bytes 20-23 zeroed during calculation)
	TotalPageCount page.ID  // Bytes 24–27: Total allocated page count
	CheckpointLSN  uint64   // Bytes 28–35: Last checkpointed WAL frame sequence number
	NextUserPageID uint32   // Bytes 36–39: Monotonic next-user-page watermark (0 = unset; derived from references)
	FreeListHead   page.ID  // Bytes 40–43: Head page ID of persistent page freelist (0 = empty)
	Reserved       [20]byte // Bytes 44–63: Reserved padding (0)
}

// NewDefaultHeader0 initializes a new Page 0 header with default system constants.
func NewDefaultHeader0() Header0 {
	var h Header0
	copy(h.Magic[:], MagicString)
	h.Version = FileVersion
	h.PageSize = page.PageSize
	h.TotalPageCount = ReservedPageCount // reserved system pages below FirstUserPageID
	return h
}

// zeroChecksumBytes is the four zero bytes that stand in for the Header0 checksum
// field (bytes 20-23) when a stored checksum is verified. It is package-level so
// the slice passed to crc32 does not escape to the heap.
var zeroChecksumBytes [4]byte

// computeHeader0Checksum computes the CRC32-IEEE checksum over the 64-byte Header0
// treating bytes 20-23 as zero without mutating the buffer or allocating memory.
// It is the decode-side path: the stored checksum occupies those bytes.
func computeHeader0Checksum(buf []byte) uint32 {
	crc := crc32.ChecksumIEEE(buf[0:20])
	crc = crc32.Update(crc, crc32.IEEETable, zeroChecksumBytes[:])
	return crc32.Update(crc, crc32.IEEETable, buf[24:Header0Size])
}

// Encode serializes the 64-byte Header0 into buf using Little-Endian encoding
// and calculates the CRC32-IEEE checksum over bytes 0-63 with bytes 20-23 zeroed.
func (h *Header0) Encode(buf []byte) error {
	if len(buf) < Header0Size {
		return ErrBufferTooSmall
	}

	// Bytes 0–15: Magic String
	copy(buf[0:16], h.Magic[:])

	// Bytes 16–17: File Version
	binary.LittleEndian.PutUint16(buf[16:18], h.Version)

	// Bytes 18–19: Page Size
	binary.LittleEndian.PutUint16(buf[18:20], h.PageSize)

	// Bytes 20–23: Zeroed during CRC32 calculation
	buf[20] = 0
	buf[21] = 0
	buf[22] = 0
	buf[23] = 0

	// Bytes 24–27: Total Allocated Page Count
	binary.LittleEndian.PutUint32(buf[24:28], uint32(h.TotalPageCount))

	// Bytes 28–35: Checkpoint LSN
	binary.LittleEndian.PutUint64(buf[28:36], h.CheckpointLSN)

	// Bytes 36–39: Next user page watermark
	binary.LittleEndian.PutUint32(buf[36:40], h.NextUserPageID)

	// Bytes 40–43: Persistent freelist head page ID
	binary.LittleEndian.PutUint32(buf[40:44], uint32(h.FreeListHead))

	// Bytes 44–63: Reserved padding
	copy(buf[44:64], h.Reserved[:])

	// Compute CRC32-IEEE checksum over 64 bytes with 20-23 zeroed. The CRC field is
	// already zero, so the whole header is checksummed in a single call rather than
	// one call per region (each crc32 call pays an init check).
	crc := crc32.ChecksumIEEE(buf[:Header0Size])
	binary.LittleEndian.PutUint32(buf[20:24], crc)
	h.Checksum = crc

	return nil
}

// Decode deserializes and validates a 64-byte Header0 from buf.
// It validates the magic bytes, CRC32 checksum, file version, and page size.
func (h *Header0) Decode(buf []byte) error {
	if len(buf) < Header0Size {
		return ErrBufferTooSmall
	}

	// 1. Verify Magic String
	if !bytes.Equal(buf[0:16], []byte(MagicString)) {
		return ErrInvalidMagic
	}

	// 2. Verify Checksum with bytes 20-23 treated as zero
	storedChecksum := binary.LittleEndian.Uint32(buf[20:24])
	computedChecksum := computeHeader0Checksum(buf)
	if storedChecksum != computedChecksum {
		return ErrChecksumMismatch
	}

	// 3. Verify Version
	version := binary.LittleEndian.Uint16(buf[16:18])
	if version != FileVersion {
		return fmt.Errorf(
			"%w: file version %d, this build supports %d",
			ErrInvalidVersion,
			version,
			FileVersion,
		)
	}

	// 4. Verify Page Size
	pageSize := binary.LittleEndian.Uint16(buf[18:20])
	if pageSize != page.PageSize {
		return page.ErrInvalidPageSize
	}

	// 5. Populate struct fields
	copy(h.Magic[:], buf[0:16])
	h.Version = version
	h.PageSize = pageSize
	h.Checksum = storedChecksum
	h.TotalPageCount = page.ID(binary.LittleEndian.Uint32(buf[24:28]))
	h.CheckpointLSN = binary.LittleEndian.Uint64(buf[28:36])
	h.NextUserPageID = binary.LittleEndian.Uint32(buf[36:40])
	h.FreeListHead = page.ID(binary.LittleEndian.Uint32(buf[40:44]))
	copy(h.Reserved[:], buf[44:64])

	return nil
}
