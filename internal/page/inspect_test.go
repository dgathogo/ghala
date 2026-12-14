package page

import (
	"encoding/binary"
	"errors"
	"testing"
)

func TestInspectSuperblock_PlaintextEncryptedAndKeyless(t *testing.T) {
	// 1. Plaintext superblock round-trip.
	sb, _, err := NewSuperblock(nil, 0)
	if err != nil {
		t.Fatalf("NewSuperblock plain: %v", err)
	}
	sb.Meta.TotalPages = 12
	sb.Meta.FreeListHead = 5
	sb.Meta.FreeListTotalPages = 3
	var buf Buffer
	if err := sb.EncodeFull(&buf, nil); err != nil {
		t.Fatalf("EncodeFull: %v", err)
	}

	got, c, err := InspectSuperblock(&buf, nil)
	if err != nil {
		t.Fatalf("InspectSuperblock plain: %v", err)
	}
	if c != nil || !got.MagicValid || !got.PrefixCRCValid || got.Encrypted || !got.Decrypted {
		t.Fatalf("unexpected plain SuperblockInspect: %+v", got)
	}
	if got.DBSalt != sb.DBSalt || got.ActiveMeta == nil || got.ActiveMeta.TotalPages != 12 {
		t.Fatalf("unexpected active meta: %+v", got)
	}
	if _, _, err := InspectSuperblock(&buf, make([]byte, 32)); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("plain superblock with key err = %v, want ErrInvalidKey", err)
	}

	// 2. Encrypted superblock: keyless vs valid key vs wrong key.
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	encSB, encCipher, err := NewSuperblock(key, DefaultEncryptedReserve)
	if err != nil {
		t.Fatalf("NewSuperblock enc: %v", err)
	}
	encSB.Meta.TotalPages = 20
	encSB.Meta.EncryptedPageWrites = 7
	var encBuf Buffer
	if err := encSB.EncodeFull(&encBuf, encCipher); err != nil {
		t.Fatalf("EncodeFull enc: %v", err)
	}

	keyless, kc, err := InspectSuperblock(&encBuf, nil)
	if err != nil {
		t.Fatalf("InspectSuperblock enc keyless: %v", err)
	}
	if kc != nil || !keyless.MagicValid || !keyless.PrefixCRCValid || !keyless.Encrypted || keyless.Decrypted {
		t.Fatalf("unexpected keyless SuperblockInspect: %+v", keyless)
	}
	if keyless.DBSalt != encSB.DBSalt || keyless.ActiveSlot != -1 || keyless.ActiveMeta != nil {
		t.Fatalf("keyless inspect must not expose decrypted meta: %+v", keyless)
	}

	wrongKey := make([]byte, 32)
	if _, _, err := InspectSuperblock(&encBuf, wrongKey); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("wrong key err = %v, want ErrInvalidKey", err)
	}

	withKey, decCipher, err := InspectSuperblock(&encBuf, key)
	if err != nil {
		t.Fatalf("InspectSuperblock enc with key: %v", err)
	}
	if decCipher == nil || !withKey.Decrypted || withKey.ActiveSlot != 0 ||
		withKey.ActiveMeta == nil || withKey.ActiveMeta.TotalPages != 20 {
		t.Fatalf("unexpected decrypted SuperblockInspect: %+v", withKey)
	}
}

func TestInspectPageBuffer_AllKindsKeylessAndCorruption(t *testing.T) {
	if _, err := InspectPageBuffer(&Buffer{}, SuperblockPageID, 1, 0, false, nil); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("page 0 err = %v, want ErrInvalidPageID", err)
	}

	usable, _ := UsableSize(0, false)
	kinds := []struct {
		kind     Kind
		name     string
		setup    func(b *Buffer)
		verifyFn func(t *testing.T, rep BufferInspect)
	}{
		{
			kind: KindTableLeaf,
			name: "TableLeaf",
			setup: func(b *Buffer) {
				binary.LittleEndian.PutUint16(b[16:18], 3)
				binary.LittleEndian.PutUint16(b[18:20], 4000)
				binary.LittleEndian.PutUint16(b[20:22], 12)
				binary.LittleEndian.PutUint32(b[24:28], 2)
				binary.LittleEndian.PutUint32(b[28:32], 5)
			},
			verifyFn: func(t *testing.T, rep BufferInspect) {
				if rep.Slotted == nil ||
					rep.Slotted.CellCount != 3 ||
					rep.Slotted.PrevLeaf != 2 ||
					rep.Slotted.NextLeaf != 5 {
					t.Fatalf("unexpected TableLeaf slotted header: %+v", rep.Slotted)
				}
			},
		},
		{
			kind: KindIndexInterior,
			name: "IndexInterior",
			setup: func(b *Buffer) {
				binary.LittleEndian.PutUint16(b[16:18], 2)
				binary.LittleEndian.PutUint16(b[18:20], 5000)
				binary.LittleEndian.PutUint32(b[24:28], 9)
			},
			verifyFn: func(t *testing.T, rep BufferInspect) {
				if rep.Slotted == nil || rep.Slotted.CellCount != 2 || rep.Slotted.RightmostChild != 9 {
					t.Fatalf("unexpected IndexInterior slotted header: %+v", rep.Slotted)
				}
			},
		},
		{
			kind: KindFTSSegment,
			name: "FTSSegment",
			setup: func(b *Buffer) {
				binary.LittleEndian.PutUint32(b[16:20], 11)
				binary.LittleEndian.PutUint16(b[20:22], 1024)
				binary.LittleEndian.PutUint32(b[24:28], 4)
			},
			verifyFn: func(t *testing.T, rep BufferInspect) {
				if rep.Chain == nil ||
					rep.Chain.NextPageID != 11 ||
					rep.Chain.ChunkBytes != 1024 ||
					rep.Chain.ChainSeq != 4 {
					t.Fatalf("unexpected FTSSegment chain header: %+v", rep.Chain)
				}
			},
		},
		{
			kind: KindFTSManifest,
			name: "FTSManifest",
			setup: func(b *Buffer) {
				binary.LittleEndian.PutUint32(b[16:20], 0)
				binary.LittleEndian.PutUint16(b[20:22], 256)
				binary.LittleEndian.PutUint32(b[24:28], 0)
			},
			verifyFn: func(t *testing.T, rep BufferInspect) {
				if rep.Chain == nil || rep.Chain.ChunkBytes != 256 {
					t.Fatalf("unexpected FTSManifest chain header: %+v", rep.Chain)
				}
			},
		},
		{
			kind: KindFreeListTrunk,
			name: "FreeListTrunk",
			setup: func(b *Buffer) {
				_ = WriteFreeListTrunkHeader(b[:usable], 14, 2)
			},
			verifyFn: func(t *testing.T, rep BufferInspect) {
				if rep.FreeList == nil || rep.FreeList.NextTrunk != 14 || rep.FreeList.EntryCount != 2 {
					t.Fatalf("unexpected FreeList header: %+v", rep.FreeList)
				}
			},
		},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			var plain, sealed Buffer
			if err := InitEnvelope(&plain, usable, tc.kind, 0); err != nil {
				t.Fatalf("InitEnvelope: %v", err)
			}
			binary.LittleEndian.PutUint64(plain[8:16], 42)
			tc.setup(&plain)
			if err := SealPage(&sealed, &plain, 7, 1234, usable, nil); err != nil {
				t.Fatalf("SealPage: %v", err)
			}
			rep, err := InspectPageBuffer(&sealed, 7, 1234, 0, false, nil)
			if err != nil {
				t.Fatalf("InspectPageBuffer: %v", err)
			}
			if !rep.CRCValid || rep.AEADVerified || rep.PageLSN != 42 || rep.KindName != tc.name {
				t.Fatalf("unexpected PageInspect: %+v", rep)
			}
			tc.verifyFn(t, rep)
		})
	}

	// Encrypted page keyless vs with key + non-zero tail detection.
	key := make([]byte, 32)
	for i := range key {
		key[i] = 0x55
	}
	c, err := DeriveCipher(key, [32]byte{1, 2, 3}, 99)
	if err != nil {
		t.Fatalf("DeriveCipher: %v", err)
	}
	encUsable, _ := UsableSize(DefaultEncryptedReserve, true)
	var plain, sealed Buffer
	_ = InitEnvelope(&plain, encUsable, KindOverflow, 0)
	binary.LittleEndian.PutUint64(plain[8:16], 88)
	binary.LittleEndian.PutUint32(plain[16:20], 15)
	binary.LittleEndian.PutUint16(plain[20:22], 64)
	if err := SealPage(&sealed, &plain, 3, 99, encUsable, c); err != nil {
		t.Fatalf("SealPage enc: %v", err)
	}

	keyless, err := InspectPageBuffer(&sealed, 3, 99, DefaultEncryptedReserve, true, nil)
	if err != nil {
		t.Fatalf("InspectPageBuffer keyless: %v", err)
	}
	if !keyless.Encrypted || keyless.AEADVerified || keyless.CRCValid || !keyless.ReservedTailZero ||
		keyless.PageLSN != 0 || keyless.Chain != nil {
		t.Fatalf("unexpected keyless PageInspect: %+v", keyless)
	}

	withKey, err := InspectPageBuffer(&sealed, 3, 99, DefaultEncryptedReserve, true, c)
	if err != nil {
		t.Fatalf("InspectPageBuffer enc with key: %v", err)
	}
	if !withKey.AEADVerified || !withKey.CRCValid || withKey.PageLSN != 88 ||
		withKey.Chain == nil || withKey.Chain.NextPageID != 15 {
		t.Fatalf("unexpected encrypted PageInspect: %+v", withKey)
	}

	// Non-zero tail detection vs payload tampering detection.
	dirtyTail := sealed
	dirtyTail[PageSize-1] = 0xAA
	tailRep, err := InspectPageBuffer(&dirtyTail, 3, 99, DefaultEncryptedReserve, true, c)
	if err != nil {
		t.Fatalf("InspectPageBuffer dirtyTail: %v", err)
	}
	if tailRep.ReservedTailZero {
		t.Fatalf("expected ReservedTailZero=false on dirty tail: %+v", tailRep)
	}

	tampered := sealed
	tampered[10] ^= 0xFF
	badRep, err := InspectPageBuffer(&tampered, 3, 99, DefaultEncryptedReserve, true, c)
	if err != nil {
		t.Fatalf("InspectPageBuffer tampered: %v", err)
	}
	if badRep.AEADVerified || badRep.Error == "" {
		t.Fatalf("expected AEAD failure and Error on tampered page: %+v", badRep)
	}

	// DynamicReadCompatFlags != 0 on WAL Page 0 must return ErrUnsupportedFormat.
	sb, _, _ := NewSuperblock(nil, 0)
	var prefix [SuperblockPrefixLen]byte
	var p0Init Buffer
	_ = sb.EncodeFull(&p0Init, nil)
	copy(prefix[:], p0Init[:SuperblockPrefixLen])
	sb.Meta.DynamicReadCompatFlags = 1
	var p0Wal Buffer
	_ = sb.EncodeWALPage0(&p0Wal, sb.Meta, nil)
	if _, werr := InspectWALPage0(&p0Wal, prefix, sb.WriteCompatFlags, nil); !errors.Is(werr, ErrUnsupportedFormat) {
		t.Fatalf("InspectWALPage0 with DynamicReadCompatFlags err = %v, want ErrUnsupportedFormat", werr)
	}

	// InspectSuperblock must reject DynamicReadCompatFlags != 0 with ErrUnsupportedFormat.
	var p0BadCompat Buffer
	_ = sb.EncodeFull(&p0BadCompat, nil)
	if _, _, ierr := InspectSuperblock(&p0BadCompat, nil); !errors.Is(ierr, ErrUnsupportedFormat) {
		t.Fatalf("InspectSuperblock with DynamicReadCompatFlags err = %v, want ErrUnsupportedFormat", ierr)
	}

	// InspectPageBuffer must reject corrupt ChainHeader fields (flags, reserved, bounds).
	chainBad := []struct {
		name  string
		flags uint8
		th    func(th []byte)
	}{
		{
			name:  "nonzero_flags",
			flags: 0x01,
			th:    func(th []byte) { binary.LittleEndian.PutUint16(th[4:6], 64) },
		},
		{
			name: "nonzero_reserved1",
			th: func(th []byte) {
				binary.LittleEndian.PutUint16(th[4:6], 64)
				binary.LittleEndian.PutUint16(th[6:8], 1)
			},
		},
		{
			name: "nonzero_reserved2",
			th: func(th []byte) {
				binary.LittleEndian.PutUint16(th[4:6], 64)
				binary.LittleEndian.PutUint32(th[12:16], 1)
			},
		},
		{
			name: "zero_chunk_bytes",
			th:   func(th []byte) { binary.LittleEndian.PutUint16(th[4:6], 0) },
		},
		{
			name: "chunk_exceeds_max",
			th:   func(th []byte) { binary.LittleEndian.PutUint16(th[4:6], uint16(usable-EnvelopeSize+1)) },
		},
	}
	for _, tc := range chainBad {
		t.Run("chain_"+tc.name, func(t *testing.T) {
			var b, s Buffer
			_ = InitEnvelope(&b, usable, KindOverflow, tc.flags)
			tc.th(b[16:EnvelopeSize])
			_ = SealPage(&s, &b, 7, 1234, usable, nil)
			crep, cerr := InspectPageBuffer(&s, 7, 1234, 0, false, nil)
			if cerr != nil {
				t.Fatalf("InspectPageBuffer: %v", cerr)
			}
			if crep.Chain != nil || crep.Error == "" {
				t.Fatalf("expected corrupt chain error, got %+v", crep)
			}
		})
	}
}
