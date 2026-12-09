package page

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
)

// WAL header wire constants.
const (
	WALMagic                = "GHALAWAL"
	WALFormatVersion uint16 = 1
)

// WALHeaderSlot represents one 48-byte ping-pong slot of the 8,192-byte WAL header.
type WALHeaderSlot struct {
	Flags             uint32
	DBSalt            uint64
	WALGeneration     uint64
	BaseCheckpointLSN uint64
	HeaderCRC32C      uint32
}

// Encrypted reports whether the WAL header slot has the encrypted flag set.
func (h WALHeaderSlot) Encrypted() bool {
	return h.Flags&WALFlagEncrypted != 0
}

func walHeaderCRC32C(slotIdx int, body44 []byte) uint32 {
	var in [1 + 44]byte
	in[0] = byte(slotIdx)
	copy(in[1:], body44)
	return crc32.Checksum(in[:], castagnoliTable)
}

// EncodeWALHeaderSlot encodes h into dst and returns its byte offset in the 8,192-byte WAL header.
func EncodeWALHeaderSlot(dst *[WALHeaderSlotSize]byte, h WALHeaderSlot) (int64, error) {
	if dst == nil {
		return 0, ErrCorruptWAL
	}
	if h.Flags&^WALFlagEncrypted != 0 {
		return 0, fmt.Errorf("%w: %w", ErrUnsupportedFormat, ErrUnsupportedWAL)
	}
	if h.WALGeneration == math.MaxUint64 || h.BaseCheckpointLSN == math.MaxUint64 {
		return 0, ErrCounterExhausted
	}
	if h.DBSalt == 0 || h.WALGeneration == 0 {
		return 0, ErrCorruptWAL
	}

	slotIdx := int((h.WALGeneration - 1) % 2)
	off := int64(WALHeaderSlot0Off)
	if slotIdx == 1 {
		off = WALHeaderSlot1Off
	}

	clear(dst[:])
	copy(dst[0:8], WALMagic)
	binary.LittleEndian.PutUint16(dst[8:10], WALFormatVersion)
	binary.LittleEndian.PutUint16(dst[10:12], PageSize)
	binary.LittleEndian.PutUint32(dst[12:16], h.Flags)
	binary.LittleEndian.PutUint64(dst[16:24], h.DBSalt)
	binary.LittleEndian.PutUint64(dst[24:32], h.WALGeneration)
	binary.LittleEndian.PutUint64(dst[32:40], h.BaseCheckpointLSN)
	binary.LittleEndian.PutUint32(dst[44:48], walHeaderCRC32C(slotIdx, dst[:44]))
	return off, nil
}

// DecodeWALHeaderSlot decodes and validates a 48-byte WAL header slot for slotIdx (0 or 1).
func DecodeWALHeaderSlot(slot []byte, slotIdx int) (WALHeaderSlot, error) {
	if (slotIdx != 0 && slotIdx != 1) || len(slot) < WALHeaderSlotSize {
		return WALHeaderSlot{}, ErrCorruptWAL
	}
	if string(slot[0:8]) != WALMagic {
		return WALHeaderSlot{}, ErrCorruptWAL
	}
	gotCRC := binary.LittleEndian.Uint32(slot[44:48])
	if gotCRC != walHeaderCRC32C(slotIdx, slot[:44]) {
		return WALHeaderSlot{}, ErrCorruptWAL
	}

	ver := binary.LittleEndian.Uint16(slot[8:10])
	ps := binary.LittleEndian.Uint16(slot[10:12])
	flags := binary.LittleEndian.Uint32(slot[12:16])
	if ver != WALFormatVersion || ps != PageSize || flags&^WALFlagEncrypted != 0 {
		return WALHeaderSlot{}, fmt.Errorf("%w: %w", ErrUnsupportedFormat, ErrUnsupportedWAL)
	}

	dbSalt := binary.LittleEndian.Uint64(slot[16:24])
	walGen := binary.LittleEndian.Uint64(slot[24:32])
	baseCkptLSN := binary.LittleEndian.Uint64(slot[32:40])
	reserved := binary.LittleEndian.Uint32(slot[40:44])

	if reserved != 0 || dbSalt == 0 || walGen == 0 ||
		walGen == math.MaxUint64 || baseCkptLSN == math.MaxUint64 ||
		int((walGen-1)%2) != slotIdx {
		return WALHeaderSlot{}, ErrCorruptWAL
	}

	return WALHeaderSlot{
		Flags:             flags,
		DBSalt:            dbSalt,
		WALGeneration:     walGen,
		BaseCheckpointLSN: baseCkptLSN,
		HeaderCRC32C:      gotCRC,
	}, nil
}

// WALFrameType identifies the record kind stored in a 48-byte WAL frame header.
type WALFrameType uint8

const (
	FramePage       WALFrameType = 1
	FrameCommit     WALFrameType = 2
	FrameRollbackTo WALFrameType = 3
	FrameAbort      WALFrameType = 4
)

// Valid reports whether t is a defined WAL frame type.
func (t WALFrameType) Valid() bool {
	return FramePage <= t && t <= FrameAbort
}

// WALFrameHeader represents the 48-byte header preceding a WAL page or control frame.
type WALFrameHeader struct {
	Type          WALFrameType
	Flags         uint8
	PageID        ID
	LSN           uint64
	TxID          uint64
	Aux64         uint64
	DBTotalPages  uint32
	TxDigest      uint32
	PayloadCRC32C uint32
	HeaderCRC32C  uint32
}

func walFrameHeaderCRC32C(dbSalt, walGeneration uint64, body44 []byte) uint32 {
	var in [16 + 44]byte
	binary.LittleEndian.PutUint64(in[0:8], dbSalt)
	binary.LittleEndian.PutUint64(in[8:16], walGeneration)
	copy(in[16:], body44)
	return crc32.Checksum(in[:], castagnoliTable)
}

func validateWALFrameHeader(h WALFrameHeader, forEncode bool) error {
	if !h.Type.Valid() || h.Flags != 0 {
		return ErrCorruptWAL
	}
	if h.LSN == math.MaxUint64 || h.TxID == math.MaxUint64 {
		if forEncode {
			return ErrCounterExhausted
		}
		return ErrCorruptWAL
	}
	if h.TxID == 0 {
		return ErrCorruptWAL
	}

	switch h.Type {
	case FramePage:
		if h.PageID > MaxPageID || h.Aux64 != 0 || h.DBTotalPages != 0 || h.TxDigest != 0 {
			return ErrCorruptWAL
		}
	case FrameCommit:
		if h.PageID != ControlPageID || h.DBTotalPages == 0 ||
			h.Aux64 > MaxEncryptedPageWrites || h.PayloadCRC32C != 0 {
			return ErrCorruptWAL
		}
	case FrameRollbackTo:
		if h.PageID != ControlPageID || h.Aux64 >= h.LSN ||
			h.DBTotalPages != 0 || h.TxDigest != 0 || h.PayloadCRC32C != 0 {
			return ErrCorruptWAL
		}
	case FrameAbort:
		if h.PageID != ControlPageID || h.Aux64 != 0 ||
			h.DBTotalPages != 0 || h.TxDigest != 0 || h.PayloadCRC32C != 0 {
			return ErrCorruptWAL
		}
	}
	return nil
}

// EncodeWALFrameHeader validates and encodes h into dst bound to dbSalt and walGeneration.
func EncodeWALFrameHeader(dst *[WALFrameHeaderSize]byte, h WALFrameHeader, dbSalt, walGeneration uint64) error {
	if dst == nil || dbSalt == 0 || walGeneration == 0 {
		return ErrCorruptWAL
	}
	if walGeneration == math.MaxUint64 {
		return ErrCounterExhausted
	}
	if err := validateWALFrameHeader(h, true); err != nil {
		return err
	}

	clear(dst[:])
	dst[0] = byte(h.Type)
	dst[1] = h.Flags
	binary.LittleEndian.PutUint32(dst[4:8], uint32(h.PageID))
	binary.LittleEndian.PutUint64(dst[8:16], h.LSN)
	binary.LittleEndian.PutUint64(dst[16:24], h.TxID)
	binary.LittleEndian.PutUint64(dst[24:32], h.Aux64)
	binary.LittleEndian.PutUint32(dst[32:36], h.DBTotalPages)
	binary.LittleEndian.PutUint32(dst[36:40], h.TxDigest)
	binary.LittleEndian.PutUint32(dst[40:44], h.PayloadCRC32C)
	binary.LittleEndian.PutUint32(dst[44:48], walFrameHeaderCRC32C(dbSalt, walGeneration, dst[:44]))
	return nil
}

// DecodeWALFrameHeader validates and decodes a 48-byte WAL frame header from src.
func DecodeWALFrameHeader(src []byte, dbSalt, walGeneration uint64) (WALFrameHeader, error) {
	if len(src) < WALFrameHeaderSize || dbSalt == 0 || walGeneration == 0 || walGeneration == math.MaxUint64 {
		return WALFrameHeader{}, ErrCorruptWAL
	}
	gotCRC := binary.LittleEndian.Uint32(src[44:48])
	if gotCRC != walFrameHeaderCRC32C(dbSalt, walGeneration, src[:44]) {
		return WALFrameHeader{}, ErrCorruptWAL
	}
	if binary.LittleEndian.Uint16(src[2:4]) != 0 {
		return WALFrameHeader{}, ErrCorruptWAL
	}

	h := WALFrameHeader{
		Type:          WALFrameType(src[0]),
		Flags:         src[1],
		PageID:        ID(binary.LittleEndian.Uint32(src[4:8])),
		LSN:           binary.LittleEndian.Uint64(src[8:16]),
		TxID:          binary.LittleEndian.Uint64(src[16:24]),
		Aux64:         binary.LittleEndian.Uint64(src[24:32]),
		DBTotalPages:  binary.LittleEndian.Uint32(src[32:36]),
		TxDigest:      binary.LittleEndian.Uint32(src[36:40]),
		PayloadCRC32C: binary.LittleEndian.Uint32(src[40:44]),
		HeaderCRC32C:  gotCRC,
	}
	if err := validateWALFrameHeader(h, false); err != nil {
		return WALFrameHeader{}, err
	}
	return h, nil
}

// WALPayloadCRC32C computes the salted Castagnoli CRC32C over an 8,192-byte WAL page payload.
func WALPayloadCRC32C(dbSalt, walGeneration uint64, pageBuf *Buffer) uint32 {
	if pageBuf == nil {
		return 0
	}
	var saltPrefix [16]byte
	binary.LittleEndian.PutUint64(saltPrefix[0:8], dbSalt)
	binary.LittleEndian.PutUint64(saltPrefix[8:16], walGeneration)
	crc := crc32.Update(0, castagnoliTable, saltPrefix[:])
	return crc32.Update(crc, castagnoliTable, pageBuf[:])
}

// TxDigestEntry describes one non-unwound FramePage contributing to a commit's TxDigest.
type TxDigestEntry struct {
	WALOffset     int64
	HeaderCRC32C  uint32
	PayloadCRC32C uint32
}

// TxDigest accumulates the CRC32C commit digest over FramePage records in ascending WAL offset order.
type TxDigest struct {
	crc uint32
}

// WriteFrame folds one FramePage's offset and CRCs into the running digest.
func (d *TxDigest) WriteFrame(walOffset int64, headerCRC, payloadCRC uint32) {
	var entry [16]byte
	binary.LittleEndian.PutUint64(entry[0:8], uint64(walOffset))
	binary.LittleEndian.PutUint32(entry[8:12], headerCRC)
	binary.LittleEndian.PutUint32(entry[12:16], payloadCRC)
	d.crc = crc32.Update(d.crc, castagnoliTable, entry[:])
}

// Sum32 returns the current cumulative TxDigest value.
func (d *TxDigest) Sum32() uint32 {
	return d.crc
}

// Reset clears the streaming digest back to its zero state.
func (d *TxDigest) Reset() {
	d.crc = 0
}

// TxDigestSum computes the TxDigest over entries ordered by ascending WALOffset.
func TxDigestSum(entries []TxDigestEntry) uint32 {
	var d TxDigest
	for _, e := range entries {
		d.WriteFrame(e.WALOffset, e.HeaderCRC32C, e.PayloadCRC32C)
	}
	return d.Sum32()
}
