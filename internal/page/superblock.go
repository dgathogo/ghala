package page

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"math"
)

// FormatMajor is the Format v1 major version number stored in Page 0.
const FormatMajor uint16 = 1

const (
	superblockMagic        = "GHALA01\x00"
	keyVerifierPlain       = "GHALA01-VERIFIER"
	sbSlotAADPrefix        = "GHALA01-SB-SLOT"
	sbSlotTailSize         = 40
	sbSlotPlaintextSize    = SuperblockSlotSize - sbSlotTailSize // 472 bytes
	sbSlotCRCInputSize     = 1 + SuperblockPrefixLen + (sbSlotPlaintextSize - 4)
	sbSlotAADSize          = len(sbSlotAADPrefix) + 1 + SuperblockPrefixLen
	sbKeyVerifierOff       = 72
	sbKeyVerifierLen       = 64
	sbKeyVerifierAADLen    = 72
	sbKeyVerifierCipherLen = 32
	sbKeyVerifierNonceEnd  = 44
	sbReservedImmOff       = 136
	sbPrefixCRCOff         = 252
	sbReservedMutableOff   = 76
)

// SuperblockMeta holds the mutable metadata fields persisted in Page 0 ping-pong slots.
type SuperblockMeta struct {
	MetaSeq                 uint64
	CheckpointLSN           uint64
	WALGeneration           uint64
	TotalPages              uint32
	SchemaRootPageID        ID
	SchemaEpoch             uint64
	FreeListHead            ID
	FreeListTotalPages      uint32
	EncryptedPageWrites     uint64
	DynamicReadCompatFlags  uint64
	DynamicWriteCompatFlags uint64
}

// Superblock represents the immutable prefix and active mutable slot of Page 0.
type Superblock struct {
	RawPrefix            [SuperblockPrefixLen]byte
	FormatMajor          uint16
	ReservedBytesPerPage uint16
	HeaderFlags          uint16
	ReadCompatFlags      uint32
	WriteCompatFlags     uint32
	DBSalt               uint64
	KDFSalt              [32]byte
	CipherSuite          uint32
	KDFParams            uint32
	KeyVerifier          [sbKeyVerifierLen]byte
	ActiveSlot           int
	Meta                 SuperblockMeta
}

func drawNonZeroSalt() (uint64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		if v := binary.LittleEndian.Uint64(b[:]); v != 0 {
			return v, nil
		}
	}
}

// NewSuperblock initializes a fresh Page 0 superblock and optional Cipher.
func NewSuperblock(encryptionKey []byte, reservedBytes uint16) (*Superblock, *Cipher, error) {
	if len(encryptionKey) != 0 && len(encryptionKey) != 32 {
		return nil, nil, ErrInvalidKey
	}
	encrypted := len(encryptionKey) == 32
	if !encrypted {
		if reservedBytes != 0 {
			return nil, nil, ErrInvalidReserve
		}
	} else {
		if reservedBytes == 0 {
			reservedBytes = DefaultEncryptedReserve
		} else if reservedBytes < MinEncryptedReserve || reservedBytes > MaxEncryptedReserve {
			return nil, nil, ErrInvalidReserve
		}
	}

	dbSalt, err := drawNonZeroSalt()
	if err != nil {
		return nil, nil, err
	}

	sb := &Superblock{
		FormatMajor:          FormatMajor,
		ReservedBytesPerPage: reservedBytes,
		DBSalt:               dbSalt,
		ActiveSlot:           0,
		Meta: SuperblockMeta{
			MetaSeq:       1,
			WALGeneration: 1,
			TotalPages:    1,
		},
	}

	var c *Cipher
	if encrypted {
		sb.HeaderFlags = HeaderFlagEncrypted
		sb.ReadCompatFlags = ReadCompatEncrypted
		sb.CipherSuite = CipherSuiteAES256GCM
		if _, err := rand.Read(sb.KDFSalt[:]); err != nil {
			return nil, nil, err
		}
		c, err = DeriveCipher(encryptionKey, sb.KDFSalt, sb.DBSalt)
		if err != nil {
			return nil, nil, err
		}
	}

	copy(sb.RawPrefix[0:8], superblockMagic)
	binary.LittleEndian.PutUint16(sb.RawPrefix[8:10], sb.FormatMajor)
	binary.LittleEndian.PutUint16(sb.RawPrefix[10:12], PageSize)
	binary.LittleEndian.PutUint16(sb.RawPrefix[12:14], sb.ReservedBytesPerPage)
	binary.LittleEndian.PutUint16(sb.RawPrefix[14:16], sb.HeaderFlags)
	binary.LittleEndian.PutUint32(sb.RawPrefix[16:20], sb.ReadCompatFlags)
	binary.LittleEndian.PutUint32(sb.RawPrefix[20:24], sb.WriteCompatFlags)
	binary.LittleEndian.PutUint64(sb.RawPrefix[24:32], sb.DBSalt)
	copy(sb.RawPrefix[32:64], sb.KDFSalt[:])
	binary.LittleEndian.PutUint32(sb.RawPrefix[64:68], sb.CipherSuite)
	binary.LittleEndian.PutUint32(sb.RawPrefix[68:72], sb.KDFParams)

	if encrypted {
		var nonce [aeadNonceSize]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, nil, err
		}
		c.verifierAEAD.Seal(sb.KeyVerifier[:0], nonce[:], []byte(keyVerifierPlain), sb.RawPrefix[:sbKeyVerifierAADLen])
		copy(sb.KeyVerifier[sbKeyVerifierCipherLen:sbKeyVerifierNonceEnd], nonce[:])
		copy(sb.RawPrefix[sbKeyVerifierOff:sbReservedImmOff], sb.KeyVerifier[:])
	}

	prefixCRC := crc32.Checksum(sb.RawPrefix[:sbPrefixCRCOff], castagnoliTable)
	binary.LittleEndian.PutUint32(sb.RawPrefix[sbPrefixCRCOff:SuperblockPrefixLen], prefixCRC)
	return sb, c, nil
}

// Encrypted reports whether encryption at rest is enabled in the superblock header flags.
func (sb *Superblock) Encrypted() bool {
	return sb.HeaderFlags&HeaderFlagEncrypted != 0
}

// UsableSize returns the usable byte count per non-superblock page.
func (sb *Superblock) UsableSize() int {
	return PageSize - int(sb.ReservedBytesPerPage)
}

func validateSuperblockMetaValues(meta SuperblockMeta, encrypted bool) error {
	if meta.MetaSeq == math.MaxUint64 || meta.CheckpointLSN == math.MaxUint64 ||
		meta.WALGeneration == math.MaxUint64 || meta.SchemaEpoch == math.MaxUint64 {
		return ErrCounterExhausted
	}
	if meta.MetaSeq == 0 || meta.WALGeneration == 0 || meta.TotalPages == 0 {
		return ErrCorruptSuperblock
	}
	if meta.SchemaRootPageID != 0 && uint32(meta.SchemaRootPageID) >= meta.TotalPages {
		return ErrCorruptSuperblock
	}
	if meta.FreeListHead != 0 && uint32(meta.FreeListHead) >= meta.TotalPages {
		return ErrCorruptSuperblock
	}
	if (meta.FreeListHead == 0) != (meta.FreeListTotalPages == 0) || meta.FreeListTotalPages >= meta.TotalPages {
		return ErrCorruptSuperblock
	}
	if !encrypted && meta.EncryptedPageWrites != 0 {
		return ErrCorruptSuperblock
	}
	return nil
}

func slotCRC32C(slotIdx int, rawPrefix *[SuperblockPrefixLen]byte, slotBody []byte) uint32 {
	var in [sbSlotCRCInputSize]byte
	in[0] = byte(slotIdx)
	copy(in[1:1+SuperblockPrefixLen], rawPrefix[:])
	copy(in[1+SuperblockPrefixLen:], slotBody)
	return crc32.Checksum(in[:], castagnoliTable)
}

func slotAAD(slotIdx int, rawPrefix *[SuperblockPrefixLen]byte) [sbSlotAADSize]byte {
	var aad [sbSlotAADSize]byte
	copy(aad[:len(sbSlotAADPrefix)], sbSlotAADPrefix)
	aad[len(sbSlotAADPrefix)] = byte(slotIdx)
	copy(aad[len(sbSlotAADPrefix)+1:], rawPrefix[:])
	return aad
}

// EncodeFull encodes the immutable prefix and active slot into dst, updating ActiveSlot and EncryptedPageWrites.
func (sb *Superblock) EncodeFull(dst *Buffer, c *Cipher) error {
	if sb == nil || dst == nil {
		return ErrCorruptSuperblock
	}
	if (c != nil) != sb.Encrypted() {
		return ErrInvalidKey
	}
	var slot [SuperblockSlotSize]byte
	off, err := sb.EncodeSlot(&slot, sb.Meta, c)
	if err != nil {
		return err
	}

	clear(dst[:])
	copy(dst[:SuperblockPrefixLen], sb.RawPrefix[:])
	copy(dst[off:off+SuperblockSlotSize], slot[:])
	sb.ActiveSlot = int((sb.Meta.MetaSeq - 1) % 2)
	if c != nil {
		sb.Meta.EncryptedPageWrites = c.EncryptedWrites()
	} else {
		sb.Meta.EncryptedPageWrites = 0
	}
	return nil
}

// EncodeSlot encodes meta into a 512-byte ping-pong slot without mutating sb.
func (sb *Superblock) EncodeSlot(dst *[SuperblockSlotSize]byte, meta SuperblockMeta, c *Cipher) (int64, error) {
	if sb == nil || dst == nil {
		return 0, ErrCorruptSuperblock
	}
	if (c != nil) != sb.Encrypted() {
		return 0, ErrInvalidKey
	}
	if err := validateSuperblockMetaValues(meta, sb.Encrypted()); err != nil {
		return 0, err
	}
	if c != nil {
		reserved, err := c.reserveWrite()
		if err != nil {
			return 0, err
		}
		meta.EncryptedPageWrites = reserved
	}

	slotIdx := int((meta.MetaSeq - 1) % 2)
	off := int64(SuperblockSlot0Off)
	if slotIdx == 1 {
		off = SuperblockSlot1Off
	}

	clear(dst[:])
	binary.LittleEndian.PutUint64(dst[4:12], meta.MetaSeq)
	binary.LittleEndian.PutUint64(dst[12:20], meta.CheckpointLSN)
	binary.LittleEndian.PutUint64(dst[20:28], meta.WALGeneration)
	binary.LittleEndian.PutUint32(dst[28:32], meta.TotalPages)
	binary.LittleEndian.PutUint32(dst[32:36], uint32(meta.SchemaRootPageID))
	binary.LittleEndian.PutUint64(dst[36:44], meta.SchemaEpoch)
	binary.LittleEndian.PutUint32(dst[44:48], uint32(meta.FreeListHead))
	binary.LittleEndian.PutUint32(dst[48:52], meta.FreeListTotalPages)
	binary.LittleEndian.PutUint64(dst[52:60], meta.EncryptedPageWrites)
	binary.LittleEndian.PutUint64(dst[60:68], meta.DynamicReadCompatFlags)
	binary.LittleEndian.PutUint64(dst[68:76], meta.DynamicWriteCompatFlags)

	crc := slotCRC32C(slotIdx, &sb.RawPrefix, dst[4:sbSlotPlaintextSize])
	binary.LittleEndian.PutUint32(dst[0:4], crc)

	if c != nil {
		var nonce [aeadNonceSize]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return 0, err
		}
		aad := slotAAD(slotIdx, &sb.RawPrefix)
		c.pageAEAD.Seal(dst[:0], nonce[:], dst[:sbSlotPlaintextSize], aad[:])
		copy(dst[sbSlotPlaintextSize+aeadTagSize:sbSlotPlaintextSize+MinEncryptedReserve], nonce[:])
	}
	return off, nil
}

// EncodeWALPage0 encodes a Slot-0-normalized (MetaSeq = 1) Page 0 image for WAL logging without mutating sb.
func (sb *Superblock) EncodeWALPage0(dst *Buffer, meta SuperblockMeta, c *Cipher) error {
	if sb == nil || dst == nil {
		return ErrCorruptSuperblock
	}
	if (c != nil) != sb.Encrypted() {
		return ErrInvalidKey
	}
	meta.MetaSeq = 1
	var slot [SuperblockSlotSize]byte
	off, err := sb.EncodeSlot(&slot, meta, c)
	if err != nil {
		return err
	}

	clear(dst[:])
	copy(dst[:SuperblockPrefixLen], sb.RawPrefix[:])
	copy(dst[off:off+SuperblockSlotSize], slot[:])
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func decodeSlot(
	rawPrefix *[SuperblockPrefixLen]byte,
	writeCompatFlags uint32,
	src []byte,
	slotIdx int,
	c *Cipher,
) (SuperblockMeta, error) {
	if len(src) < SuperblockSlotSize {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}

	var plain [sbSlotPlaintextSize]byte
	if c != nil {
		if !isAllZero(src[sbSlotPlaintextSize+MinEncryptedReserve : SuperblockSlotSize]) {
			return SuperblockMeta{}, ErrCorruptSuperblock
		}
		var sealed [sbSlotPlaintextSize + aeadTagSize]byte
		copy(sealed[:], src[:sbSlotPlaintextSize+aeadTagSize])
		var nonce [aeadNonceSize]byte
		copy(nonce[:], src[sbSlotPlaintextSize+aeadTagSize:sbSlotPlaintextSize+MinEncryptedReserve])
		aad := slotAAD(slotIdx, rawPrefix)
		if _, err := c.pageAEAD.Open(plain[:0], nonce[:], sealed[:], aad[:]); err != nil {
			return SuperblockMeta{}, ErrCorruptSuperblock
		}
	} else {
		if !isAllZero(src[sbSlotPlaintextSize:SuperblockSlotSize]) {
			return SuperblockMeta{}, ErrCorruptSuperblock
		}
		copy(plain[:], src[:sbSlotPlaintextSize])
	}

	gotCRC := binary.LittleEndian.Uint32(plain[0:4])
	wantCRC := slotCRC32C(slotIdx, rawPrefix, plain[4:sbSlotPlaintextSize])
	if gotCRC != wantCRC {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}

	meta := SuperblockMeta{
		MetaSeq:                 binary.LittleEndian.Uint64(plain[4:12]),
		CheckpointLSN:           binary.LittleEndian.Uint64(plain[12:20]),
		WALGeneration:           binary.LittleEndian.Uint64(plain[20:28]),
		TotalPages:              binary.LittleEndian.Uint32(plain[28:32]),
		SchemaRootPageID:        ID(binary.LittleEndian.Uint32(plain[32:36])),
		SchemaEpoch:             binary.LittleEndian.Uint64(plain[36:44]),
		FreeListHead:            ID(binary.LittleEndian.Uint32(plain[44:48])),
		FreeListTotalPages:      binary.LittleEndian.Uint32(plain[48:52]),
		EncryptedPageWrites:     binary.LittleEndian.Uint64(plain[52:60]),
		DynamicReadCompatFlags:  binary.LittleEndian.Uint64(plain[60:68]),
		DynamicWriteCompatFlags: binary.LittleEndian.Uint64(plain[68:76]),
	}

	if writeCompatFlags == 0 && meta.DynamicWriteCompatFlags == 0 && meta.DynamicReadCompatFlags == 0 &&
		!isAllZero(plain[sbReservedMutableOff:sbSlotPlaintextSize]) {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if meta.MetaSeq == math.MaxUint64 || meta.CheckpointLSN == math.MaxUint64 ||
		meta.WALGeneration == math.MaxUint64 || meta.SchemaEpoch == math.MaxUint64 {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if err := validateSuperblockMetaValues(meta, c != nil); err != nil {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if int((meta.MetaSeq-1)%2) != slotIdx {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if c != nil && (meta.EncryptedPageWrites == 0 || meta.EncryptedPageWrites > MaxEncryptedPageWrites) {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	return meta, nil
}

func decodeWALPage0(
	src *Buffer,
	rawPrefix *[SuperblockPrefixLen]byte,
	writeCompatFlags uint32,
	c *Cipher,
) (SuperblockMeta, error) {
	if src == nil || !bytes.Equal(src[:SuperblockPrefixLen], rawPrefix[:]) {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	slotSlice := src[SuperblockSlot0Off : SuperblockSlot0Off+SuperblockSlotSize]
	meta, err := decodeSlot(rawPrefix, writeCompatFlags, slotSlice, 0, c)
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

// DecodeWALPage0 verifies RawPrefix and decodes a Slot-0-normalized WAL Page 0 image.
func (sb *Superblock) DecodeWALPage0(src *Buffer, c *Cipher) (SuperblockMeta, error) {
	if sb == nil || src == nil {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if (c != nil) != sb.Encrypted() {
		return SuperblockMeta{}, ErrInvalidKey
	}
	return decodeWALPage0(src, &sb.RawPrefix, sb.WriteCompatFlags, c)
}

func decodeSuperblockCore(
	src *Buffer,
	encryptionKey []byte,
	readOnly bool,
	allowKeyless bool,
) (rep SuperblockInspect, kdfSalt [32]byte, keyVerifier [sbKeyVerifierLen]byte, c *Cipher, err error) {
	rep = SuperblockInspect{ActiveSlot: -1}
	if src == nil {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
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
		return rep, kdfSalt, keyVerifier, nil, ErrInvalidMagic
	}
	if !rep.PrefixCRCValid {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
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
		(!readOnly && rep.WriteCompatFlags != 0) ||
		rep.CipherSuite > CipherSuiteAES256GCM ||
		rep.KDFParams != 0 {
		rep.Error = ErrUnsupportedFormat.Error()
		return rep, kdfSalt, keyVerifier, nil, ErrUnsupportedFormat
	}

	compatEnc := rep.ReadCompatFlags&ReadCompatEncrypted != 0
	if rep.Encrypted != compatEnc || rep.Encrypted != (rep.CipherSuite == CipherSuiteAES256GCM) || rep.DBSalt == 0 {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
	}
	if !rep.Encrypted {
		if rep.ReservedBytesPerPage != 0 ||
			!isAllZero(src[32:64]) ||
			!isAllZero(src[sbKeyVerifierOff:sbReservedImmOff]) {
			rep.Error = ErrCorruptSuperblock.Error()
			return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
		}
	} else {
		if rep.ReservedBytesPerPage < MinEncryptedReserve ||
			rep.ReservedBytesPerPage > MaxEncryptedReserve ||
			!isAllZero(src[sbKeyVerifierOff+sbKeyVerifierNonceEnd:sbReservedImmOff]) {
			rep.Error = ErrCorruptSuperblock.Error()
			return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
		}
	}
	if rep.WriteCompatFlags == 0 && !isAllZero(src[sbReservedImmOff:sbPrefixCRCOff]) {
		rep.Error = ErrCorruptSuperblock.Error()
		return rep, kdfSalt, keyVerifier, nil, ErrCorruptSuperblock
	}

	copy(kdfSalt[:], src[32:64])
	copy(keyVerifier[:], src[sbKeyVerifierOff:sbReservedImmOff])

	if !rep.Encrypted {
		if len(encryptionKey) > 0 {
			rep.Error = ErrInvalidKey.Error()
			return rep, kdfSalt, keyVerifier, nil, ErrInvalidKey
		}
	} else {
		if len(encryptionKey) == 0 && allowKeyless {
			return rep, kdfSalt, keyVerifier, nil, nil
		}
		if len(encryptionKey) != 32 {
			rep.Error = ErrInvalidKey.Error()
			return rep, kdfSalt, keyVerifier, nil, ErrInvalidKey
		}
		c, err = DeriveCipher(encryptionKey, kdfSalt, rep.DBSalt)
		if err != nil {
			rep.Error = ErrInvalidKey.Error()
			return rep, kdfSalt, keyVerifier, nil, ErrInvalidKey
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
			return rep, kdfSalt, keyVerifier, nil, ErrInvalidKey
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
		return rep, kdfSalt, keyVerifier, c, ErrCorruptSuperblock
	}
	activeCopy := *rep.Slots[rep.ActiveSlot].Meta
	rep.ActiveMeta = &activeCopy
	if rep.ActiveMeta.DynamicReadCompatFlags != 0 || (!readOnly && rep.ActiveMeta.DynamicWriteCompatFlags != 0) {
		rep.Error = ErrUnsupportedFormat.Error()
		return rep, kdfSalt, keyVerifier, c, ErrUnsupportedFormat
	}
	if c != nil {
		c.AdvanceWrites(rep.ActiveMeta.EncryptedPageWrites)
	}
	return rep, kdfSalt, keyVerifier, c, nil
}

// DecodeSuperblock validates and decodes a Page 0 superblock and optional Cipher from src.
func DecodeSuperblock(src *Buffer, encryptionKey []byte, readOnly bool) (*Superblock, *Cipher, error) {
	rep, kdfSalt, keyVerifier, c, err := decodeSuperblockCore(src, encryptionKey, readOnly, false)
	if err != nil {
		return nil, nil, err
	}
	return &Superblock{
		FormatMajor:          rep.FormatMajor,
		ReservedBytesPerPage: rep.ReservedBytesPerPage,
		HeaderFlags:          rep.HeaderFlags,
		ReadCompatFlags:      rep.ReadCompatFlags,
		WriteCompatFlags:     rep.WriteCompatFlags,
		DBSalt:               rep.DBSalt,
		KDFSalt:              kdfSalt,
		CipherSuite:          rep.CipherSuite,
		KDFParams:            rep.KDFParams,
		KeyVerifier:          keyVerifier,
		ActiveSlot:           rep.ActiveSlot,
		Meta:                 *rep.ActiveMeta,
		RawPrefix:            rep.RawPrefix,
	}, c, nil
}
