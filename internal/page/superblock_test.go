package page

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"testing"
)

func TestNewSuperblockDefaultsAndValidation(t *testing.T) {
	if _, _, err := NewSuperblock([]byte("bad"), 0); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("bad key err = %v, want ErrInvalidKey", err)
	}
	if _, _, err := NewSuperblock(nil, MinEncryptedReserve); !errors.Is(err, ErrInvalidReserve) {
		t.Fatalf("plaintext non-zero reserve err = %v, want ErrInvalidReserve", err)
	}

	// Encrypted with reservedBytes=0 must default to MinEncryptedReserve (28).
	sb, c, err := NewSuperblock(testKey(0x10), 0)
	if err != nil {
		t.Fatalf("NewSuperblock encrypted default: %v", err)
	}
	if !sb.Encrypted() || sb.ReservedBytesPerPage != MinEncryptedReserve ||
		sb.UsableSize() != PageSize-MinEncryptedReserve {
		t.Fatalf("unexpected encrypted superblock defaults: encrypted=%v reserve=%d usable=%d",
			sb.Encrypted(), sb.ReservedBytesPerPage, sb.UsableSize())
	}
	if c == nil || sb.DBSalt == 0 {
		t.Fatalf("expected non-nil cipher and non-zero DBSalt")
	}

	for _, badRes := range []uint16{MinEncryptedReserve - 1, MaxEncryptedReserve + 1} {
		if _, _, err := NewSuperblock(testKey(0x10), badRes); !errors.Is(err, ErrInvalidReserve) {
			t.Fatalf("bad encrypted reserve %d err = %v, want ErrInvalidReserve", badRes, err)
		}
	}
}

func TestSuperblockEncodeDecodeAndPingPong(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     []byte
		reserve uint16
	}{
		{"plaintext", nil, 0},
		{"enc_28", testKey(0x01), 0},
		{"enc_64", testKey(0x02), 64},
		{"enc_256", testKey(0x03), 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb, c, err := NewSuperblock(tc.key, tc.reserve)
			if err != nil {
				t.Fatalf("NewSuperblock: %v", err)
			}
			// Preserve non-zero ReservedImmutable verbatim across RawPrefix.
			sb.RawPrefix[108] = 0xAB
			binary.LittleEndian.PutUint32(sb.RawPrefix[124:128], crc32.Checksum(sb.RawPrefix[:124], castagnoliTable))

			var page0 Buffer
			for i := range page0 {
				page0[i] = 0xDD
			}
			if err := sb.EncodeFull(&page0, c); err != nil {
				t.Fatalf("EncodeFull: %v", err)
			}
			if sb.Encrypted() {
				if sb.Meta.EncryptedPageWrites != 1 || c.EncryptedWrites() != 1 {
					t.Fatalf("EncryptedPageWrites = %d/%d, want 1", sb.Meta.EncryptedPageWrites, c.EncryptedWrites())
				}
			} else if sb.Meta.EncryptedPageWrites != 0 {
				t.Fatalf("plaintext EncryptedPageWrites = %d, want 0", sb.Meta.EncryptedPageWrites)
			}

			// Corrupt unused padding regions; DecodeSuperblock must ignore them.
			page0[200] = 0xFF
			page0[2048] = 0xEE
			page0[5000] = 0x77

			decoded, c2, err := DecodeSuperblock(&page0, tc.key, false)
			if err != nil {
				t.Fatalf("DecodeSuperblock: %v", err)
			}
			if decoded.RawPrefix[108] != 0xAB {
				t.Fatalf("RawPrefix ReservedImmutable not preserved: %x", decoded.RawPrefix[108])
			}
			if decoded.ActiveSlot != 0 || decoded.Meta != sb.Meta {
				t.Fatalf("decoded mismatch: slot=%d meta=%+v want=%+v", decoded.ActiveSlot, decoded.Meta, sb.Meta)
			}

			// Write Slot 1 via EncodeSlot without mutating decoded.
			metaBefore := decoded.Meta
			slotBefore := decoded.ActiveSlot
			nextMeta := decoded.Meta
			nextMeta.MetaSeq = 2
			nextMeta.CheckpointLSN = 55
			nextMeta.TotalPages = 10
			nextMeta.SchemaRootPageID = 3
			nextMeta.SchemaEpoch = 4
			nextMeta.FreeListHead = 7
			nextMeta.FreeListTotalPages = 2

			var slot1 [SuperblockSlotSize]byte
			off, err := decoded.EncodeSlot(&slot1, nextMeta, c2)
			if err != nil {
				t.Fatalf("EncodeSlot(2): %v", err)
			}
			if off != SuperblockSlot1Off {
				t.Fatalf("EncodeSlot(2) offset = %d, want %d", off, SuperblockSlot1Off)
			}
			if decoded.Meta != metaBefore || decoded.ActiveSlot != slotBefore {
				t.Fatalf("EncodeSlot mutated Superblock")
			}
			copy(page0[off:off+SuperblockSlotSize], slot1[:])

			// Both slots valid: higher MetaSeq (Slot 1) must win.
			decoded2, _, err := DecodeSuperblock(&page0, tc.key, false)
			if err != nil {
				t.Fatalf("DecodeSuperblock both slots: %v", err)
			}
			if decoded2.ActiveSlot != 1 || decoded2.Meta.MetaSeq != 2 || decoded2.Meta.CheckpointLSN != 55 {
				t.Fatalf("Slot 1 did not win: slot=%d meta=%+v", decoded2.ActiveSlot, decoded2.Meta)
			}

			// Corrupt Slot 1; Slot 0 must cleanly win fallback.
			page0[SuperblockSlot1Off+10] ^= 0xFF
			decodedFallback, _, err := DecodeSuperblock(&page0, tc.key, false)
			if err != nil {
				t.Fatalf("DecodeSuperblock fallback to Slot 0: %v", err)
			}
			if decodedFallback.ActiveSlot != 0 || decodedFallback.Meta.MetaSeq != 1 {
				t.Fatalf("Slot 0 fallback mismatch: slot=%d meta=%+v", decodedFallback.ActiveSlot, decodedFallback.Meta)
			}
		})
	}
}

func TestDecodeSuperblockValidationOrderAndErrors(t *testing.T) {
	key := testKey(0x77)
	sb, c, err := NewSuperblock(key, 0)
	if err != nil {
		t.Fatalf("NewSuperblock: %v", err)
	}
	var validEnc Buffer
	if err := sb.EncodeFull(&validEnc, c); err != nil {
		t.Fatalf("EncodeFull: %v", err)
	}

	// 1. Bad Magic + bad PrefixCRC32C -> ErrInvalidMagic (Magic checked first!).
	badMagic := validEnc
	badMagic[0] = 'X'
	badMagic[124] ^= 0xFF
	if _, _, err := DecodeSuperblock(&badMagic, key, false); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("bad magic err = %v, want ErrInvalidMagic", err)
	}

	// 2. Valid Magic + bad PrefixCRC32C -> ErrCorruptSuperblock (even with wrong key).
	badCRC := validEnc
	badCRC[30] ^= 0x01
	if _, _, err := DecodeSuperblock(&badCRC, testKey(0x99), false); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("bad prefix CRC err = %v, want ErrCorruptSuperblock", err)
	}

	plainSB, _, err := NewSuperblock(nil, 0)
	if err != nil {
		t.Fatalf("NewSuperblock plain: %v", err)
	}
	var validPlain Buffer
	if err := plainSB.EncodeFull(&validPlain, nil); err != nil {
		t.Fatalf("EncodeFull plain: %v", err)
	}

	// 3. Valid PrefixCRC32C + WriteCompatFlags -> ErrUnsupportedFormat on rw, OK on ro.
	writeCompat := validPlain
	binary.LittleEndian.PutUint32(writeCompat[20:24], 1)
	binary.LittleEndian.PutUint32(writeCompat[124:128], crc32.Checksum(writeCompat[:124], castagnoliTable))
	if _, _, err := DecodeSuperblock(&writeCompat, nil, false); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("WriteCompatFlags rw err = %v, want ErrUnsupportedFormat", err)
	}
	if _, _, err := DecodeSuperblock(&writeCompat, nil, true); err != nil {
		t.Fatalf("WriteCompatFlags ro err = %v, want nil", err)
	}

	// Unknown ReadCompatFlags -> ErrUnsupportedFormat on both rw and ro.
	readCompat := validEnc
	binary.LittleEndian.PutUint32(readCompat[16:20], 1<<3)
	binary.LittleEndian.PutUint32(readCompat[124:128], crc32.Checksum(readCompat[:124], castagnoliTable))
	if _, _, err := DecodeSuperblock(&readCompat, key, true); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("ReadCompatFlags ro err = %v, want ErrUnsupportedFormat", err)
	}

	// 4. Symmetry / DBSalt==0 / reserve mismatch -> ErrCorruptSuperblock.
	asym := validEnc
	binary.LittleEndian.PutUint32(asym[16:20], 0)
	binary.LittleEndian.PutUint32(asym[124:128], crc32.Checksum(asym[:124], castagnoliTable))
	if _, _, err := DecodeSuperblock(&asym, key, false); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("asym flags err = %v, want ErrCorruptSuperblock", err)
	}

	// 5. Wrong key vs missing key vs key on plaintext -> ErrInvalidKey.
	if _, _, err := DecodeSuperblock(&validEnc, testKey(0x00), false); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("wrong key err = %v, want ErrInvalidKey", err)
	}
	if _, _, err := DecodeSuperblock(&validEnc, nil, false); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("missing key err = %v, want ErrInvalidKey", err)
	}
	if _, _, err := DecodeSuperblock(&validPlain, key, false); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("key on plaintext err = %v, want ErrInvalidKey", err)
	}

	// 6. Slot parity & math.MaxUint64 rejection.
	badParity := validPlain
	binary.LittleEndian.PutUint64(badParity[SuperblockSlot0Off+4:SuperblockSlot0Off+12], 2)
	var crcIn [1 + SuperblockPrefixLen + 480]byte
	crcIn[0] = 0
	copy(crcIn[1:], badParity[:SuperblockPrefixLen])
	copy(crcIn[1+SuperblockPrefixLen:], badParity[SuperblockSlot0Off+4:SuperblockSlot0Off+484])
	binary.LittleEndian.PutUint32(
		badParity[SuperblockSlot0Off:SuperblockSlot0Off+4],
		crc32.Checksum(crcIn[:], castagnoliTable),
	)
	if _, _, err := DecodeSuperblock(&badParity, nil, false); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("bad slot parity err = %v, want ErrCorruptSuperblock", err)
	}

	maxSeq := validPlain
	binary.LittleEndian.PutUint64(maxSeq[SuperblockSlot0Off+4:SuperblockSlot0Off+12], math.MaxUint64)
	copy(crcIn[1:], maxSeq[:SuperblockPrefixLen])
	copy(crcIn[1+SuperblockPrefixLen:], maxSeq[SuperblockSlot0Off+4:SuperblockSlot0Off+484])
	binary.LittleEndian.PutUint32(
		maxSeq[SuperblockSlot0Off:SuperblockSlot0Off+4],
		crc32.Checksum(crcIn[:], castagnoliTable),
	)
	if _, _, err := DecodeSuperblock(&maxSeq, nil, false); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("MaxUint64 MetaSeq err = %v, want ErrCorruptSuperblock", err)
	}

	// Non-zero KDFSalt or KeyVerifier on plaintext -> ErrCorruptSuperblock.
	badSalt := validPlain
	badSalt[32] = 1
	binary.LittleEndian.PutUint32(badSalt[124:128], crc32.Checksum(badSalt[:124], castagnoliTable))
	if _, _, err := DecodeSuperblock(&badSalt, nil, false); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("plaintext KDFSalt err = %v, want ErrCorruptSuperblock", err)
	}

	// Slot 0 corrupt, Slot 1 valid -> Slot 1 wins; both corrupt -> ErrCorruptSuperblock.
	slot1Only := validPlain
	plainSB.Meta.MetaSeq = 2
	var s1 [SuperblockSlotSize]byte
	off1, err := plainSB.EncodeSlot(&s1, plainSB.Meta, nil)
	if err != nil || off1 != SuperblockSlot1Off {
		t.Fatalf("EncodeSlot(2) = (%d, %v)", off1, err)
	}
	copy(slot1Only[off1:off1+SuperblockSlotSize], s1[:])
	slot1Only[SuperblockSlot0Off+10] ^= 0xFF
	dec1, _, err := DecodeSuperblock(&slot1Only, nil, false)
	if err != nil || dec1.ActiveSlot != 1 || dec1.Meta.MetaSeq != 2 {
		t.Fatalf("Slot 1 fallback = (%+v, %v)", dec1, err)
	}

	// EncodeFull with MetaSeq=2 targets Slot 1.
	var full1 Buffer
	if err := plainSB.EncodeFull(&full1, nil); err != nil {
		t.Fatalf("EncodeFull(MetaSeq=2): %v", err)
	}
	if plainSB.ActiveSlot != 1 {
		t.Fatalf("ActiveSlot = %d, want 1", plainSB.ActiveSlot)
	}

	// EncodeSlot rejects math.MaxUint64 counters with ErrCounterExhausted and bad bounds with ErrCorruptSuperblock.
	badMeta := plainSB.Meta
	badMeta.CheckpointLSN = math.MaxUint64
	if _, err := plainSB.EncodeSlot(&s1, badMeta, nil); !errors.Is(err, ErrCounterExhausted) {
		t.Fatalf("EncodeSlot MaxUint64 err = %v, want ErrCounterExhausted", err)
	}
	badMeta = plainSB.Meta
	badMeta.SchemaRootPageID = ID(badMeta.TotalPages)
	if _, err := plainSB.EncodeSlot(&s1, badMeta, nil); !errors.Is(err, ErrCorruptSuperblock) {
		t.Fatalf("EncodeSlot bad SchemaRootPageID err = %v, want ErrCorruptSuperblock", err)
	}
}

func TestWALPage0OddEvenAndKeyBudgetGuards(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		var key []byte
		if encrypted {
			key = testKey(0x66)
		}
		sb, c, err := NewSuperblock(key, 0)
		if err != nil {
			t.Fatalf("NewSuperblock(enc=%v): %v", encrypted, err)
		}

		// Test both odd and even MetaSeq inputs to EncodeWALPage0.
		for _, seq := range []uint64{1, 2, 42} {
			meta := SuperblockMeta{
				MetaSeq:            seq,
				CheckpointLSN:      100,
				WALGeneration:      3,
				TotalPages:         12,
				SchemaRootPageID:   4,
				SchemaEpoch:        9,
				FreeListHead:       8,
				FreeListTotalPages: 3,
			}
			var walPage0 Buffer
			if err := sb.EncodeWALPage0(&walPage0, meta, c); err != nil {
				t.Fatalf("EncodeWALPage0(enc=%v, seq=%d): %v", encrypted, seq, err)
			}
			if sb.Meta.MetaSeq != 1 {
				t.Fatalf("EncodeWALPage0 mutated sb.Meta")
			}
			decoded, err := sb.DecodeWALPage0(&walPage0, c)
			if err != nil {
				t.Fatalf("DecodeWALPage0(enc=%v, seq=%d): %v", encrypted, seq, err)
			}
			if decoded.MetaSeq != 1 || decoded.SchemaRootPageID != 4 || decoded.FreeListTotalPages != 3 {
				t.Fatalf("DecodeWALPage0 mismatch: %+v", decoded)
			}
		}

		// Check (cipher != nil) == sb.Encrypted() BEFORE reserving AEAD writes.
		if encrypted {
			c.AdvanceWrites(MaxEncryptedPageWrites - 1)
			var buf Buffer
			var slot [SuperblockSlotSize]byte
			if err := sb.EncodeFull(&buf, nil); !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("EncodeFull nil cipher on enc err = %v, want ErrInvalidKey", err)
			}
			if _, err := sb.EncodeSlot(&slot, sb.Meta, nil); !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("EncodeSlot nil cipher on enc err = %v, want ErrInvalidKey", err)
			}
			if err := sb.EncodeWALPage0(&buf, sb.Meta, nil); !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("EncodeWALPage0 nil cipher on enc err = %v, want ErrInvalidKey", err)
			}
			if _, err := sb.DecodeWALPage0(&buf, nil); !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("DecodeWALPage0 nil cipher on enc err = %v, want ErrInvalidKey", err)
			}
			// Budget must still have 1 write remaining.
			if got := c.EncryptedWrites(); got != MaxEncryptedPageWrites-1 {
				t.Fatalf("EncryptedWrites mutated on ErrInvalidKey: got %d, want %d", got, MaxEncryptedPageWrites-1)
			}
			// Consume the last write, then verify ErrKeyRotationRequired.
			if err := sb.EncodeWALPage0(&buf, sb.Meta, c); err != nil {
				t.Fatalf("final EncodeWALPage0 failed: %v", err)
			}
			if err := sb.EncodeWALPage0(&buf, sb.Meta, c); !errors.Is(err, ErrKeyRotationRequired) {
				t.Fatalf("exhausted EncodeWALPage0 err = %v, want ErrKeyRotationRequired", err)
			}
			if _, err := sb.EncodeSlot(&slot, sb.Meta, c); !errors.Is(err, ErrKeyRotationRequired) {
				t.Fatalf("exhausted EncodeSlot err = %v, want ErrKeyRotationRequired", err)
			}
		} else {
			otherC, _ := DeriveCipher(testKey(0xAA), [32]byte{1}, 1)
			var buf Buffer
			if err := sb.EncodeWALPage0(&buf, sb.Meta, otherC); !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("EncodeWALPage0 cipher on plaintext err = %v, want ErrInvalidKey", err)
			}
			if otherC.EncryptedWrites() != 0 {
				t.Fatalf("otherC writes incremented on ErrInvalidKey")
			}
		}
	}
}
