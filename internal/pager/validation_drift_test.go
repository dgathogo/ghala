package pager

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

func TestSentinelSharing_PageAndPager(t *testing.T) {
	if !errors.Is(ErrCorruptWAL, page.ErrCorruptWAL) {
		t.Fatalf("expected pager.ErrCorruptWAL to match page.ErrCorruptWAL")
	}
	if !errors.Is(ErrCounterExhausted, page.ErrCounterExhausted) {
		t.Fatalf("expected pager.ErrCounterExhausted to match page.ErrCounterExhausted")
	}
	// page.ErrInvalidPageID maps to ErrCorrupt while pager.ErrInvalidPageID maps to ErrInvalidArgument.
	if errors.Is(ErrInvalidPageID, page.ErrInvalidPageID) {
		t.Fatalf("expected pager.ErrInvalidPageID to remain distinct from page.ErrInvalidPageID")
	}
}

func TestInspectWAL_RecoveryParityAndFreelistShrink(t *testing.T) {
	ctx := t.Context()

	t.Run("header_only_wal_missing_anchor", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "anchor_hdr.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			w.Release()
			return nil
		}); err != nil {
			_ = p.Close()
			t.Fatalf("Update: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		// Advance Page 0 CheckpointLSN to 5, keep WAL empty (walSize == WALHeaderSize) with BaseCheckpointLSN=0.
		sb.Meta.CheckpointLSN = 5
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, nil)
		bf, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open base: %v", err)
		}
		_, _ = bf.WriteAt(p0[:], 0)
		_ = bf.Close()

		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		_ = wf.Truncate(WALHeaderSize)
		_ = wf.Close()

		if _, rerr := Open(ctx, dbPath, Options{FS: fsys, ReadOnly: true}); !errors.Is(rerr, ErrCorruptWAL) {
			t.Fatalf("Open(header-only WAL BaseCheckpointLSN < CheckpointLSN) = %v, want ErrCorruptWAL", rerr)
		}
		wrep, ierr := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if ierr != nil {
			t.Fatalf("InspectWAL: %v", ierr)
		}
		if len(wrep.Errors) == 0 || !strings.Contains(wrep.Errors[0], ErrCorruptWAL.Error()) {
			t.Fatalf("InspectWAL should flag ErrCorruptWAL on header-only missing anchor, got %+v", wrep)
		}
	})

	t.Run("non_empty_wal_missing_anchor_before_checkpoint_lsn", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "anchor_frames.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			w.Release()
			return nil
		}); err != nil {
			_ = p.Close()
			t.Fatalf("Update: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		// Superblock at CheckpointLSN=5, WAL has only commits at LSN=2 (< 5).
		sb.Meta.CheckpointLSN = 5
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, nil)
		bf, _ := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		_, _ = bf.WriteAt(p0[:], 0)
		_ = bf.Close()

		if _, rerr := Open(ctx, dbPath, Options{FS: fsys, ReadOnly: true}); !errors.Is(rerr, ErrCorruptWAL) {
			t.Fatalf("Open(frames < CheckpointLSN) = %v, want ErrCorruptWAL", rerr)
		}
		wrep, ierr := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if ierr != nil {
			t.Fatalf("InspectWAL: %v", ierr)
		}
		if len(wrep.Errors) == 0 || !strings.Contains(wrep.Errors[len(wrep.Errors)-1], ErrCorruptWAL.Error()) {
			t.Fatalf("InspectWAL should flag ErrCorruptWAL on missing anchor, got %+v", wrep)
		}
	})

	t.Run("single_bad_wal_slot_parity", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "badslot.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		// Bump sb gen=2 so valid slot 1 (gen=2) matches current gen while slot 0 carries errors.
		sb.Meta.WALGeneration = 2
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, nil)
		bf, _ := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		_, _ = bf.WriteAt(p0[:], 0)
		_ = bf.Close()

		var slot1Buf [page.WALHeaderSlotSize]byte
		_, _ = page.EncodeWALHeaderSlot(&slot1Buf, page.WALHeaderSlot{
			DBSalt:            sb.DBSalt,
			WALGeneration:     2,
			BaseCheckpointLSN: sb.Meta.CheckpointLSN,
		})

		// 1. Foreign DBSalt in slot 0 -> ErrWALMismatch on both Open and InspectWAL.
		var slot0Mismatch [page.WALHeaderSlotSize]byte
		_, _ = page.EncodeWALHeaderSlot(&slot0Mismatch, page.WALHeaderSlot{
			DBSalt:            sb.DBSalt ^ 0xFF,
			WALGeneration:     1,
			BaseCheckpointLSN: sb.Meta.CheckpointLSN,
		})
		var hdrBytes [WALHeaderSize]byte
		copy(hdrBytes[0:page.WALHeaderSlotSize], slot0Mismatch[:])
		copy(hdrBytes[page.WALHeaderSlot1Off:page.WALHeaderSlot1Off+page.WALHeaderSlotSize], slot1Buf[:])
		wf, _ := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		_, _ = wf.WriteAt(hdrBytes[:], 0)

		if _, rerr := Open(ctx, dbPath, Options{FS: fsys, ReadOnly: true}); !errors.Is(rerr, ErrWALMismatch) {
			_ = wf.Close()
			t.Fatalf("Open(slot 0 foreign DBSalt, slot 1 valid) = %v, want ErrWALMismatch", rerr)
		}
		wrep, ierr := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if ierr != nil {
			_ = wf.Close()
			t.Fatalf("InspectWAL: %v", ierr)
		}
		if len(wrep.Errors) == 0 || !strings.Contains(wrep.Errors[0], ErrWALMismatch.Error()) {
			_ = wf.Close()
			t.Fatalf("InspectWAL should flag ErrWALMismatch on foreign slot 0, got %+v", wrep)
		}

		// 2. Unsupported WAL format version in slot 0 (with valid slot 0 CRC) -> ErrUnsupportedFormat parity.
		var slot0Unsupported [page.WALHeaderSlotSize]byte
		_, _ = page.EncodeWALHeaderSlot(&slot0Unsupported, page.WALHeaderSlot{
			DBSalt:            sb.DBSalt,
			WALGeneration:     1,
			BaseCheckpointLSN: sb.Meta.CheckpointLSN,
		})
		binary.LittleEndian.PutUint16(slot0Unsupported[8:10], 99)
		var crcIn [1 + page.WALHeaderSlotSize - 4]byte
		crcIn[0] = 0
		copy(crcIn[1:], slot0Unsupported[:page.WALHeaderSlotSize-4])
		binary.LittleEndian.PutUint32(
			slot0Unsupported[page.WALHeaderSlotSize-4:],
			crc32.Checksum(crcIn[:], crc32.MakeTable(crc32.Castagnoli)),
		)
		copy(hdrBytes[0:page.WALHeaderSlotSize], slot0Unsupported[:])
		_, _ = wf.WriteAt(hdrBytes[:], 0)
		_ = wf.Close()

		if _, rerr := Open(ctx, dbPath, Options{FS: fsys, ReadOnly: true}); !errors.Is(
			rerr,
			page.ErrUnsupportedFormat,
		) {
			t.Fatalf("Open(slot 0 unsupported version, slot 1 valid) = %v, want ErrUnsupportedFormat", rerr)
		}
		wrep2, ierr2 := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if ierr2 != nil {
			t.Fatalf("InspectWAL unsupported: %v", ierr2)
		}
		if len(wrep2.Errors) == 0 || !strings.Contains(wrep2.Errors[0], page.ErrUnsupportedFormat.Error()) {
			t.Fatalf("InspectWAL should flag ErrUnsupportedFormat on slot 0, got %+v", wrep2)
		}
	})

	t.Run("inspect_freelist_precheckpoint_wal_uses_base_source", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "freelist_pre.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		var pid page.ID
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			pid = w.ID()
			w.Release()
			return nil
		}); err != nil {
			_ = p.Close()
			t.Fatalf("Update alloc: %v", err)
		}
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			return rw.FreePage(ctx, pid)
		}); err != nil {
			_ = p.Close()
			t.Fatalf("Update free: %v", err)
		}
		// Passive checkpoint flushes WAL to base while preserving prior commits in WAL (CheckpointLSN advances).
		if _, err := p.Checkpoint(ctx, CheckpointPassive); err != nil {
			_ = p.Close()
			t.Fatalf("Checkpoint: %v", err)
		}
		_ = p.Close()

		frep, err := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectFreelist: %v", err)
		}
		if frep.Source != "base" {
			t.Fatalf("InspectFreelist pre-checkpoint WAL Source = %q, want base", frep.Source)
		}
	})

	t.Run("inspect_freelist_shrink_without_page0_frame", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "shrink.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for range 4 {
			if err := p.Update(ctx, func(rw PageReadWriter) error {
				w, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
				if aerr != nil {
					return aerr
				}
				w.Release()
				return nil
			}); err != nil {
				_ = p.Close()
				t.Fatalf("Update alloc: %v", err)
			}
		}
		if _, err := p.Checkpoint(ctx, CheckpointRestart); err != nil {
			_ = p.Close()
			t.Fatalf("CheckpointRestart: %v", err)
		}
		_ = p.Close()

		bf, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("open base: %v", err)
		}
		var p0Buf page.Buffer
		_, _ = bf.ReadAt(p0Buf[:], 0)
		_ = bf.Close()
		sb, _, err := page.DecodeSuperblock(&p0Buf, nil, true)
		if err != nil {
			t.Fatalf("DecodeSuperblock: %v", err)
		}
		origTotal := sb.Meta.TotalPages

		// Append a committed WAL tx with shrunken DBTotalPages = origTotal - 1 (no Page 0 frame).
		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false, Create: true})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		if err := writeWALHeaderImage(wf, makeWALHeaderFromSuperblock(sb)); err != nil {
			_ = wf.Close()
			t.Fatalf("writeWALHeaderImage: %v", err)
		}
		if err := wf.Truncate(WALHeaderSize); err != nil {
			_ = wf.Close()
			t.Fatalf("Truncate wal: %v", err)
		}
		off := int64(WALHeaderSize)
		_, _ = appendWALPageFrame(t, wf, off, sb, nil, sb.Meta.WALGeneration, sb.Meta.CheckpointLSN+1, 1, 1, 99)
		p0Decoded, _ := page.DecodeWALFrameHeader(func() []byte {
			var b [WALFrameHeaderSize]byte
			_, _ = wf.ReadAt(b[:], off)
			return b[:]
		}(), sb.DBSalt, sb.Meta.WALGeneration)
		commitOff := off + WALFrameHeaderSize + page.PageSize
		var digest page.TxDigest
		digest.WriteFrame(off, p0Decoded.HeaderCRC32C, p0Decoded.PayloadCRC32C)
		var cHdrBuf [WALFrameHeaderSize]byte
		_ = page.EncodeWALFrameHeader(&cHdrBuf, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          sb.Meta.CheckpointLSN + 2,
			TxID:         1,
			DBTotalPages: origTotal - 1,
			TxDigest:     digest.Sum32(),
		}, sb.DBSalt, sb.Meta.WALGeneration)
		_, _ = wf.WriteAt(cHdrBuf[:], commitOff)
		_ = wf.Close()

		wrep, werr := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if werr != nil || len(wrep.Errors) > 0 {
			t.Fatalf("InspectWAL = (%+v, %v)", wrep, werr)
		}
		frep, err := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectFreelist: %v", err)
		}
		if frep.Source != "wal" {
			t.Fatalf("InspectFreelist post-checkpoint WAL Source = %q, want wal (wrep=%+v)", frep.Source, wrep)
		}
	})
}

func TestOpenReaderAt_ValidationParity(t *testing.T) {
	ctx := t.Context()
	key := bytes.Repeat([]byte{0x42}, 32)
	fsys := vfs.NewMemFS()
	dbPath := "readerat_val.db"
	p, err := Open(ctx, dbPath, Options{
		FS:            fsys,
		EncryptionKey: key,
		ReservedBytes: 64,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open file: %v", err)
	}
	sz, _ := f.Size()
	raw := make([]byte, sz)
	_, _ = f.ReadAt(raw, 0)
	_ = f.Close()

	// Invalid Durability mode.
	if _, err := OpenReaderAt(bytes.NewReader(raw), sz, Options{
		EncryptionKey: key,
		Durability:    DurabilityMode(99),
	}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("OpenReaderAt invalid durability = %v, want vfs.ErrInvalidOptions", err)
	}
	// ReservedBytes mismatch with encrypted image (superblock has 64, opts passes 40).
	if _, err := OpenReaderAt(bytes.NewReader(raw), sz, Options{
		EncryptionKey: key,
		ReservedBytes: 40,
	}); !errors.Is(err, page.ErrInvalidReserve) {
		t.Fatalf("OpenReaderAt ReservedBytes mismatch = %v, want ErrInvalidReserve", err)
	}
	// Auto-detect ReservedBytes=0 still succeeds just like openReadOnly.
	rp, err := OpenReaderAt(bytes.NewReader(raw), sz, Options{EncryptionKey: key})
	if err != nil {
		t.Fatalf("OpenReaderAt(ReservedBytes=0 auto): %v", err)
	}
	_ = rp.Close()
}
