package page

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
)

func testKey(seed byte) []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return key
}

func makeExactBuf(src []byte) []byte {
	b := make([]byte, len(src))
	copy(b, src)
	return b
}

func TestKindValidEnvelopeKind(t *testing.T) {
	valid := []Kind{
		KindTableLeaf,
		KindTableInterior,
		KindIndexLeaf,
		KindIndexInterior,
		KindOverflow,
		KindFreeListTrunk,
		KindFTSSegment,
		KindFTSManifest,
	}
	for _, k := range valid {
		if !k.ValidEnvelopeKind() {
			t.Fatalf("Kind(%d).ValidEnvelopeKind() = false, want true", k)
		}
	}
	invalid := []Kind{KindInvalid, 9, 100, KindSuperblock}
	for _, k := range invalid {
		if k.ValidEnvelopeKind() {
			t.Fatalf("Kind(%d).ValidEnvelopeKind() = true, want false", k)
		}
	}
}

func TestUsableSizeAndInitEnvelope(t *testing.T) {
	u, err := UsableSize(0, false)
	if err != nil || u != PageSize {
		t.Fatalf("UsableSize(0, false) = (%d, %v), want (%d, nil)", u, err, PageSize)
	}
	if _, err := UsableSize(MinEncryptedReserve, false); !errors.Is(err, ErrInvalidReserve) {
		t.Fatalf("UsableSize(28, false) err = %v, want ErrInvalidReserve", err)
	}
	for _, r := range []uint16{MinEncryptedReserve, 64, MaxEncryptedReserve} {
		u, err := UsableSize(r, true)
		if err != nil || u != PageSize-int(r) {
			t.Fatalf("UsableSize(%d, true) = (%d, %v), want (%d, nil)", r, u, err, PageSize-int(r))
		}
	}
	for _, r := range []uint16{0, 27, 257} {
		if _, err := UsableSize(r, true); !errors.Is(err, ErrInvalidReserve) {
			t.Fatalf("UsableSize(%d, true) err = %v, want ErrInvalidReserve", r, err)
		}
	}

	var buf Buffer
	for i := range buf {
		buf[i] = 0xAA
	}
	if err := InitEnvelope(&buf, PageSize-64, KindTableLeaf, 0x05); err != nil {
		t.Fatalf("InitEnvelope failed: %v", err)
	}
	if Kind(buf[0]) != KindTableLeaf || buf[1] != 0x05 {
		t.Fatalf("unexpected envelope header: kind=%d flags=%d", buf[0], buf[1])
	}
	for i := 2; i < PageSize; i++ {
		if buf[i] != 0 {
			t.Fatalf("InitEnvelope did not zero byte %d", i)
		}
	}

	if err := InitEnvelope(&buf, PageSize-27, KindTableLeaf, 0); !errors.Is(err, ErrInvalidReserve) {
		t.Fatalf("InitEnvelope bad reserve err = %v, want ErrInvalidReserve", err)
	}
	if err := InitEnvelope(&buf, PageSize, KindSuperblock, 0); !errors.Is(err, ErrInvalidPageKind) {
		t.Fatalf("InitEnvelope superblock kind err = %v, want ErrInvalidPageKind", err)
	}
}

func TestSealAndOpenPagePlaintextAndEncrypted(t *testing.T) {
	var salt [32]byte
	for i := range salt {
		salt[i] = byte(i + 1)
	}
	const dbSalt = uint64(0x0102030405060708)
	c, err := DeriveCipher(testKey(0x11), salt, dbSalt)
	if err != nil {
		t.Fatalf("DeriveCipher failed: %v", err)
	}

	reserves := []uint16{0, MinEncryptedReserve, 64, MaxEncryptedReserve}
	for _, res := range reserves {
		encrypted := res > 0
		var useCipher *Cipher
		if encrypted {
			useCipher = c
		}
		usable, err := UsableSize(res, encrypted)
		if err != nil {
			t.Fatalf("UsableSize(%d, %v): %v", res, encrypted, err)
		}

		for _, sameBuf := range []bool{true, false} {
			var src Buffer
			if err := InitEnvelope(&src, usable, KindIndexLeaf, 0x03); err != nil {
				t.Fatalf("InitEnvelope: %v", err)
			}
			binary.LittleEndian.PutUint64(src[8:16], 42)
			for i := 16; i < usable; i++ {
				src[i] = byte((i * 7) ^ int(res))
			}
			srcOrig := src

			var sealed Buffer
			var dstPtr *Buffer
			if sameBuf {
				sealed = src
				dstPtr = &sealed
			} else {
				// Pre-fill dst with sentinel garbage to ensure padding is zeroed on write.
				for i := range sealed {
					sealed[i] = 0xCC
				}
				dstPtr = &sealed
			}

			if err := SealPage(dstPtr, func() *Buffer {
				if sameBuf {
					return dstPtr
				}
				return &src
			}(), 7, dbSalt, usable, useCipher); err != nil {
				t.Fatalf("SealPage(res=%d, same=%v): %v", res, sameBuf, err)
			}
			if !sameBuf && src != srcOrig {
				t.Fatalf("SealPage mutated src when dst != src")
			}
			if encrypted {
				for i := usable + MinEncryptedReserve; i < PageSize; i++ {
					if sealed[i] != 0 {
						t.Fatalf("padding byte %d not zeroed on write: %x", i, sealed[i])
					}
				}
			}

			var opened Buffer
			var openDst *Buffer
			var openSrc *Buffer
			if sameBuf {
				openDst = &sealed
				openSrc = &sealed
			} else {
				for i := range opened {
					opened[i] = 0xEE
				}
				openDst = &opened
				openSrc = &sealed
			}
			sealedCopy := sealed
			if err := OpenPage(openDst, openSrc, 7, dbSalt, usable, useCipher); err != nil {
				t.Fatalf("OpenPage(res=%d, same=%v): %v", res, sameBuf, err)
			}
			if !sameBuf && sealed != sealedCopy {
				t.Fatalf("OpenPage mutated src when dst != src")
			}
			if !bytes.Equal(openDst[:4], srcOrig[:4]) || !bytes.Equal(openDst[8:usable], srcOrig[8:usable]) {
				t.Fatalf("round-trip mismatch for res=%d same=%v", res, sameBuf)
			}
			for i := usable; i < PageSize; i++ {
				if openDst[i] != 0 {
					t.Fatalf("OpenPage did not zero tail byte %d", i)
				}
			}
		}
	}
}

func TestSealAndOpenPageErrorsAndTampering(t *testing.T) {
	var salt [32]byte
	salt[0] = 0x55
	const dbSalt = uint64(0x9988776655443322)
	c, err := DeriveCipher(testKey(0x22), salt, dbSalt)
	if err != nil {
		t.Fatalf("DeriveCipher: %v", err)
	}
	wrongC, err := DeriveCipher(testKey(0x99), salt, dbSalt)
	if err != nil {
		t.Fatalf("DeriveCipher wrong: %v", err)
	}

	var buf Buffer
	_ = InitEnvelope(&buf, PageSize, KindTableLeaf, 0)
	if err := SealPage(&buf, &buf, 0, dbSalt, PageSize, nil); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("id=0 err = %v, want ErrInvalidPageID", err)
	}
	if err := SealPage(&buf, &buf, ControlPageID, dbSalt, PageSize, nil); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("ControlPageID err = %v, want ErrInvalidPageID", err)
	}
	if err := SealPage(&buf, &buf, 1, 0, PageSize, nil); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("dbSalt=0 err = %v, want ErrCorruptPage", err)
	}
	if err := SealPage(&buf, &buf, 1, dbSalt, PageSize-28, nil); !errors.Is(err, ErrInvalidReserve) {
		t.Fatalf("plaintext mismatch usable err = %v, want ErrInvalidReserve", err)
	}
	if err := SealPage(&buf, &buf, 1, dbSalt, PageSize, c); !errors.Is(err, ErrInvalidReserve) {
		t.Fatalf("encrypted mismatch usable err = %v, want ErrInvalidReserve", err)
	}

	buf[0] = byte(KindSuperblock)
	if err := SealPage(&buf, &buf, 1, dbSalt, PageSize, nil); !errors.Is(err, ErrInvalidPageKind) {
		t.Fatalf("bad kind err = %v, want ErrInvalidPageKind", err)
	}
	buf[0] = byte(KindTableLeaf)
	buf[2] = 1
	if err := SealPage(&buf, &buf, 1, dbSalt, PageSize, nil); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("non-zero reserved err = %v, want ErrCorruptPage", err)
	}

	var dst Buffer
	for i := range dst {
		dst[i] = 0xAA
	}
	if err := OpenPage(&dst, &buf, 1, dbSalt, PageSize, nil); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("OpenPage non-zero reserved err = %v, want ErrCorruptPage", err)
	}
	if dst != (Buffer{}) {
		t.Fatalf("OpenPage did not zero dst on non-zero reserved ErrCorruptPage")
	}

	// Plaintext tamper zeroes dst on error.
	_ = InitEnvelope(&buf, PageSize, KindTableLeaf, 1)
	buf[100] = 0x42
	if err := SealPage(&buf, &buf, 3, dbSalt, PageSize, nil); err != nil {
		t.Fatalf("SealPage plaintext: %v", err)
	}
	tampered := buf
	tampered[100] ^= 0x01
	for i := range dst {
		dst[i] = 0xAA
	}
	if err := OpenPage(&dst, &tampered, 3, dbSalt, PageSize, nil); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("plaintext bit-flip err = %v, want ErrCorruptPage", err)
	}
	if dst != (Buffer{}) {
		t.Fatalf("OpenPage did not zero dst on plaintext CRC error")
	}

	// Encrypted tamper + wrong key + wrong PageID + wrong dbSalt all return ErrCorruptPage and zero dst.
	usable := PageSize - MinEncryptedReserve
	_ = InitEnvelope(&buf, usable, KindOverflow, 0)
	buf[64] = 0x77
	if err := SealPage(&buf, &buf, 5, dbSalt, usable, c); err != nil {
		t.Fatalf("SealPage encrypted: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(b *Buffer)
		id     ID
		salt   uint64
		cipher *Cipher
	}{
		{"wrong_key", func(*Buffer) {}, 5, dbSalt, wrongC},
		{"wrong_page_id", func(*Buffer) {}, 6, dbSalt, c},
		{"wrong_dbsalt", func(*Buffer) {}, 5, dbSalt ^ 1, c},
		{"flip_header_flags", func(b *Buffer) { b[1] ^= 1 }, 5, dbSalt, c},
		{"flip_ciphertext", func(b *Buffer) { b[64] ^= 0x80 }, 5, dbSalt, c},
		{"flip_tag", func(b *Buffer) { b[usable+2] ^= 0x01 }, 5, dbSalt, c},
		{"flip_nonce", func(b *Buffer) { b[usable+20] ^= 0x01 }, 5, dbSalt, c},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := buf
			tc.mutate(&in)
			var out Buffer
			for i := range out {
				out[i] = 0xFF
			}
			if err := OpenPage(&out, &in, tc.id, tc.salt, usable, tc.cipher); !errors.Is(err, ErrCorruptPage) {
				t.Fatalf("%s err = %v, want ErrCorruptPage", tc.name, err)
			}
			if out != (Buffer{}) {
				t.Fatalf("%s did not zero dst", tc.name)
			}
		})
	}
}

func TestCipherBudgetAndConcurrency(t *testing.T) {
	if _, err := DeriveCipher([]byte("short"), [32]byte{}, 1); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("short key err = %v, want ErrInvalidKey", err)
	}

	c, err := DeriveCipher(testKey(0x33), [32]byte{1}, 99)
	if err != nil {
		t.Fatalf("DeriveCipher: %v", err)
	}
	c.AdvanceWrites(MaxEncryptedPageWrites + 123)
	if got := c.EncryptedWrites(); got != MaxEncryptedPageWrites {
		t.Fatalf("EncryptedWrites clamp = %d, want %d", got, MaxEncryptedPageWrites)
	}

	c2, err := DeriveCipher(testKey(0x44), [32]byte{2}, 100)
	if err != nil {
		t.Fatalf("DeriveCipher: %v", err)
	}
	c2.AdvanceWrites(MaxEncryptedPageWrites - 1)
	c2.AdvanceWrites(10) // must not regress
	if got := c2.EncryptedWrites(); got != MaxEncryptedPageWrites-1 {
		t.Fatalf("EncryptedWrites = %d, want %d", got, MaxEncryptedPageWrites-1)
	}

	usable := PageSize - MinEncryptedReserve
	var pageBuf Buffer
	_ = InitEnvelope(&pageBuf, usable, KindTableLeaf, 0)
	if err := SealPage(&pageBuf, &pageBuf, 1, 100, usable, c2); err != nil {
		t.Fatalf("SealPage at MaxEncryptedPageWrites-1 failed: %v", err)
	}
	if got := c2.EncryptedWrites(); got != MaxEncryptedPageWrites {
		t.Fatalf("EncryptedWrites = %d, want %d", got, MaxEncryptedPageWrites)
	}
	if err := SealPage(&pageBuf, &pageBuf, 1, 100, usable, c2); !errors.Is(err, ErrKeyRotationRequired) {
		t.Fatalf("SealPage at MaxEncryptedPageWrites err = %v, want ErrKeyRotationRequired", err)
	}

	// Multi-goroutine -race test on Cipher + SealPage/OpenPage.
	rc, err := DeriveCipher(testKey(0x55), [32]byte{3}, 777)
	if err != nil {
		t.Fatalf("DeriveCipher: %v", err)
	}
	const workers = 4
	const iters = 25
	var wg sync.WaitGroup
	for g := range workers {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			var local Buffer
			var opened Buffer
			for i := range iters {
				_ = InitEnvelope(&local, usable, KindTableLeaf, byte(gid))
				binary.LittleEndian.PutUint64(local[32:40], uint64(gid*100+i))
				if err := SealPage(&local, &local, ID(gid+1), 777, usable, rc); err != nil {
					t.Errorf("concurrent SealPage: %v", err)
					return
				}
				if err := OpenPage(&opened, &local, ID(gid+1), 777, usable, rc); err != nil {
					t.Errorf("concurrent OpenPage: %v", err)
					return
				}
				if binary.LittleEndian.Uint64(opened[32:40]) != uint64(gid*100+i) {
					t.Errorf("concurrent payload mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if got := rc.EncryptedWrites(); got != workers*iters {
		t.Fatalf("concurrent EncryptedWrites = %d, want %d", got, workers*iters)
	}

	// Concurrent AdvanceWrites monotonicity check.
	var wgAdv sync.WaitGroup
	for g := range workers {
		wgAdv.Add(1)
		go func(gid int) {
			defer wgAdv.Done()
			for i := range iters {
				rc.AdvanceWrites(uint64(workers*iters + gid*iters + i + 1))
			}
		}(g)
	}
	wgAdv.Wait()
	if got := rc.EncryptedWrites(); got != uint64(2*workers*iters) {
		t.Fatalf("concurrent AdvanceWrites = %d, want %d", got, 2*workers*iters)
	}
}

func TestFreeListTrunkHelpers(t *testing.T) {
	if got := MaxFreeListEntries(31); got != 0 {
		t.Fatalf("MaxFreeListEntries(31) = %d, want 0", got)
	}
	if got := MaxFreeListEntries(PageSize + 1); got != 0 {
		t.Fatalf("MaxFreeListEntries(8193) = %d, want 0", got)
	}
	if got := MaxFreeListEntries(PageSize); got != (PageSize-EnvelopeSize)/4 {
		t.Fatalf("MaxFreeListEntries(8192) = %d, want %d", got, (PageSize-EnvelopeSize)/4)
	}

	usableSize := PageSize - MaxEncryptedReserve
	maxEntries := MaxFreeListEntries(usableSize)
	var buf Buffer
	_ = InitEnvelope(&buf, usableSize, KindFreeListTrunk, 0)
	usable := buf[:usableSize]

	// Pre-fill tail to ensure WriteFreeListTrunkHeader zeroes trailing bytes.
	for i := EnvelopeSize; i < len(usable); i++ {
		usable[i] = 0xAA
	}
	if err := WriteFreeListTrunkHeader(usable, 99, 2); err != nil {
		t.Fatalf("WriteFreeListTrunkHeader: %v", err)
	}
	for i := EnvelopeSize + 8; i < len(usable); i++ {
		if usable[i] != 0 {
			t.Fatalf("unused freelist byte %d not zeroed", i)
		}
	}
	if err := WriteFreeListTrunkEntry(usable, 0, 12); err != nil {
		t.Fatalf("WriteFreeListTrunkEntry(0): %v", err)
	}
	if err := WriteFreeListTrunkEntry(usable, 1, MaxPageID); err != nil {
		t.Fatalf("WriteFreeListTrunkEntry(1): %v", err)
	}

	nextTrunk, count, err := ReadFreeListTrunkHeader(usable)
	if err != nil || nextTrunk != 99 || count != 2 {
		t.Fatalf("ReadFreeListTrunkHeader = (%d, %d, %v), want (99, 2, nil)", nextTrunk, count, err)
	}
	if id, err := ReadFreeListTrunkEntry(usable, 0); err != nil || id != 12 {
		t.Fatalf("ReadFreeListTrunkEntry(0) = (%d, %v), want (12, nil)", id, err)
	}
	if id, err := ReadFreeListTrunkEntry(usable, 1); err != nil || id != MaxPageID {
		t.Fatalf("ReadFreeListTrunkEntry(1) = (%d, %v), want (%d, nil)", id, err, MaxPageID)
	}

	// Overflow and hostile boundary tests.
	if _, _, err := ReadFreeListTrunkHeader(makeExactBuf(usable[:EnvelopeSize-1])); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("short slice err = %v, want ErrCorruptPage", err)
	}
	if err := WriteFreeListTrunkEntry(usable, 2, 5); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("idx >= count write err = %v, want ErrCorruptPage", err)
	}
	if _, err := ReadFreeListTrunkEntry(usable, 2); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("idx >= count read err = %v, want ErrCorruptPage", err)
	}
	if err := WriteFreeListTrunkEntry(usable, 0, 0); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("freeID=0 err = %v, want ErrCorruptPage", err)
	}
	if err := WriteFreeListTrunkEntry(usable, 0, ControlPageID); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("freeID=ControlPageID err = %v, want ErrCorruptPage", err)
	}
	if err := WriteFreeListTrunkHeader(usable, ControlPageID, 0); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("nextTrunk=ControlPageID err = %v, want ErrCorruptPage", err)
	}
	if err := WriteFreeListTrunkHeader(usable, 0, uint32(maxEntries+1)); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("entryCount > max err = %v, want ErrCorruptPage", err)
	}

	bad := makeExactBuf(usable)
	binary.LittleEndian.PutUint32(bad[20:24], math.MaxUint32)
	if _, _, err := ReadFreeListTrunkHeader(bad); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("math.MaxUint32 entryCount err = %v, want ErrCorruptPage", err)
	}
	bad2 := makeExactBuf(usable)
	bad2[24] = 1
	if _, _, err := ReadFreeListTrunkHeader(bad2); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("non-zero reserved[8] err = %v, want ErrCorruptPage", err)
	}
	bad3 := makeExactBuf(usable)
	bad3[1] = 1
	if _, _, err := ReadFreeListTrunkHeader(bad3); !errors.Is(err, ErrCorruptPage) {
		t.Fatalf("non-zero flags err = %v, want ErrCorruptPage", err)
	}
	bad4 := makeExactBuf(usable)
	bad4[0] = byte(KindTableLeaf)
	if _, _, err := ReadFreeListTrunkHeader(bad4); !errors.Is(err, ErrInvalidPageKind) {
		t.Fatalf("wrong kind err = %v, want ErrInvalidPageKind", err)
	}
}
