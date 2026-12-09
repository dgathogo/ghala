package page

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"hash/crc32"
	"math"
)

// FormatMajor is the Format v1 major version number stored in Page 0.
const FormatMajor uint16 = 1

const (
	superblockMagic        = "GHALA01\x00"
	keyVerifierPlain       = "GHALA01-VERIFIER"
	sbSlotAADPrefix        = "GHALA01-SB-SLOT"
	sbSlotPlaintextSize    = SuperblockSlotSize - MinEncryptedReserve // 484 bytes
	sbSlotCRCInputSize     = 1 + SuperblockPrefixLen + (sbSlotPlaintextSize - 4)
	sbSlotAADSize          = len(sbSlotAADPrefix) + 1 + SuperblockPrefixLen
	sbKeyVerifierAADLen    = 64
	sbKeyVerifierCipherLen = 32
)

// SuperblockMeta holds the mutable metadata fields persisted in Page 0 ping-pong slots.
type SuperblockMeta struct {
	MetaSeq             uint64
	CheckpointLSN       uint64
	WALGeneration       uint64
	TotalPages          uint32
	SchemaRootPageID    ID
	SchemaEpoch         uint64
	FreeListHead        ID
	FreeListTotalPages  uint32
	EncryptedPageWrites uint64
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
	KeyVerifier          [44]byte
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
			reservedBytes = MinEncryptedReserve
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

	if encrypted {
		var nonce [aeadNonceSize]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, nil, err
		}
		c.verifierAEAD.Seal(sb.KeyVerifier[:0], nonce[:], []byte(keyVerifierPlain), sb.RawPrefix[:sbKeyVerifierAADLen])
		copy(sb.KeyVerifier[sbKeyVerifierCipherLen:44], nonce[:])
		copy(sb.RawPrefix[64:108], sb.KeyVerifier[:])
	}

	prefixCRC := crc32.Checksum(sb.RawPrefix[:124], castagnoliTable)
	binary.LittleEndian.PutUint32(sb.RawPrefix[124:128], prefixCRC)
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

	crc := slotCRC32C(slotIdx, &sb.RawPrefix, dst[4:sbSlotPlaintextSize])
	binary.LittleEndian.PutUint32(dst[0:4], crc)

	if c != nil {
		var nonce [aeadNonceSize]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return 0, err
		}
		aad := slotAAD(slotIdx, &sb.RawPrefix)
		c.pageAEAD.Seal(dst[:0], nonce[:], dst[:sbSlotPlaintextSize], aad[:])
		copy(dst[sbSlotPlaintextSize+aeadTagSize:SuperblockSlotSize], nonce[:])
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

func decodeSlot(rawPrefix *[SuperblockPrefixLen]byte, src []byte, slotIdx int, c *Cipher) (SuperblockMeta, error) {
	if len(src) < SuperblockSlotSize {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}

	var plain [sbSlotPlaintextSize]byte
	if c != nil {
		var sealed [sbSlotPlaintextSize + aeadTagSize]byte
		copy(sealed[:], src[:sbSlotPlaintextSize+aeadTagSize])
		var nonce [aeadNonceSize]byte
		copy(nonce[:], src[sbSlotPlaintextSize+aeadTagSize:SuperblockSlotSize])
		aad := slotAAD(slotIdx, rawPrefix)
		if _, err := c.pageAEAD.Open(plain[:0], nonce[:], sealed[:], aad[:]); err != nil {
			return SuperblockMeta{}, ErrCorruptSuperblock
		}
	} else {
		var zeroTail [MinEncryptedReserve]byte
		if !bytes.Equal(src[sbSlotPlaintextSize:SuperblockSlotSize], zeroTail[:]) {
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
		MetaSeq:             binary.LittleEndian.Uint64(plain[4:12]),
		CheckpointLSN:       binary.LittleEndian.Uint64(plain[12:20]),
		WALGeneration:       binary.LittleEndian.Uint64(plain[20:28]),
		TotalPages:          binary.LittleEndian.Uint32(plain[28:32]),
		SchemaRootPageID:    ID(binary.LittleEndian.Uint32(plain[32:36])),
		SchemaEpoch:         binary.LittleEndian.Uint64(plain[36:44]),
		FreeListHead:        ID(binary.LittleEndian.Uint32(plain[44:48])),
		FreeListTotalPages:  binary.LittleEndian.Uint32(plain[48:52]),
		EncryptedPageWrites: binary.LittleEndian.Uint64(plain[52:60]),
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

// DecodeWALPage0 verifies RawPrefix and decodes a Slot-0-normalized WAL Page 0 image.
func (sb *Superblock) DecodeWALPage0(src *Buffer, c *Cipher) (SuperblockMeta, error) {
	if sb == nil || src == nil {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	if (c != nil) != sb.Encrypted() {
		return SuperblockMeta{}, ErrInvalidKey
	}
	if !bytes.Equal(src[:SuperblockPrefixLen], sb.RawPrefix[:]) {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	meta, err := decodeSlot(&sb.RawPrefix, src[SuperblockSlot0Off:SuperblockSlot0Off+SuperblockSlotSize], 0, c)
	if err != nil {
		return SuperblockMeta{}, err
	}
	if meta.MetaSeq != 1 {
		return SuperblockMeta{}, ErrCorruptSuperblock
	}
	return meta, nil
}

// DecodeSuperblock validates and decodes a Page 0 superblock and optional Cipher from src.
func DecodeSuperblock(src *Buffer, encryptionKey []byte, readOnly bool) (*Superblock, *Cipher, error) {
	if src == nil {
		return nil, nil, ErrCorruptSuperblock
	}

	// 1. Magic check before PrefixCRC32C.
	if string(src[0:8]) != superblockMagic {
		return nil, nil, ErrInvalidMagic
	}

	// 2. PrefixCRC32C check.
	gotPrefixCRC := binary.LittleEndian.Uint32(src[124:128])
	wantPrefixCRC := crc32.Checksum(src[:124], castagnoliTable)
	if gotPrefixCRC != wantPrefixCRC {
		return nil, nil, ErrCorruptSuperblock
	}

	// 3. Format version, page size, and compatibility bitmasks.
	formatMajor := binary.LittleEndian.Uint16(src[8:10])
	pageSize := binary.LittleEndian.Uint16(src[10:12])
	reservedBytes := binary.LittleEndian.Uint16(src[12:14])
	headerFlags := binary.LittleEndian.Uint16(src[14:16])
	readCompatFlags := binary.LittleEndian.Uint32(src[16:20])
	writeCompatFlags := binary.LittleEndian.Uint32(src[20:24])

	if formatMajor != FormatMajor || pageSize != PageSize ||
		headerFlags&^HeaderFlagEncrypted != 0 ||
		readCompatFlags&^ReadCompatEncrypted != 0 ||
		(!readOnly && writeCompatFlags != 0) {
		return nil, nil, ErrUnsupportedFormat
	}

	// 4. Symmetry, DBSalt != 0, reserved bounds, and plaintext salt/verifier zeroes.
	hdrEnc := headerFlags&HeaderFlagEncrypted != 0
	compatEnc := readCompatFlags&ReadCompatEncrypted != 0
	dbSalt := binary.LittleEndian.Uint64(src[24:32])
	if hdrEnc != compatEnc || dbSalt == 0 {
		return nil, nil, ErrCorruptSuperblock
	}
	if !hdrEnc {
		if reservedBytes != 0 {
			return nil, nil, ErrCorruptSuperblock
		}
		var zeroSalt [32]byte
		var zeroVerifier [44]byte
		if !bytes.Equal(src[32:64], zeroSalt[:]) || !bytes.Equal(src[64:108], zeroVerifier[:]) {
			return nil, nil, ErrCorruptSuperblock
		}
	} else if reservedBytes < MinEncryptedReserve || reservedBytes > MaxEncryptedReserve {
		return nil, nil, ErrCorruptSuperblock
	}

	// 5. Key validation and immutable-AAD KeyVerifier check.
	var kdfSalt [32]byte
	copy(kdfSalt[:], src[32:64])
	var keyVerifier [44]byte
	copy(keyVerifier[:], src[64:108])

	var c *Cipher
	if !hdrEnc {
		if len(encryptionKey) > 0 {
			return nil, nil, ErrInvalidKey
		}
	} else {
		if len(encryptionKey) != 32 {
			return nil, nil, ErrInvalidKey
		}
		var err error
		c, err = DeriveCipher(encryptionKey, kdfSalt, dbSalt)
		if err != nil {
			return nil, nil, ErrInvalidKey
		}
		var plainVerifier [16]byte
		out, err := c.verifierAEAD.Open(
			plainVerifier[:0],
			keyVerifier[sbKeyVerifierCipherLen:44],
			keyVerifier[:sbKeyVerifierCipherLen],
			src[:sbKeyVerifierAADLen],
		)
		if err != nil || string(out) != keyVerifierPlain {
			return nil, nil, ErrInvalidKey
		}
	}

	// 6. Preserve RawPrefix verbatim and select the valid slot with higher MetaSeq.
	sb := &Superblock{
		FormatMajor:          formatMajor,
		ReservedBytesPerPage: reservedBytes,
		HeaderFlags:          headerFlags,
		ReadCompatFlags:      readCompatFlags,
		WriteCompatFlags:     writeCompatFlags,
		DBSalt:               dbSalt,
		KDFSalt:              kdfSalt,
		KeyVerifier:          keyVerifier,
	}
	copy(sb.RawPrefix[:], src[:SuperblockPrefixLen])

	slot0Meta, err0 := decodeSlot(&sb.RawPrefix, src[SuperblockSlot0Off:SuperblockSlot0Off+SuperblockSlotSize], 0, c)
	slot1Meta, err1 := decodeSlot(&sb.RawPrefix, src[SuperblockSlot1Off:SuperblockSlot1Off+SuperblockSlotSize], 1, c)

	switch {
	case err0 == nil && err1 == nil:
		if slot1Meta.MetaSeq > slot0Meta.MetaSeq {
			sb.ActiveSlot = 1
			sb.Meta = slot1Meta
		} else {
			sb.ActiveSlot = 0
			sb.Meta = slot0Meta
		}
	case err0 == nil:
		sb.ActiveSlot = 0
		sb.Meta = slot0Meta
	case err1 == nil:
		sb.ActiveSlot = 1
		sb.Meta = slot1Meta
	default:
		return nil, nil, ErrCorruptSuperblock
	}

	if c != nil {
		c.AdvanceWrites(sb.Meta.EncryptedPageWrites)
	}
	return sb, c, nil
}
