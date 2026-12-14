// Package page implements pure, zero-I/O Format v1 binary codecs, page envelopes,
// superblock layouts, freelist trunk helpers, WAL wire codecs, and AES-256-GCM encryption.
package page

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"sync/atomic"
)

// ID identifies a database page in [0, MaxPageID], or ControlPageID in WAL control frames.
type ID uint32

// Buffer holds one fixed-size 8,192-byte Format v1 page image.
type Buffer = [PageSize]byte

// Format v1 geometry, slot offset, and cryptographic limit constants.
const (
	PageSize                = 8192
	SuperblockPageID ID     = 0
	MaxPageID        ID     = 0xFFFFFFFE
	ControlPageID    ID     = 0xFFFFFFFF
	MaxTotalPages    uint32 = 0xFFFFFFFF

	EnvelopeSize            = 32
	TypeHeaderSize          = 16
	SuperblockPrefixLen     = 256
	SuperblockSlotSize      = 512
	SuperblockSlot0Off      = 512
	SuperblockSlot1Off      = 4096
	MinEncryptedReserve     = 28
	DefaultEncryptedReserve = 40
	MaxEncryptedReserve     = 256
	MaxEncryptedPageWrites  = uint64(1) << 32

	CipherSuiteNone      uint32 = 0
	CipherSuiteAES256GCM uint32 = 1

	WALHeaderSize      = 8192
	WALHeaderSlotSize  = 48
	WALHeaderSlot0Off  = 0
	WALHeaderSlot1Off  = 4096
	WALFrameHeaderSize = 48

	aeadTagSize   = 16
	aeadNonceSize = 12
)

// Kind identifies the logical page type stored in a 32-byte page envelope.
type Kind uint8

const (
	KindInvalid       Kind = 0
	KindTableLeaf     Kind = 1
	KindTableInterior Kind = 2
	KindIndexLeaf     Kind = 3
	KindIndexInterior Kind = 4
	KindOverflow      Kind = 5
	KindFreeListTrunk Kind = 6
	KindFTSSegment    Kind = 7
	KindFTSManifest   Kind = 8
	KindSuperblock    Kind = 0xFF
)

// ValidEnvelopeKind reports whether k is a valid non-superblock page envelope kind.
func (k Kind) ValidEnvelopeKind() bool {
	return KindTableLeaf <= k && k <= KindFTSManifest
}

// Header, compatibility, and WAL header bit flags.
const (
	HeaderFlagEncrypted uint16 = 1 << 0
	ReadCompatEncrypted uint32 = 1 << 0
	WALFlagEncrypted    uint32 = 1 << 0
)

// Sentinel errors returned by page, superblock, cipher, freelist, and WAL wire codecs.
var (
	ErrInvalidMagic        = errors.New("page: invalid file magic")
	ErrUnsupportedFormat   = errors.New("page: unsupported format version or compatibility flags")
	ErrCorruptSuperblock   = errors.New("page: corrupt page 0 superblock")
	ErrCorruptPage         = errors.New("page: corrupt page or authentication tag")
	ErrInvalidPageID       = errors.New("page: invalid page ID")
	ErrInvalidPageKind     = errors.New("page: invalid page kind")
	ErrInvalidKey          = errors.New("page: invalid or missing encryption key")
	ErrInvalidReserve      = errors.New("page: invalid reserved bytes per page")
	ErrKeyRotationRequired = errors.New("page: encrypted page write budget exhausted; vacuum required")
	ErrCorruptWAL          = errors.New("page: corrupt write-ahead log")
	ErrUnsupportedWAL      = errors.New("page: unsupported WAL format version or flags")
	ErrCounterExhausted    = errors.New("page: monotonic 64-bit counter exhausted")
)

var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

// Cipher holds HKDF-derived AES-256-GCM AEAD ciphers and enforces the 2^32 write nonce budget.
type Cipher struct {
	verifierAEAD cipher.AEAD
	pageAEAD     cipher.AEAD
	writes       atomic.Uint64
}

// DeriveCipher derives domain-separated verifier and page AES-256-GCM AEADs from a 32-byte master key.
func DeriveCipher(masterKey []byte, kdfSalt [32]byte, dbSalt uint64) (*Cipher, error) {
	if len(masterKey) != 32 {
		return nil, ErrInvalidKey
	}

	var hkdfSalt [40]byte
	copy(hkdfSalt[:32], kdfSalt[:])
	binary.LittleEndian.PutUint64(hkdfSalt[32:40], dbSalt)

	prk, err := hkdf.Extract(sha256.New, masterKey, hkdfSalt[:])
	if err != nil {
		return nil, err
	}
	defer clear(prk)

	verifierKey, err := hkdf.Expand(sha256.New, prk, "ghala-v1-key-verifier", 32)
	if err != nil {
		return nil, err
	}
	defer clear(verifierKey)

	pageKey, err := hkdf.Expand(sha256.New, prk, "ghala-v1-page-aead", 32)
	if err != nil {
		return nil, err
	}
	defer clear(pageKey)

	vBlock, err := aes.NewCipher(verifierKey)
	if err != nil {
		return nil, err
	}
	vAEAD, err := cipher.NewGCM(vBlock)
	if err != nil {
		return nil, err
	}

	pBlock, err := aes.NewCipher(pageKey)
	if err != nil {
		return nil, err
	}
	pAEAD, err := cipher.NewGCM(pBlock)
	if err != nil {
		return nil, err
	}

	return &Cipher{
		verifierAEAD: vAEAD,
		pageAEAD:     pAEAD,
	}, nil
}

// EncryptedWrites returns the current number of AEAD seals recorded against this Cipher.
func (c *Cipher) EncryptedWrites() uint64 {
	if c == nil {
		return 0
	}
	return c.writes.Load()
}

// AdvanceWrites atomically advances the write counter to at least minWrites, clamped to MaxEncryptedPageWrites.
func (c *Cipher) AdvanceWrites(minWrites uint64) {
	if c == nil {
		return
	}
	if minWrites > MaxEncryptedPageWrites {
		minWrites = MaxEncryptedPageWrites
	}
	for {
		cur := c.writes.Load()
		if cur >= minWrites {
			return
		}
		if c.writes.CompareAndSwap(cur, minWrites) {
			return
		}
	}
}

func (c *Cipher) reserveWrite() (uint64, error) {
	for {
		cur := c.writes.Load()
		if cur >= MaxEncryptedPageWrites {
			return 0, ErrKeyRotationRequired
		}
		next := cur + 1
		if c.writes.CompareAndSwap(cur, next) {
			return next, nil
		}
	}
}

// UsableSize returns the usable byte capacity for a page given reserve and encryption settings.
func UsableSize(reservedBytes uint16, encrypted bool) (int, error) {
	if !encrypted {
		if reservedBytes != 0 {
			return 0, ErrInvalidReserve
		}
		return PageSize, nil
	}
	if reservedBytes < MinEncryptedReserve || reservedBytes > MaxEncryptedReserve {
		return 0, ErrInvalidReserve
	}
	return PageSize - int(reservedBytes), nil
}

// ValidUsableSize reports whether usableSize matches PageSize or a valid encrypted usable size.
func ValidUsableSize(usableSize int) bool {
	return usableSize == PageSize ||
		(PageSize-MaxEncryptedReserve <= usableSize && usableSize <= PageSize-MinEncryptedReserve)
}

// InitEnvelope zeroes buf and initializes its 32-byte envelope Kind and Flags fields.
func InitEnvelope(buf *Buffer, usableSize int, kind Kind, flags uint8) error {
	if buf == nil {
		return ErrCorruptPage
	}
	if !ValidUsableSize(usableSize) {
		return ErrInvalidReserve
	}
	if !kind.ValidEnvelopeKind() {
		return ErrInvalidPageKind
	}
	clear(buf[:])
	buf[0] = byte(kind)
	buf[1] = flags
	return nil
}

func validatePageArgs(id ID, dbSalt uint64, usableSize int, c *Cipher) error {
	if id == SuperblockPageID || id > MaxPageID {
		return ErrInvalidPageID
	}
	if dbSalt == 0 {
		return ErrCorruptPage
	}
	if c == nil {
		if usableSize != PageSize {
			return ErrInvalidReserve
		}
		return nil
	}
	if usableSize < PageSize-MaxEncryptedReserve || usableSize > PageSize-MinEncryptedReserve {
		return ErrInvalidReserve
	}
	return nil
}

func pageCRC32C(id ID, dbSalt uint64, usable []byte) uint32 {
	var prefix [16]byte
	binary.LittleEndian.PutUint32(prefix[0:4], uint32(id))
	binary.LittleEndian.PutUint64(prefix[4:12], dbSalt)
	copy(prefix[12:16], usable[0:4])
	crc := crc32.Update(0, castagnoliTable, prefix[:])
	return crc32.Update(crc, castagnoliTable, usable[8:])
}

func pageAAD(id ID, dbSalt uint64, hdr [4]byte) [16]byte {
	var aad [16]byte
	binary.LittleEndian.PutUint32(aad[0:4], uint32(id))
	binary.LittleEndian.PutUint64(aad[4:12], dbSalt)
	copy(aad[12:16], hdr[:])
	return aad
}

// SealPage computes the page CRC32C and optionally seals the page in place or into dst.
func SealPage(dst, src *Buffer, id ID, dbSalt uint64, usableSize int, c *Cipher) error {
	if dst == nil || src == nil {
		return ErrCorruptPage
	}
	if err := validatePageArgs(id, dbSalt, usableSize, c); err != nil {
		return err
	}
	if !Kind(src[0]).ValidEnvelopeKind() {
		return ErrInvalidPageKind
	}
	if binary.LittleEndian.Uint16(src[2:4]) != 0 {
		return ErrCorruptPage
	}

	if c != nil {
		if _, err := c.reserveWrite(); err != nil {
			return err
		}
	}

	if dst != src {
		copy(dst[:usableSize], src[:usableSize])
	}
	crc := pageCRC32C(id, dbSalt, dst[:usableSize])
	binary.LittleEndian.PutUint32(dst[4:8], crc)
	clear(dst[usableSize:])

	if c != nil {
		var nonce [aeadNonceSize]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		var hdr [4]byte
		copy(hdr[:], dst[0:4])
		aad := pageAAD(id, dbSalt, hdr)
		c.pageAEAD.Seal(dst[4:4], nonce[:], dst[4:usableSize], aad[:])
		copy(dst[usableSize+aeadTagSize:usableSize+MinEncryptedReserve], nonce[:])
	}
	return nil
}

// OpenPage decrypts (when cipher is non-nil) and verifies the CRC32C of a non-superblock page.
func OpenPage(dst, src *Buffer, id ID, dbSalt uint64, usableSize int, c *Cipher) error {
	if dst == nil || src == nil {
		return ErrCorruptPage
	}
	if err := validatePageArgs(id, dbSalt, usableSize, c); err != nil {
		return err
	}
	if !Kind(src[0]).ValidEnvelopeKind() {
		return ErrInvalidPageKind
	}
	if binary.LittleEndian.Uint16(src[2:4]) != 0 {
		*dst = Buffer{}
		return ErrCorruptPage
	}

	if c != nil {
		var hdr [4]byte
		copy(hdr[:], src[0:4])
		var nonce [aeadNonceSize]byte
		copy(nonce[:], src[usableSize+aeadTagSize:usableSize+MinEncryptedReserve])
		aad := pageAAD(id, dbSalt, hdr)

		if _, err := c.pageAEAD.Open(dst[4:4], nonce[:], src[4:usableSize+aeadTagSize], aad[:]); err != nil {
			*dst = Buffer{}
			return ErrCorruptPage
		}
		copy(dst[0:4], hdr[:])
		clear(dst[usableSize:])
	} else if dst != src {
		*dst = *src
	}

	gotCRC := binary.LittleEndian.Uint32(dst[4:8])
	wantCRC := pageCRC32C(id, dbSalt, dst[:usableSize])
	if gotCRC != wantCRC {
		*dst = Buffer{}
		return ErrCorruptPage
	}
	return nil
}

// ChainHeader describes the 16-byte TypeHeader common to Format v1 page chains
// (KindOverflow, KindFTSSegment, and KindFTSManifest).
type ChainHeader struct {
	NextPageID ID
	ChunkBytes uint16
	ChainSeq   uint32
}

// ReadChainHeader validates and decodes a chain TypeHeader, enforcing zero
// flags, zero reserved bytes, and 1 <= ChunkBytes <= maxChunk.
func ReadChainHeader(flags uint8, th []byte, maxChunk int) (ChainHeader, error) {
	if flags != 0 || len(th) != TypeHeaderSize {
		return ChainHeader{}, ErrCorruptPage
	}
	nextID := ID(binary.LittleEndian.Uint32(th[0:4]))
	chunkBytes := binary.LittleEndian.Uint16(th[4:6])
	reserved1 := binary.LittleEndian.Uint16(th[6:8])
	chainSeq := binary.LittleEndian.Uint32(th[8:12])
	reserved2 := binary.LittleEndian.Uint32(th[12:16])
	if reserved1 != 0 || reserved2 != 0 || chunkBytes < 1 || int(chunkBytes) > maxChunk {
		return ChainHeader{}, ErrCorruptPage
	}
	return ChainHeader{
		NextPageID: nextID,
		ChunkBytes: chunkBytes,
		ChainSeq:   chainSeq,
	}, nil
}

// WriteChainHeader encodes a chain TypeHeader with zeroed reserved bytes.
func WriteChainHeader(th []byte, hdr ChainHeader) {
	binary.LittleEndian.PutUint32(th[0:4], uint32(hdr.NextPageID))
	binary.LittleEndian.PutUint16(th[4:6], hdr.ChunkBytes)
	binary.LittleEndian.PutUint16(th[6:8], 0)
	binary.LittleEndian.PutUint32(th[8:12], hdr.ChainSeq)
	binary.LittleEndian.PutUint32(th[12:16], 0)
}
