package page

import (
	"encoding/binary"
)

// String returns the human-readable Format v1 name of k.
func (k Kind) String() string {
	switch k {
	case KindTableLeaf:
		return "TableLeaf"
	case KindTableInterior:
		return "TableInterior"
	case KindIndexLeaf:
		return "IndexLeaf"
	case KindIndexInterior:
		return "IndexInterior"
	case KindOverflow:
		return "Overflow"
	case KindFreeListTrunk:
		return "FreeListTrunk"
	case KindFTSSegment:
		return "FTSSegment"
	case KindFTSManifest:
		return "FTSManifest"
	case KindSuperblock:
		return "Superblock"
	default:
		return "Invalid"
	}
}

// SuperblockSlotInspect summarizes verification and decoded metadata for one Page 0 slot.
type SuperblockSlotInspect struct {
	SlotIndex int
	Valid     bool
	Error     string
	Meta      *SuperblockMeta
}

// SuperblockInspect holds read-only forensic inspection output for Page 0.
// It never exposes encryption keys, KDFSalt, or KeyVerifier material.
type SuperblockInspect struct {
	Magic                string
	MagicValid           bool
	PrefixCRCValid       bool
	FormatMajor          uint16
	PageSize             uint16
	ReservedBytesPerPage uint16
	HeaderFlags          uint16
	ReadCompatFlags      uint32
	WriteCompatFlags     uint32
	DBSalt               uint64
	Encrypted            bool
	CipherSuite          uint32
	KDFParams            uint32
	Decrypted            bool
	ActiveSlot           int
	Slots                [2]SuperblockSlotInspect
	ActiveMeta           *SuperblockMeta
	RawPrefix            [SuperblockPrefixLen]byte
	Error                string
}

// InspectSuperblock decodes the immutable unencrypted Page 0 prefix and, when plaintext or a valid
// 32-byte encryptionKey is provided, verifies and decodes both ping-pong superblock slots.
// On an encrypted database without a key, InspectSuperblock returns prefix metadata with
// Encrypted=true, Decrypted=false, ActiveSlot=-1 and nil error.
func InspectSuperblock(src *Buffer, encryptionKey []byte) (SuperblockInspect, *Cipher, error) {
	rep, _, _, c, err := decodeSuperblockCore(src, encryptionKey, true, true)
	return rep, c, err
}

// InspectWALPage0 decodes a Slot-0-normalized Page 0 image recovered from a committed WAL frame.
func InspectWALPage0(
	src *Buffer,
	rawPrefix [SuperblockPrefixLen]byte,
	writeCompatFlags uint32,
	c *Cipher,
) (SuperblockMeta, error) {
	return decodeWALPage0(src, &rawPrefix, writeCompatFlags, c)
}

// SlottedHeaderInspect describes the 16-byte TypeHeader of a table or index B+Tree page.
type SlottedHeaderInspect struct {
	CellCount      uint16
	ContentStart   uint16
	FragFree       uint16
	PrevLeaf       ID
	NextLeaf       ID
	RightmostChild ID
}

// ChainHeaderInspect describes the 16-byte TypeHeader of an overflow or FTS page.
type ChainHeaderInspect struct {
	NextPageID ID
	ChunkBytes uint16
	ChainSeq   uint32
}

// FreeListHeaderInspect describes the 16-byte TypeHeader of a freelist trunk page.
type FreeListHeaderInspect struct {
	NextTrunk  ID
	EntryCount uint32
}

// BufferInspect summarizes the envelope, integrity, and kind-specific TypeHeader metadata
// for one non-superblock database page without decoding row data.
type BufferInspect struct {
	PageID           ID
	Kind             Kind
	KindName         string
	Flags            uint8
	EnvelopeReserved uint16
	Encrypted        bool
	AEADVerified     bool
	CRCValid         bool
	ReservedTailZero bool
	PageLSN          uint64
	UsableSize       int
	Slotted          *SlottedHeaderInspect
	Chain            *ChainHeaderInspect
	FreeList         *FreeListHeaderInspect
	Error            string
}

// InspectPageBuffer validates and extracts structural metadata from src for non-superblock page id.
// When encrypted && c == nil (keyless mode), only unencrypted envelope bytes 0..3 and tail
// zero-padding are inspected.
func InspectPageBuffer(
	src *Buffer,
	id ID,
	dbSalt uint64,
	reservedBytes uint16,
	encrypted bool,
	c *Cipher,
) (BufferInspect, error) {
	if src == nil {
		return BufferInspect{PageID: id}, ErrCorruptPage
	}
	if id == SuperblockPageID || id > MaxPageID {
		return BufferInspect{PageID: id}, ErrInvalidPageID
	}
	usable, err := UsableSize(reservedBytes, encrypted)
	if err != nil {
		return BufferInspect{PageID: id}, err
	}

	kind := Kind(src[0])
	rep := BufferInspect{
		PageID:           id,
		Kind:             kind,
		KindName:         kind.String(),
		Flags:            src[1],
		EnvelopeReserved: binary.LittleEndian.Uint16(src[2:4]),
		Encrypted:        encrypted,
		UsableSize:       usable,
		ReservedTailZero: !encrypted || isAllZero(src[usable+MinEncryptedReserve:]),
	}
	if encrypted && c == nil {
		return rep, nil
	}

	var plain Buffer
	if err := OpenPage(&plain, src, id, dbSalt, usable, c); err != nil {
		rep.Error = err.Error()
		return rep, nil //nolint:nilerr // forensic report surfaces page verification error in rep.Error
	}
	rep.CRCValid = true
	rep.AEADVerified = encrypted
	rep.PageLSN = binary.LittleEndian.Uint64(plain[8:16])

	th := plain[16:EnvelopeSize]
	switch kind {
	case KindTableLeaf, KindIndexLeaf:
		rep.Slotted = &SlottedHeaderInspect{
			CellCount:    binary.LittleEndian.Uint16(th[0:2]),
			ContentStart: binary.LittleEndian.Uint16(th[2:4]),
			FragFree:     binary.LittleEndian.Uint16(th[4:6]),
			PrevLeaf:     ID(binary.LittleEndian.Uint32(th[8:12])),
			NextLeaf:     ID(binary.LittleEndian.Uint32(th[12:16])),
		}
	case KindTableInterior, KindIndexInterior:
		rep.Slotted = &SlottedHeaderInspect{
			CellCount:      binary.LittleEndian.Uint16(th[0:2]),
			ContentStart:   binary.LittleEndian.Uint16(th[2:4]),
			FragFree:       binary.LittleEndian.Uint16(th[4:6]),
			RightmostChild: ID(binary.LittleEndian.Uint32(th[8:12])),
		}
	case KindOverflow, KindFTSSegment, KindFTSManifest:
		ch, cerr := ReadChainHeader(plain[1], th, usable-EnvelopeSize)
		if cerr != nil {
			rep.Error = cerr.Error()
		} else {
			rep.Chain = &ChainHeaderInspect{
				NextPageID: ch.NextPageID,
				ChunkBytes: ch.ChunkBytes,
				ChainSeq:   ch.ChainSeq,
			}
		}
	case KindFreeListTrunk:
		nextTrunk, entryCount, ferr := ReadFreeListTrunkHeader(plain[:usable])
		if ferr != nil {
			rep.Error = ferr.Error()
		} else {
			rep.FreeList = &FreeListHeaderInspect{
				NextTrunk:  nextTrunk,
				EntryCount: entryCount,
			}
		}
	}
	return rep, nil
}
