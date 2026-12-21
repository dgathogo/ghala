package page

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"testing"
)

func TestWALHeaderSlotRoundTripAndHostile(t *testing.T) {
	for _, gen := range []uint64{1, 2, 7, 8} {
		in := WALHeaderSlot{
			Flags:             WALFlagEncrypted,
			DBSalt:            0x123456789ABCDEF0,
			WALGeneration:     gen,
			BaseCheckpointLSN: 42,
		}
		var slot [WALHeaderSlotSize]byte
		off, err := EncodeWALHeaderSlot(&slot, in)
		if err != nil {
			t.Fatalf("EncodeWALHeaderSlot(gen=%d): %v", gen, err)
		}
		wantSlotIdx := int((gen - 1) % 2)
		wantOff := int64(WALHeaderSlot0Off)
		if wantSlotIdx == 1 {
			wantOff = WALHeaderSlot1Off
		}
		if off != wantOff {
			t.Fatalf("EncodeWALHeaderSlot offset = %d, want %d", off, wantOff)
		}

		out, err := DecodeWALHeaderSlot(makeExactBuf(slot[:]), wantSlotIdx)
		if err != nil {
			t.Fatalf("DecodeWALHeaderSlot(gen=%d): %v", gen, err)
		}
		if !out.Encrypted() || out.DBSalt != in.DBSalt || out.WALGeneration != in.WALGeneration ||
			out.BaseCheckpointLSN != in.BaseCheckpointLSN || out.HeaderCRC32C == 0 {
			t.Fatalf("decoded WALHeaderSlot mismatch: %+v", out)
		}

		// Wrong slotIdx parity -> ErrCorruptWAL (for ping-pong fallback).
		if _, err := DecodeWALHeaderSlot(makeExactBuf(slot[:]), 1-wantSlotIdx); !errors.Is(err, ErrCorruptWAL) {
			t.Fatalf("wrong slotIdx err = %v, want ErrCorruptWAL", err)
		}
	}

	// Hostile cases.
	if _, err := DecodeWALHeaderSlot(make([]byte, WALHeaderSlotSize-1), 0); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("short slot err = %v, want ErrCorruptWAL", err)
	}
	if _, err := DecodeWALHeaderSlot(make([]byte, WALHeaderSlotSize), 2); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("bad slotIdx err = %v, want ErrCorruptWAL", err)
	}

	// Valid magic + valid CRC, unsupported version/pageSize/flags -> ErrUnsupportedFormat.
	base := WALHeaderSlot{DBSalt: 1, WALGeneration: 1, BaseCheckpointLSN: 0}
	var valid [WALHeaderSlotSize]byte
	_, _ = EncodeWALHeaderSlot(&valid, base)

	recomputeWALHeaderCRC := func(buf []byte, slotIdx int) {
		var tmp [1 + 44]byte
		tmp[0] = byte(slotIdx)
		copy(tmp[1:], buf[:44])
		binary.LittleEndian.PutUint32(buf[44:48], crc32.Checksum(tmp[:], castagnoliTable))
	}

	badVer := valid
	binary.LittleEndian.PutUint16(badVer[8:10], 2)
	recomputeWALHeaderCRC(badVer[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(badVer[:]), 0); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("bad WAL version err = %v, want ErrUnsupportedFormat", err)
	}

	badPS := valid
	binary.LittleEndian.PutUint16(badPS[10:12], 4096)
	recomputeWALHeaderCRC(badPS[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(badPS[:]), 0); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("bad WAL page size err = %v, want ErrUnsupportedFormat", err)
	}

	badFlags := valid
	binary.LittleEndian.PutUint32(badFlags[12:16], 1<<5)
	recomputeWALHeaderCRC(badFlags[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(badFlags[:]), 0); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("bad WAL flags err = %v, want ErrUnsupportedFormat", err)
	}

	// Valid magic + valid CRC, corrupt reserved/counter/parity -> ErrCorruptWAL.
	badRes := valid
	binary.LittleEndian.PutUint32(badRes[40:44], 1)
	recomputeWALHeaderCRC(badRes[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(badRes[:]), 0); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("bad reserved err = %v, want ErrCorruptWAL", err)
	}

	maxGen := valid
	binary.LittleEndian.PutUint64(maxGen[24:32], math.MaxUint64)
	recomputeWALHeaderCRC(maxGen[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(maxGen[:]), 0); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("MaxUint64 WALGeneration err = %v, want ErrCorruptWAL", err)
	}

	maxCkpt := valid
	binary.LittleEndian.PutUint64(maxCkpt[32:40], math.MaxUint64)
	recomputeWALHeaderCRC(maxCkpt[:], 0)
	if _, err := DecodeWALHeaderSlot(makeExactBuf(maxCkpt[:]), 0); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("MaxUint64 BaseCheckpointLSN err = %v, want ErrCorruptWAL", err)
	}
}

func TestWALFrameHeaderPayloadCRCAndTxDigest(t *testing.T) {
	const dbSalt = uint64(0xCAFEBABE11223344)
	const walGen = uint64(5)

	var pageBuf Buffer
	_ = InitEnvelope(&pageBuf, PageSize, KindTableLeaf, 0)
	pageBuf[100] = 0x5A
	payloadCRC := WALPayloadCRC32C(dbSalt, walGen, &pageBuf)
	if payloadCRC == 0 {
		t.Fatalf("unexpected zero payload CRC")
	}

	frames := []WALFrameHeader{
		{Type: FramePage, PageID: 3, LSN: 10, TxID: 1, PayloadCRC32C: payloadCRC},
		{Type: FrameRollbackTo, PageID: ControlPageID, LSN: 11, TxID: 1, Aux64: 10},
		{Type: FrameCommit, PageID: ControlPageID, LSN: 12, TxID: 1, Aux64: 7, DBTotalPages: 5, TxDigest: 0xABCD1234},
		{Type: FrameAbort, PageID: ControlPageID, LSN: 13, TxID: 2},
	}

	for _, f := range frames {
		var raw [WALFrameHeaderSize]byte
		if err := EncodeWALFrameHeader(&raw, f, dbSalt, walGen); err != nil {
			t.Fatalf("EncodeWALFrameHeader(type=%d): %v", f.Type, err)
		}
		got, err := DecodeWALFrameHeader(makeExactBuf(raw[:]), dbSalt, walGen)
		if err != nil {
			t.Fatalf("DecodeWALFrameHeader(type=%d): %v", f.Type, err)
		}
		if got.Type != f.Type || got.PageID != f.PageID || got.LSN != f.LSN || got.TxID != f.TxID ||
			got.Aux64 != f.Aux64 || got.DBTotalPages != f.DBTotalPages || got.TxDigest != f.TxDigest ||
			got.PayloadCRC32C != f.PayloadCRC32C || got.HeaderCRC32C == 0 {
			t.Fatalf("decoded frame mismatch: got=%+v want=%+v", got, f)
		}

		// Wrong salt/gen -> ErrCorruptWAL.
		if _, err := DecodeWALFrameHeader(makeExactBuf(raw[:]), dbSalt^1, walGen); !errors.Is(err, ErrCorruptWAL) {
			t.Fatalf("wrong salt err = %v, want ErrCorruptWAL", err)
		}
		// Bit flip -> ErrCorruptWAL.
		tampered := raw
		tampered[20] ^= 0x01
		if _, err := DecodeWALFrameHeader(makeExactBuf(tampered[:]), dbSalt, walGen); !errors.Is(err, ErrCorruptWAL) {
			t.Fatalf("tampered frame err = %v, want ErrCorruptWAL", err)
		}
	}

	// Hostile / invalid frames.
	if _, err := DecodeWALFrameHeader(
		make([]byte, WALFrameHeaderSize-1),
		dbSalt,
		walGen,
	); !errors.Is(
		err,
		ErrCorruptWAL,
	) {
		t.Fatalf("torn frame header err = %v, want ErrCorruptWAL", err)
	}
	var badRaw [WALFrameHeaderSize]byte
	for _, bad := range []WALFrameHeader{
		{Type: 0, PageID: 1, LSN: 1, TxID: 1},
		{Type: FramePage, Flags: 1, PageID: 1, LSN: 1, TxID: 1},
		{Type: FramePage, PageID: ControlPageID, LSN: 1, TxID: 1},
		{Type: FramePage, PageID: 1, LSN: math.MaxUint64, TxID: 1},
		{Type: FramePage, PageID: 1, LSN: 1, TxID: 0},
		{Type: FramePage, PageID: 1, LSN: 1, TxID: math.MaxUint64},
		{Type: FramePage, PageID: 1, LSN: 1, TxID: 1, DBTotalPages: 2},
		{Type: FrameCommit, PageID: 1, LSN: 2, TxID: 1, DBTotalPages: 2},
		{Type: FrameCommit, PageID: ControlPageID, LSN: 2, TxID: 1, DBTotalPages: 0},
		{Type: FrameCommit, PageID: ControlPageID, LSN: 2, TxID: 1, DBTotalPages: 2, Aux64: MaxEncryptedPageWrites + 1},
		{Type: FrameRollbackTo, PageID: ControlPageID, LSN: 2, TxID: 1, Aux64: 2},
		{Type: FrameAbort, PageID: ControlPageID, LSN: 2, TxID: 1, TxDigest: 1},
	} {
		if err := EncodeWALFrameHeader(&badRaw, bad, dbSalt, walGen); err == nil {
			t.Fatalf("expected EncodeWALFrameHeader failure for %+v", bad)
		}
	}

	// Valid-CRC hostile frame headers must fail DecodeWALFrameHeader with ErrCorruptWAL (never ErrCounterExhausted).
	recomputeWALFrameHeaderCRC := func(buf *[WALFrameHeaderSize]byte) {
		binary.LittleEndian.PutUint32(buf[44:48], walFrameHeaderCRC32C(dbSalt, walGen, buf[:44]))
	}
	var validRaw [WALFrameHeaderSize]byte
	if err := EncodeWALFrameHeader(
		&validRaw,
		WALFrameHeader{Type: FramePage, PageID: 3, LSN: 10, TxID: 1, PayloadCRC32C: payloadCRC},
		dbSalt,
		walGen,
	); err != nil {
		t.Fatalf("EncodeWALFrameHeader base: %v", err)
	}
	badResFrame := validRaw
	badResFrame[2] = 1
	recomputeWALFrameHeaderCRC(&badResFrame)
	if _, err := DecodeWALFrameHeader(makeExactBuf(badResFrame[:]), dbSalt, walGen); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("non-zero reserved bytes err = %v, want ErrCorruptWAL", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(b *[WALFrameHeaderSize]byte)
	}{
		{"invalid_type", func(b *[WALFrameHeaderSize]byte) { b[0] = 0 }},
		{"non_zero_flags", func(b *[WALFrameHeaderSize]byte) { b[1] = 1 }},
		{"max_lsn", func(b *[WALFrameHeaderSize]byte) { binary.LittleEndian.PutUint64(b[8:16], math.MaxUint64) }},
		{"zero_txid", func(b *[WALFrameHeaderSize]byte) { binary.LittleEndian.PutUint64(b[16:24], 0) }},
		{"max_txid", func(b *[WALFrameHeaderSize]byte) { binary.LittleEndian.PutUint64(b[16:24], math.MaxUint64) }},
		{"page_control_id", func(b *[WALFrameHeaderSize]byte) { binary.LittleEndian.PutUint32(b[4:8], uint32(ControlPageID)) }},
		{"page_aux64", func(b *[WALFrameHeaderSize]byte) { binary.LittleEndian.PutUint64(b[24:32], 1) }},
		{"commit_zero_pages", func(b *[WALFrameHeaderSize]byte) {
			b[0] = byte(FrameCommit)
			binary.LittleEndian.PutUint32(b[4:8], uint32(ControlPageID))
			binary.LittleEndian.PutUint32(b[32:36], 0)
			binary.LittleEndian.PutUint32(b[40:44], 0)
		}},
		{"rollback_target_ge_lsn", func(b *[WALFrameHeaderSize]byte) {
			b[0] = byte(FrameRollbackTo)
			binary.LittleEndian.PutUint32(b[4:8], uint32(ControlPageID))
			binary.LittleEndian.PutUint64(b[24:32], 10)
			binary.LittleEndian.PutUint32(b[40:44], 0)
		}},
		{"abort_nonzero_digest", func(b *[WALFrameHeaderSize]byte) {
			b[0] = byte(FrameAbort)
			binary.LittleEndian.PutUint32(b[4:8], uint32(ControlPageID))
			binary.LittleEndian.PutUint32(b[36:40], 1)
			binary.LittleEndian.PutUint32(b[40:44], 0)
		}},
	} {
		fbuf := validRaw
		tc.mutate(&fbuf)
		recomputeWALFrameHeaderCRC(&fbuf)
		_, err := DecodeWALFrameHeader(makeExactBuf(fbuf[:]), dbSalt, walGen)
		if !errors.Is(err, ErrCorruptWAL) || errors.Is(err, ErrCounterExhausted) {
			t.Fatalf("DecodeWALFrameHeader(%s): err = %v, want ErrCorruptWAL (not ErrCounterExhausted)", tc.name, err)
		}
	}
	for _, args := range [][2]uint64{{0, walGen}, {dbSalt, 0}, {dbSalt, math.MaxUint64}} {
		_, err := DecodeWALFrameHeader(makeExactBuf(validRaw[:]), args[0], args[1])
		if !errors.Is(err, ErrCorruptWAL) || errors.Is(err, ErrCounterExhausted) {
			t.Fatalf(
				"DecodeWALFrameHeader(salt=%d, gen=%d): err = %v, want ErrCorruptWAL (not ErrCounterExhausted)",
				args[0], args[1], err,
			)
		}
	}

	// TxDigest streaming vs TxDigestSum parity.
	entries := []TxDigestEntry{
		{WALOffset: 8192, HeaderCRC32C: 0x11111111, PayloadCRC32C: 0x22222222},
		{WALOffset: 8192 + 8240, HeaderCRC32C: 0x33333333, PayloadCRC32C: 0x44444444},
	}
	var d TxDigest
	for _, e := range entries {
		d.WriteFrame(e.WALOffset, e.HeaderCRC32C, e.PayloadCRC32C)
	}
	if d.Sum32() != TxDigestSum(entries) || d.Sum32() == 0 {
		t.Fatalf("TxDigest mismatch: stream=%x sum=%x", d.Sum32(), TxDigestSum(entries))
	}
	d.Reset()
	if d.Sum32() != 0 {
		t.Fatalf("TxDigest.Reset did not clear digest")
	}
	if got := WALPayloadCRC32C(dbSalt, walGen, nil); got != 0 {
		t.Fatalf("WALPayloadCRC32C(nil) = %d, want 0", got)
	}
}
