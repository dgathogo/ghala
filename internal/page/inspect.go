package page

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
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
	rep := SuperblockInspect{ActiveSlot: -1}
	if src == nil {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, nil, ErrCorruptSuperblock
	}

	copy(rep.RawPrefix[:], src[:SuperblockPrefixLen])
	rep.MagicValid = string(src[0:8]) == superblockMagic
	if rep.MagicValid {
		rep.Magic = "GHALA01"
	} else {
		rep.Magic = "hex:" + hex.EncodeToString(src[0:8])
	}

	gotPrefixCRC := binary.LittleEndian.Uint32(src[sbPrefixCRCOff:SuperblockPrefixLen])
	wantPrefixCRC := crc32.Checksum(src[:sbPrefixCRCOff], castagnoliTable)
	rep.PrefixCRCValid = gotPrefixCRC == wantPrefixCRC

	if !rep.MagicValid {
		rep.Error = ErrInvalidMagic.Error()
		return rep, nil, ErrInvalidMagic
	}
	if !rep.PrefixCRCValid {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, nil, ErrCorruptSuperblock
	}

	rep.FormatMajor = binary.LittleEndian.Uint16(src[8:10])
	rep.PageSize = binary.LittleEndian.Uint16(src[10:12])
	rep.ReservedBytesPerPage = binary.LittleEndian.Uint16(src[12:14])
	rep.HeaderFlags = binary.LittleEndian.Uint16(src[14:16])
	rep.ReadCompatFlags = binary.LittleEndian.Uint32(src[16:20])
	rep.WriteCompatFlags = binary.LittleEndian.Uint32(src[20:24])
	rep.DBSalt = binary.LittleEndian.Uint64(src[24:32])
	rep.CipherSuite = binary.LittleEndian.Uint32(src[64:68])
	rep.KDFParams = binary.LittleEndian.Uint32(src[68:72])
	rep.Encrypted = rep.HeaderFlags&HeaderFlagEncrypted != 0

	if rep.FormatMajor != FormatMajor || rep.PageSize != PageSize ||
		rep.HeaderFlags&^HeaderFlagEncrypted != 0 ||
		rep.ReadCompatFlags&^ReadCompatEncrypted != 0 ||
		rep.CipherSuite > CipherSuiteAES256GCM ||
		rep.KDFParams != 0 {
		rep.Error = ErrUnsupportedFormat.Error()
		return rep, nil, ErrUnsupportedFormat
	}

	compatEnc := rep.ReadCompatFlags&ReadCompatEncrypted != 0
	if rep.Encrypted != compatEnc || rep.Encrypted != (rep.CipherSuite == CipherSuiteAES256GCM) || rep.DBSalt == 0 {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, nil, ErrCorruptSuperblock
	}
	if !rep.Encrypted {
		if rep.ReservedBytesPerPage != 0 ||
			!isAllZero(src[32:64]) ||
			!isAllZero(src[sbKeyVerifierOff:sbReservedImmOff]) {
			rep.Error = ErrCorruptSuperblock.Error()
			return rep, nil, ErrCorruptSuperblock
		}
	} else {
		if rep.ReservedBytesPerPage < MinEncryptedReserve ||
			rep.ReservedBytesPerPage > MaxEncryptedReserve ||
			!isAllZero(src[sbKeyVerifierOff+sbKeyVerifierNonceEnd:sbReservedImmOff]) {
			rep.Error = ErrCorruptSuperblock.Error()
			return rep, nil, ErrCorruptSuperblock
		}
	}
	if rep.WriteCompatFlags == 0 && !isAllZero(src[sbReservedImmOff:sbPrefixCRCOff]) {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, nil, ErrCorruptSuperblock
	}

	var c *Cipher
	if !rep.Encrypted {
		if len(encryptionKey) > 0 {
			rep.Error = ErrInvalidKey.Error()
			return rep, nil, ErrInvalidKey
		}
	} else {
		if len(encryptionKey) == 0 {
			return rep, nil, nil
		}
		if len(encryptionKey) != 32 {
			rep.Error = ErrInvalidKey.Error()
			return rep, nil, ErrInvalidKey
		}
		var kdfSalt [32]byte
		copy(kdfSalt[:], src[32:64])
		var keyVerifier [sbKeyVerifierLen]byte
		copy(keyVerifier[:], src[sbKeyVerifierOff:sbReservedImmOff])

		var derr error
		c, derr = DeriveCipher(encryptionKey, kdfSalt, rep.DBSalt)
		if derr != nil {
			rep.Error = ErrInvalidKey.Error()
			return rep, nil, ErrInvalidKey
		}
		var plainVerifier [16]byte
		out, verr := c.verifierAEAD.Open(
			plainVerifier[:0],
			keyVerifier[sbKeyVerifierCipherLen:sbKeyVerifierNonceEnd],
			keyVerifier[:sbKeyVerifierCipherLen],
			src[:sbKeyVerifierAADLen],
		)
		if verr != nil || string(out) != keyVerifierPlain {
			rep.Error = ErrInvalidKey.Error()
			return rep, nil, ErrInvalidKey
		}
	}

	slotOffs := [2]int{SuperblockSlot0Off, SuperblockSlot1Off}
	for i, off := range slotOffs {
		rep.Slots[i].SlotIndex = i
		meta, serr := decodeSlot(&rep.RawPrefix, rep.WriteCompatFlags, src[off:off+SuperblockSlotSize], i, c)
		if serr != nil {
			rep.Slots[i].Error = serr.Error()
			continue
		}
		metaCopy := meta
		rep.Slots[i].Valid = true
		rep.Slots[i].Meta = &metaCopy
	}
	rep.Decrypted = true

	switch {
	case rep.Slots[0].Valid && rep.Slots[1].Valid:
		if rep.Slots[1].Meta.MetaSeq > rep.Slots[0].Meta.MetaSeq {
			rep.ActiveSlot = 1
		} else {
			rep.ActiveSlot = 0
		}
	case rep.Slots[0].Valid:
		rep.ActiveSlot = 0
	case rep.Slots[1].Valid:
		rep.ActiveSlot = 1
	default:
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, c, ErrCorruptSuperblock
	}
	activeCopy := *rep.Slots[rep.ActiveSlot].Meta
	rep.ActiveMeta = &activeCopy
	if rep.ActiveMeta.DynamicReadCompatFlags != 0 {
		rep.Error = ErrUnsupportedFormat.Error()
		return rep, c, ErrUnsupportedFormat
	}
	if c != nil {
		c.AdvanceWrites(rep.ActiveMeta.EncryptedPageWrites)
	}
	return rep, c, nil
}

// InspectWALPage0 decodes a Slot-0-normalized Page 0 image recovered from a committed WAL frame.
func InspectWALPage0(
	src *Buffer,
	rawPrefix [SuperblockPrefixLen]byte,
	writeCompatFlags uint32,
	c *Cipher,
) (SuperblockMeta, error) {
	if src == nil {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	prefixMatch := true
	for i := range SuperblockPrefixLen {
		if src[i] != rawPrefix[i] {
			prefixMatch = false
			break
		}
	}
	if !prefixMatch {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	slotSlice := src[SuperblockSlot0Off : SuperblockSlot0Off+SuperblockSlotSize]
	meta, err := decodeSlot(&rawPrefix, writeCompatFlags, slotSlice, 0, c)
	if err != nil {
		return SuperblockMeta{}, err
	}
	if meta.DynamicReadCompatFlags != 0 {
		return SuperblockMeta{}, ErrUnsupportedFormat
	}
	if meta.MetaSeq != 1 {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	return meta, nil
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
