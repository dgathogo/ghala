package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"

	"github.com/dgathogo/zenithdb/internal/page"
)

const (
	// Header0Size is the fixed size in bytes of the Page 0 root header.
	Header0Size = 64

	// MagicString is the 16-byte magic identifier for ZenithDB files.
	MagicString = "ZENITHDB_SQL_GO_"

	// FileVersion is the current supported ZenithDB file version.
	FileVersion = 2

	// CatalogRootPageID is the fixed page ID for the system catalog root (sys_tables).
	CatalogRootPageID = 2

	// ReservedPageCount is the total number of reserved system pages: the Page 0
	// header, then the system catalog tables starting at CatalogRootPageID
	// (sys_tables, sys_columns, sys_indexes, sys_types, sys_enums).
	ReservedPageCount page.ID = 7

	// FirstUserPageID is the first Page ID available for user table and index allocations.
	FirstUserPageID page.ID = ReservedPageCount
)

var (
	// ErrInvalidMagic indicates the file does not start with ZENITHDB_SQL_GO_.
	ErrInvalidMagic = errors.New("invalid page 0 magic bytes")

	// ErrInvalidVersion indicates an unsupported database file version.
	ErrInvalidVersion = errors.New("unsupported database file version")

	// ErrChecksumMismatch indicates Page 0 header CRC32 validation failed.
	ErrChecksumMismatch = errors.New("page 0 header checksum mismatch")

	// ErrBufferTooSmall indicates a slice buffer is smaller than Header0Size (64 bytes).
	ErrBufferTooSmall = errors.New("buffer size is smaller than header size")
)

// Header0 represents the 64-byte fixed Page 0 root header of a ZenithDB database file.
type Header0 struct {
	Magic           [16]byte // Bytes 0–15: Magic string (MagicString)
	Version         uint16   // Bytes 16–17: File version (FileVersion)
	PageSize        uint16   // Bytes 18–19: Page size in bytes (PageSize)
	CatalogRootID   page.ID  // Bytes 20–23: Catalog root page ID (CatalogRootPageID)
	CatalogRevision uint32   // Bytes 24–27: Monotonically increasing revision counter
	CatalogRootLSN  uint32   // Bytes 28–31: Last checkpointed WAL frame sequence number for catalog root
	Checksum        uint32   // Bytes 32–35: CRC32-IEEE checksum (with bytes 32-35 zeroed during calculation)
	Reserved1       uint32   // Bytes 36–39: Reserved (0)
	FreelistHead    page.ID  // Bytes 40–43: First page freelist head (0 if empty)
	TotalPageCount  page.ID  // Bytes 44–47: Total allocated page count
	CheckpointLSN   uint32   // Bytes 48–51: Last checkpointed WAL frame sequence number
	NextUserPageID  uint32   // Bytes 52–55: Monotonic next-user-page watermark (0 = unset; derived from references)
	Reserved2       [8]byte  // Bytes 56–63: Reserved padding (0)
}

// NewDefaultHeader0 initializes a new Page 0 header with default system constants.
func NewDefaultHeader0() Header0 {
	var h Header0
	copy(h.Magic[:], MagicString)
	h.Version = FileVersion
	h.PageSize = page.PageSize
	h.CatalogRootID = CatalogRootPageID
	h.TotalPageCount = ReservedPageCount // reserved system pages below FirstUserPageID
	return h
}

var zeroChecksumBytes [4]byte

// computeHeader0Checksum computes the CRC32-IEEE checksum over the 64-byte Header0
// treating bytes 32-35 as zero without mutating the buffer or allocating memory.
func computeHeader0Checksum(buf []byte) uint32 {
	crc := crc32.ChecksumIEEE(buf[0:32])
	crc = crc32.Update(crc, crc32.IEEETable, zeroChecksumBytes[:])
	return crc32.Update(crc, crc32.IEEETable, buf[36:Header0Size])
}

// Encode serializes the 64-byte Header0 into buf using Little-Endian encoding
// and calculates the CRC32-IEEE checksum over bytes 0-63 with bytes 32-35 zeroed.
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

	// Bytes 20–23: Catalog Root Page ID
	binary.LittleEndian.PutUint32(buf[20:24], uint32(h.CatalogRootID))

	// Bytes 24–27: Catalog Revision Counter
	binary.LittleEndian.PutUint32(buf[24:28], h.CatalogRevision)

	// Bytes 28–31: Catalog Root LSN
	binary.LittleEndian.PutUint32(buf[28:32], h.CatalogRootLSN)

	// Bytes 32–35: Zeroed during CRC32 calculation
	buf[32] = 0
	buf[33] = 0
	buf[34] = 0
	buf[35] = 0

	// Bytes 36–39: Reserved
	binary.LittleEndian.PutUint32(buf[36:40], h.Reserved1)

	// Bytes 40–43: Freelist Head
	binary.LittleEndian.PutUint32(buf[40:44], uint32(h.FreelistHead))

	// Bytes 44–47: Total Allocated Page Count
	binary.LittleEndian.PutUint32(buf[44:48], uint32(h.TotalPageCount))

	// Bytes 48–51: Checkpoint LSN
	binary.LittleEndian.PutUint32(buf[48:52], h.CheckpointLSN)

	// Bytes 52–55: Next user page watermark
	binary.LittleEndian.PutUint32(buf[52:56], h.NextUserPageID)

	// Bytes 56–63: Reserved padding
	copy(buf[56:64], h.Reserved2[:])

	// Compute CRC32-IEEE checksum over 64 bytes with 32-35 zeroed
	crc := computeHeader0Checksum(buf)
	binary.LittleEndian.PutUint32(buf[32:36], crc)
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

	// 2. Verify Checksum with bytes 32-35 treated as zero
	storedChecksum := binary.LittleEndian.Uint32(buf[32:36])
	computedChecksum := computeHeader0Checksum(buf)
	if storedChecksum != computedChecksum {
		return ErrChecksumMismatch
	}

	// 3. Verify Version
	version := binary.LittleEndian.Uint16(buf[16:18])
	if version != FileVersion {
		return ErrInvalidVersion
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
	h.CatalogRootID = page.ID(binary.LittleEndian.Uint32(buf[20:24]))
	h.CatalogRevision = binary.LittleEndian.Uint32(buf[24:28])
	h.CatalogRootLSN = binary.LittleEndian.Uint32(buf[28:32])
	h.Checksum = storedChecksum
	h.Reserved1 = binary.LittleEndian.Uint32(buf[36:40])
	h.FreelistHead = page.ID(binary.LittleEndian.Uint32(buf[40:44]))
	h.TotalPageCount = page.ID(binary.LittleEndian.Uint32(buf[44:48]))
	h.CheckpointLSN = binary.LittleEndian.Uint32(buf[48:52])
	h.NextUserPageID = binary.LittleEndian.Uint32(buf[52:56])
	copy(h.Reserved2[:], buf[56:64])

	return nil
}
