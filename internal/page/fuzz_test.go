package page

import (
	"bytes"
	"errors"
	"testing"
)

func fuzzKey32() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

func FuzzSuperblockDecode(f *testing.F) {
	// Seed plaintext and encrypted valid Page 0 images, plus malformed edge cases.
	key := fuzzKey32()
	if sbPlain, _, err := NewSuperblock(nil, 0); err == nil {
		var buf Buffer
		meta := SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 1}
		if encErr := sbPlain.EncodeWALPage0(&buf, meta, nil); encErr == nil {
			f.Add(buf[:], false, false)
		}
	}
	if sbEnc, cipher, err := NewSuperblock(key, DefaultEncryptedReserve); err == nil {
		var buf Buffer
		meta := SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 1}
		if encErr := sbEnc.EncodeWALPage0(&buf, meta, cipher); encErr == nil {
			f.Add(buf[:], true, false)
		}
	}
	f.Add(make([]byte, 64), false, true)
	f.Add([]byte(superblockMagic), true, true)

	f.Fuzz(func(t *testing.T, raw []byte, encrypted, readOnly bool) {
		var buf Buffer
		copy(buf[:], raw)

		var decKey []byte
		if encrypted {
			decKey = key
		}
		sb, cipher, err := DecodeSuperblock(&buf, decKey, readOnly)
		if err != nil {
			return
		}
		if sb.FormatMajor != FormatMajor || sb.DBSalt == 0 {
			t.Fatalf("decoded invalid superblock metadata: %+v", sb)
		}

		// Re-encoding the decoded superblock must round-trip cleanly unless read-only write-compat flags block writes or the nonce budget is exhausted.
		if readOnly && sb.Meta.DynamicWriteCompatFlags != 0 {
			return
		}
		var out Buffer
		meta := sb.Meta
		meta.MetaSeq = 1
		if err := sb.EncodeWALPage0(&out, meta, cipher); err != nil {
			if errors.Is(err, ErrKeyRotationRequired) && sb.Encrypted() &&
				sb.Meta.EncryptedPageWrites == MaxEncryptedPageWrites {
				return
			}
			t.Fatalf("EncodeWALPage0 after valid DecodeSuperblock failed: %v", err)
		}
		sb2, _, err := DecodeSuperblock(&out, decKey, readOnly)
		if err != nil {
			t.Fatalf("re-decode failed after EncodeWALPage0: %v", err)
		}
		if sb2.DBSalt != sb.DBSalt || sb2.Meta.TotalPages != sb.Meta.TotalPages {
			t.Fatalf("superblock round-trip mismatch: got %+v, want %+v", sb2.Meta, meta)
		}
	})
}

func FuzzPageHeaderAndWALWire(f *testing.F) {
	var hdrSlot [WALHeaderSlotSize]byte
	if _, err := EncodeWALHeaderSlot(&hdrSlot, WALHeaderSlot{
		DBSalt:        0x1122334455667788,
		WALGeneration: 1,
	}); err == nil {
		f.Add(hdrSlot[:], uint8(0), uint32(1), uint64(0x1122334455667788), uint64(1))
	}
	var frameSlot [WALFrameHeaderSize]byte
	var pageBuf Buffer
	pageBuf[0] = byte(KindTableLeaf)
	_ = SealPage(&pageBuf, &pageBuf, 2, 0x9988776655443322, PageSize, nil)
	if err := EncodeWALFrameHeader(&frameSlot, WALFrameHeader{
		Type:          FramePage,
		PageID:        2,
		LSN:           1,
		TxID:          1,
		PayloadCRC32C: WALPayloadCRC32C(0x9988776655443322, 1, &pageBuf),
	}, 0x9988776655443322, 1); err == nil {
		f.Add(frameSlot[:], uint8(1), uint32(2), uint64(0x9988776655443322), uint64(1))
	}
	f.Add(pageBuf[:], uint8(2), uint32(2), uint64(0x9988776655443322), uint64(1))

	key := fuzzKey32()
	var kdfSalt [32]byte
	encCipher, err := DeriveCipher(key, kdfSalt, 0x9988776655443322)
	if err != nil {
		f.Fatalf("DeriveCipher: %v", err)
	}

	f.Fuzz(func(t *testing.T, raw []byte, mode uint8, idVal uint32, salt, walGen uint64) {
		_, _ = DecodeWALHeaderSlot(raw, int(mode&1))
		_, _ = DecodeWALFrameHeader(raw, salt, walGen)
		_, _, _ = ReadFreeListTrunkHeader(raw[:min(len(raw), PageSize)])
		_, _ = ReadFreeListTrunkEntry(raw[:min(len(raw), PageSize)], uint32(mode))

		var in, out Buffer
		copy(in[:], raw)
		_ = OpenPage(&out, &in, ID(idVal), salt, PageSize, nil)

		if len(raw) >= EnvelopeSize && salt != 0 && idVal > 0 && idVal <= uint32(MaxPageID) {
			var src Buffer
			kind := Kind(1 + (mode % uint8(KindFTSManifest)))
			src[0] = byte(kind)
			usable := PageSize
			var c *Cipher
			if mode&16 != 0 {
				usable = PageSize - DefaultEncryptedReserve
				c = encCipher
				salt = 0x9988776655443322
			}
			copy(src[EnvelopeSize:], raw[EnvelopeSize:min(len(raw), usable)])
			var sealed, opened Buffer
			if err := SealPage(&sealed, &src, ID(idVal), salt, usable, c); err == nil {
				if err := OpenPage(&opened, &sealed, ID(idVal), salt, usable, c); err != nil {
					t.Fatalf("OpenPage failed after SealPage: %v", err)
				}
				if !bytes.Equal(opened[EnvelopeSize:usable], src[EnvelopeSize:usable]) {
					t.Fatalf("SealPage/OpenPage payload mismatch")
				}
			}
		}
	})
}
