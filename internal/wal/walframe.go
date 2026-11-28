package wal

import (
	"encoding/binary"
	"errors"
	"hash/crc32"

	"github.com/dgathogo/zenithdb/internal/page"
)

const (
	// WALFrameHeaderSize is the fixed size in bytes of a WAL frame header.
	WALFrameHeaderSize = 24

	// FrameTypePageWrite identifies a Page Write frame.
	FrameTypePageWrite uint16 = 1

	// FrameTypeCommitMark identifies a Commit Mark frame.
	FrameTypeCommitMark uint16 = 2

	// FrameTypeAbortMark identifies an Abort Mark frame.
	FrameTypeAbortMark uint16 = 3

	// InvalidPageIDMarker is the Page ID value used for frames that target no
	// page (commit/abort markers).
	InvalidPageIDMarker page.ID = 0xFFFFFFFF
)

var (
	// ErrInvalidFrameType indicates a WAL frame header contains an unknown frame type.
	ErrInvalidFrameType = errors.New("invalid WAL frame type")

	// ErrInvalidFrameSize indicates a buffer is smaller than the WAL frame header size.
	ErrInvalidFrameSize = errors.New("buffer size is smaller than WAL frame header")

	// ErrChecksumMismatch indicates a WAL frame checksum mismatch.
	ErrChecksumMismatch = errors.New("checksum mismatch")
)

// zeroCRCBytes is the four zero bytes that stand in for the CRC field (bytes
// 16-19) when a stored checksum is verified. It is package-level so the slice
// passed to crc32 does not escape to the heap.
var zeroCRCBytes [4]byte

// Frame represents a WAL frame header of WALFrameHeaderSize bytes.
//
// Header Layout (Little-Endian):
//   - Bytes 0-3:   uint32 Frame Sequence Number (LSN)
//   - Bytes 4-7:   uint32 Transaction ID
//   - Bytes 8-11:  uint32 Page ID (or InvalidPageIDMarker for Commit / Abort markers)
//   - Bytes 12-13: uint16 Frame Type (FrameTypePageWrite, FrameTypeCommitMark, FrameTypeAbortMark)
//   - Bytes 14-15: uint16 Data Payload Length
//   - Bytes 16-19: uint32 CRC32-IEEE Checksum (over header + payload, with bytes 16-19 zeroed)
//   - Bytes 20-23: uint32 Reserved / Alignment
//
// The frame data payload immediately follows the WALFrameHeaderSize header.
type Frame struct {
	lsn           uint32
	txID          uint32
	pageID        page.ID
	frameType     uint16
	payloadLength uint16
	checksum      uint32
	reserved      uint32
}

// NewFrame creates a Frame with the given header fields.
// The payload length is clamped to a single page (PageSize) which is within uint16 range.
func NewFrame(lsn, txID uint32, pageID page.ID, frameType uint16, payloadLength int) *Frame {
	if payloadLength < 0 {
		payloadLength = 0
	}
	if payloadLength > page.PageSize {
		payloadLength = page.PageSize
	}
	return &Frame{
		lsn:           lsn,
		txID:          txID,
		pageID:        pageID,
		frameType:     frameType,
		payloadLength: uint16(payloadLength),
	}
}

// LSN returns the frame sequence number.
func (f *Frame) LSN() uint32 { return f.lsn }

// TxID returns the transaction ID.
func (f *Frame) TxID() uint32 { return f.txID }

// PageID returns the modified page ID.
func (f *Frame) PageID() page.ID { return f.pageID }

// FrameType returns the frame type.
func (f *Frame) FrameType() uint16 { return f.frameType }

// PayloadLength returns the data payload length.
func (f *Frame) PayloadLength() uint16 { return f.payloadLength }

// Checksum returns the stored CRC32-IEEE checksum.
func (f *Frame) Checksum() uint32 { return f.checksum }

// HeaderSize returns the fixed WAL frame header size (WALFrameHeaderSize bytes).
func (f *Frame) HeaderSize() int { return WALFrameHeaderSize }

// TotalSize returns the total frame size in bytes (header + payload).
func (f *Frame) TotalSize() int {
	return WALFrameHeaderSize + int(f.payloadLength)
}

// IsPageWrite reports whether the frame is a Page Write frame.
func (f *Frame) IsPageWrite() bool { return f.frameType == FrameTypePageWrite }

// IsCommitMark reports whether the frame is a Commit Mark.
func (f *Frame) IsCommitMark() bool { return f.frameType == FrameTypeCommitMark }

// IsAbortMark reports whether the frame is an Abort Mark.
func (f *Frame) IsAbortMark() bool { return f.frameType == FrameTypeAbortMark }

// Encode serializes the WALFrameHeaderSize header and payload into buf, computing the CRC32-IEEE checksum
// over the header (with bytes 16-19 zeroed) plus the payload.
func (f *Frame) Encode(buf, payload []byte) error {
	if len(payload) != int(f.payloadLength) || len(buf) < f.TotalSize() {
		return ErrInvalidFrameSize
	}

	binary.LittleEndian.PutUint32(buf[0:4], f.lsn)
	binary.LittleEndian.PutUint32(buf[4:8], f.txID)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(f.pageID))
	binary.LittleEndian.PutUint16(buf[12:14], f.frameType)
	binary.LittleEndian.PutUint16(buf[14:16], f.payloadLength)
	binary.LittleEndian.PutUint32(buf[16:20], 0) // CRC zeroed during calculation
	binary.LittleEndian.PutUint32(buf[20:24], f.reserved)

	if len(payload) > 0 {
		copy(buf[WALFrameHeaderSize:WALFrameHeaderSize+len(payload)], payload)
	}

	// The CRC field (bytes 16-19) is zeroed above, so the header and the payload
	// that follows it are contiguous: checksum the whole frame in a single call
	// rather than one call per region (each crc32 call pays an init check).
	crc := crc32.ChecksumIEEE(buf[:WALFrameHeaderSize+len(payload)])
	binary.LittleEndian.PutUint32(buf[16:20], crc)
	f.checksum = crc

	return nil
}

// Decode deserializes and validates a WALFrameHeaderSize WAL frame header from buf.
// It verifies the frame type and CRC32-IEEE checksum over the header (with bytes 16-19 zeroed)
// plus the payload.
func (f *Frame) Decode(buf []byte) error {
	if len(buf) < WALFrameHeaderSize {
		return ErrInvalidFrameSize
	}

	frameType := binary.LittleEndian.Uint16(buf[12:14])
	if frameType != FrameTypePageWrite && frameType != FrameTypeCommitMark &&
		frameType != FrameTypeAbortMark {
		return ErrInvalidFrameType
	}

	payloadLength := binary.LittleEndian.Uint16(buf[14:16])
	if payloadLength > page.PageSize || len(buf) < WALFrameHeaderSize+int(payloadLength) {
		return ErrInvalidFrameSize
	}

	f.lsn = binary.LittleEndian.Uint32(buf[0:4])
	f.txID = binary.LittleEndian.Uint32(buf[4:8])
	f.pageID = page.ID(binary.LittleEndian.Uint32(buf[8:12]))
	f.frameType = frameType
	f.payloadLength = payloadLength
	f.checksum = binary.LittleEndian.Uint32(buf[16:20])
	f.reserved = binary.LittleEndian.Uint32(buf[20:24])

	// Verify checksum over the header (with the CRC field at bytes 16-19 treated
	// as zero) plus the payload. The stored checksum occupies the CRC field, so it
	// is skipped; bytes 20-23 (reserved) and the payload are contiguous and are
	// checksummed in one call.
	end := WALFrameHeaderSize + int(f.payloadLength)
	crc := crc32.ChecksumIEEE(buf[0:16])
	crc = crc32.Update(crc, crc32.IEEETable, zeroCRCBytes[:])
	crc = crc32.Update(crc, crc32.IEEETable, buf[20:end])
	if crc != f.checksum {
		return ErrChecksumMismatch
	}

	return nil
}
