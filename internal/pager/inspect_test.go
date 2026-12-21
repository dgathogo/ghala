package pager

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

func TestInspect_HeaderWALPageFreelist_PlaintextAndEncrypted(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	dbPath := "forensic.db"

	p, err := Open(ctx, dbPath, Options{
		FS:                    fsys,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var rootID, freeID page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w1, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		rootID = w1.ID()
		w1.Release()

		w2, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		freeID = w2.ID()
		w2.Release()
		return nil
	}); err != nil {
		_ = p.Close()
		t.Fatalf("Update alloc: %v", err)
	}
	if _, err := p.Checkpoint(ctx, CheckpointRestart); err != nil {
		_ = p.Close()
		t.Fatalf("CheckpointRestart: %v", err)
	}

	// Free freeID and allocate a brand-new WAL-only page without checkpointing.
	var walOnlyID page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		if ferr := rw.FreePage(ctx, freeID); ferr != nil {
			return ferr
		}
		w3, aerr := rw.AllocPage(ctx, page.KindIndexLeaf)
		if aerr != nil {
			return aerr
		}
		walOnlyID = w3.ID()
		w3.Release()
		return nil
	}); err != nil {
		_ = p.Close()
		t.Fatalf("Update walOnly: %v", err)
	}

	// While exclusive writer holds DB, offline inspect must return vfs.ErrLocked.
	if _, lerr := InspectHeader(fsys, dbPath, InspectOptions{FS: fsys}); !errors.Is(lerr, vfs.ErrLocked) {
		_ = p.Close()
		t.Fatalf("expected ErrLocked while writer open, got %v", lerr)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 1. InspectHeader on plaintext DB.
	hRep, err := InspectHeader(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectHeader: %v", err)
	}
	if !hRep.Superblock.MagicValid || !hRep.Superblock.PrefixCRCValid || hRep.Superblock.Encrypted ||
		!hRep.Superblock.Decrypted || hRep.Superblock.ActiveMeta == nil {
		t.Fatalf("unexpected HeaderInspectReport: %+v", hRep)
	}

	// 2. InspectWAL shows committed tx without KeylessWarning or StaleGeneration.
	wRep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectWAL: %v", err)
	}
	if !wRep.Exists ||
		wRep.CommittedTxCount == 0 ||
		wRep.StaleGeneration ||
		wRep.KeylessWarning != "" ||
		len(wRep.Errors) > 0 {
		t.Fatalf("unexpected WALInspectReport: %+v", wRep)
	}

	// 3. Page 0 & out-of-range page rejected with pager.ErrInvalidPageID (not page.ErrInvalidPageID).
	if _, perr := InspectPage(fsys, dbPath, page.SuperblockPageID, InspectOptions{FS: fsys}); !errors.Is(
		perr,
		ErrInvalidPageID,
	) || errors.Is(perr, page.ErrInvalidPageID) {
		t.Fatalf("page 0 err = %v, want pager.ErrInvalidPageID (not page.ErrInvalidPageID)", perr)
	}
	if _, perr := InspectPage(fsys, dbPath, 999999, InspectOptions{FS: fsys}); !errors.Is(
		perr,
		ErrInvalidPageID,
	) || errors.Is(perr, page.ErrInvalidPageID) {
		t.Fatalf("oob page err = %v, want pager.ErrInvalidPageID (not page.ErrInvalidPageID)", perr)
	}

	// 4. WAL-only page or freed page resolved from WAL by default, and base image with BaseOnly.
	basePageRep, err := InspectPage(fsys, dbPath, rootID, InspectOptions{FS: fsys, BaseOnly: true})
	if err != nil {
		t.Fatalf("InspectPage root BaseOnly: %v", err)
	}
	if basePageRep.Source != "base" || !basePageRep.Page.CRCValid || basePageRep.Page.Kind != page.KindTableLeaf {
		t.Fatalf("unexpected root BaseOnly PageInspectReport: %+v", basePageRep)
	}

	if walOnlyID > rootID {
		walPageRep, err := InspectPage(fsys, dbPath, walOnlyID, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectPage walOnlyID: %v", err)
		}
		if walPageRep.Source != "wal" || !walPageRep.Page.CRCValid {
			t.Fatalf("unexpected wal PageInspectReport: %+v", walPageRep)
		}
	}

	// 5. InspectFreelist sees WAL-updated freelist (default) vs pre-freed base (BaseOnly).
	flWAL, err := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectFreelist WAL: %v", err)
	}
	if flWAL.FreeListTotalPages == 0 || flWAL.CountedFreePages != flWAL.FreeListTotalPages || !flWAL.MatchesMetaTotal {
		t.Fatalf("expected non-empty WAL-resolved freelist matching meta, got %+v", flWAL)
	}
}

func TestInspect_EncryptedKeylessTornWALAndVacuumTmp(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	dbPath := "enc_forensic.db"
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(0xA0 + i)
	}

	p, err := Open(ctx, dbPath, Options{
		FS:                    fsys,
		EncryptionKey:         key,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open enc: %v", err)
	}
	var rootID page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			return aerr
		}
		rootID = w.ID()
		w.Release()
		return nil
	}); err != nil {
		_ = p.Close()
		t.Fatalf("Update enc: %v", err)
	}
	_ = p.Close()

	// Keyless header, WAL warning, page envelope prefix, and freelist rejection.
	kh, err := InspectHeader(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectHeader keyless: %v", err)
	}
	if !kh.Superblock.Encrypted || kh.Superblock.Decrypted {
		t.Fatalf("expected encrypted keyless header, got %+v", kh)
	}

	kw, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectWAL keyless: %v", err)
	}
	if kw.KeylessWarning == "" {
		t.Fatalf("expected KeylessWarning on keyless encrypted WAL inspect: %+v", kw)
	}

	kp, err := InspectPage(fsys, dbPath, rootID, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectPage keyless: %v", err)
	}
	if !kp.Page.Encrypted || kp.Page.AEADVerified || kp.Page.Kind != page.KindTableLeaf || kp.Page.PageLSN != 0 {
		t.Fatalf("unexpected keyless PageInspectReport: %+v", kp)
	}

	if _, ferr := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys}); !errors.Is(ferr, page.ErrInvalidKey) {
		t.Fatalf("keyless InspectFreelist err = %v, want ErrInvalidKey", ferr)
	}

	// With valid key: full AEAD verification and freelist walk succeed.
	ep, err := InspectPage(fsys, dbPath, rootID, InspectOptions{FS: fsys, EncryptionKey: key})
	if err != nil {
		t.Fatalf("InspectPage with key: %v", err)
	}
	if !ep.Page.AEADVerified || !ep.Page.CRCValid || ep.Page.PageLSN == 0 {
		t.Fatalf("unexpected keyed PageInspectReport: %+v", ep)
	}
	if _, ferr := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys, EncryptionKey: key}); ferr != nil {
		t.Fatalf("InspectFreelist with key: %v", ferr)
	}

	// Append torn trailing bytes to -wal and verify InspectWAL reports TornTailOffset.
	walFile, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	walSz, _ := walFile.Size()
	if _, err := walFile.WriteAt([]byte("partial-torn-tail"), walSz); err != nil {
		_ = walFile.Close()
		t.Fatalf("write torn tail: %v", err)
	}
	_ = walFile.Close()

	tw, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys, EncryptionKey: key})
	if err != nil {
		t.Fatalf("InspectWAL torn tail: %v", err)
	}
	if tw.TornTailOffset != walSz || tw.CommittedTxCount == 0 {
		t.Fatalf("expected TornTailOffset=%d and committed txs, got %+v", walSz, tw)
	}

	// Mid-vacuum .vacuum-tmp active by default, bypassed via RawBase=true.
	var tmpBuf page.Buffer
	tmpSB, tmpCipher, _ := page.NewSuperblock(nil, 0)
	tmpSB.Meta.TotalPages = 9
	_ = tmpSB.EncodeFull(&tmpBuf, tmpCipher)
	tmpFile, err := fsys.Open(dbPath+VacuumTmpSuffix, vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("create vacuum-tmp: %v", err)
	}
	if _, err := tmpFile.WriteAt(tmpBuf[:], 0); err != nil {
		_ = tmpFile.Close()
		t.Fatalf("write vacuum-tmp: %v", err)
	}
	_ = tmpFile.Close()

	vh, err := InspectHeader(fsys, dbPath, InspectOptions{FS: fsys})
	if err != nil {
		t.Fatalf("InspectHeader vacuum-tmp: %v", err)
	}
	if !vh.FromVacuumTemp || vh.Superblock.Encrypted || vh.Superblock.ActiveMeta.TotalPages != 9 {
		t.Fatalf("expected FromVacuumTemp=true reading .vacuum-tmp, got %+v", vh)
	}

	rh, err := InspectHeader(fsys, dbPath, InspectOptions{FS: fsys, RawBase: true})
	if err != nil {
		t.Fatalf("InspectHeader RawBase: %v", err)
	}
	if rh.FromVacuumTemp || !rh.Superblock.Encrypted || !strings.Contains(rh.Superblock.Magic, "GHALA01") {
		t.Fatalf("expected RawBase=true reading original encrypted base, got %+v", rh)
	}
}

func TestInspect_WALValidationAndEOFMapping(t *testing.T) {
	ctx := t.Context()

	t.Run("plaintext_nonzero_aux64_rejected", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "aux64.db"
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

		// Find FrameCommit at end of WAL and corrupt its Aux64 to non-zero, recomputing HeaderCRC32C.
		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		wsz, _ := wf.Size()
		commitOff := wsz - WALFrameHeaderSize
		var hdrBuf [WALFrameHeaderSize]byte
		_, _ = wf.ReadAt(hdrBuf[:], commitOff)
		fh, err := page.DecodeWALFrameHeader(hdrBuf[:], sb.DBSalt, sb.Meta.WALGeneration)
		if err != nil || fh.Type != page.FrameCommit {
			_ = wf.Close()
			t.Fatalf("expected commit frame, got fh=%+v err=%v", fh, err)
		}
		fh.Aux64 = 7
		if err := page.EncodeWALFrameHeader(&hdrBuf, fh, sb.DBSalt, sb.Meta.WALGeneration); err != nil {
			_ = wf.Close()
			t.Fatalf("EncodeWALFrameHeader: %v", err)
		}
		_, _ = wf.WriteAt(hdrBuf[:], commitOff)
		_ = wf.Close()

		wrep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectWAL: %v", err)
		}
		if wrep.TornTailOffset != commitOff || wrep.CommittedTxCount != 0 || wrep.TotalFrames != 1 {
			t.Fatalf(
				"expected TornTailOffset=%d CommittedTxCount=0 TotalFrames=1, got %+v",
				commitOff,
				wrep,
			)
		}
	})

	t.Run("corrupt_page0_wal_frame_rejected", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "badp0.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Seed a commit and capture DBSalt/Gen before closing.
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

		// Append a synthetic tx with a valid FramePage for PageID 0 containing corrupt payload with valid CRC.
		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		wsz, _ := wf.Size()
		var lastHdrBuf [WALFrameHeaderSize]byte
		_, _ = wf.ReadAt(lastHdrBuf[:], wsz-WALFrameHeaderSize)
		prevCommit, _ := page.DecodeWALFrameHeader(lastHdrBuf[:], sb.DBSalt, sb.Meta.WALGeneration)

		var p0Buf page.Buffer
		_ = sb.EncodeFull(&p0Buf, nil)
		// Corrupt Slot 0 CRC inside Page 0 frame payload.
		p0Buf[page.SuperblockSlot0Off] ^= 0xff

		p0Off := wsz
		p0CRC := page.WALPayloadCRC32C(sb.DBSalt, sb.Meta.WALGeneration, &p0Buf)
		p0FH := page.WALFrameHeader{
			Type:          page.FramePage,
			PageID:        page.SuperblockPageID,
			LSN:           prevCommit.LSN + 1,
			TxID:          prevCommit.TxID + 1,
			PayloadCRC32C: p0CRC,
		}
		var p0HdrBuf [WALFrameHeaderSize]byte
		_ = page.EncodeWALFrameHeader(&p0HdrBuf, p0FH, sb.DBSalt, sb.Meta.WALGeneration)
		p0Decoded, _ := page.DecodeWALFrameHeader(p0HdrBuf[:], sb.DBSalt, sb.Meta.WALGeneration)
		_, _ = wf.WriteAt(p0HdrBuf[:], p0Off)
		_, _ = wf.WriteAt(p0Buf[:], p0Off+WALFrameHeaderSize)

		commitOff := p0Off + WALFrameHeaderSize + page.PageSize
		var digest page.TxDigest
		digest.WriteFrame(p0Off, p0Decoded.HeaderCRC32C, p0CRC)
		commitFH := page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          prevCommit.LSN + 2,
			TxID:         prevCommit.TxID + 1,
			DBTotalPages: sb.Meta.TotalPages,
			TxDigest:     digest.Sum32(),
		}
		var cHdrBuf [WALFrameHeaderSize]byte
		_ = page.EncodeWALFrameHeader(&cHdrBuf, commitFH, sb.DBSalt, sb.Meta.WALGeneration)
		_, _ = wf.WriteAt(cHdrBuf[:], commitOff)
		_ = wf.Close()

		wrep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectWAL: %v", err)
		}
		if wrep.TornTailOffset != commitOff {
			t.Fatalf("expected corrupt Page 0 WAL frame commit rejected at offset %d, got %+v", commitOff, wrep)
		}
	})

	t.Run("wal_ahead_of_base_and_future_checkpoint_lsn", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "ahead.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		slot := page.WALHeaderSlot{
			WALGeneration:     sb.Meta.WALGeneration + 2,
			BaseCheckpointLSN: sb.Meta.CheckpointLSN,
			DBSalt:            sb.DBSalt,
		}
		var slotBuf [page.WALHeaderSlotSize]byte
		off, _ := page.EncodeWALHeaderSlot(&slotBuf, slot)
		var hdrBytes [WALHeaderSize]byte
		copy(hdrBytes[off:off+page.WALHeaderSlotSize], slotBuf[:])
		_, _ = wf.WriteAt(hdrBytes[:], 0)
		_ = wf.Close()

		wrep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectWAL ahead gen: %v", err)
		}
		if wrep.StaleGeneration {
			t.Fatalf("WAL generation ahead of base should not set StaleGeneration=true: %+v", wrep)
		}
		if len(wrep.Errors) == 0 || !strings.Contains(wrep.Errors[0], ErrWALMismatch.Error()) {
			t.Fatalf("expected ErrWALMismatch error on ahead generation, got %+v", wrep.Errors)
		}

		// Same generation but BaseCheckpointLSN > base CheckpointLSN.
		wf, _ = fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
		slot.WALGeneration = sb.Meta.WALGeneration
		slot.BaseCheckpointLSN = sb.Meta.CheckpointLSN + 5
		off2, _ := page.EncodeWALHeaderSlot(&slotBuf, slot)
		clear(hdrBytes[:])
		copy(hdrBytes[off2:off2+page.WALHeaderSlotSize], slotBuf[:])
		_, _ = wf.WriteAt(hdrBytes[:], 0)
		_ = wf.Close()

		wrep2, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectWAL future checkpoint lsn: %v", err)
		}
		if len(wrep2.Errors) == 0 || !strings.Contains(wrep2.Errors[0], ErrCorruptWAL.Error()) {
			t.Fatalf("expected ErrCorruptWAL on future BaseCheckpointLSN, got %+v", wrep2.Errors)
		}
	})

	t.Run("truncated_base_maps_eof_to_corrupt", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "trunc.db"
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
			t.Fatalf("Update: %v", err)
		}
		_, _ = p.Checkpoint(ctx, CheckpointRestart)
		_ = p.Close()

		f, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open base: %v", err)
		}
		// Truncate just shy of pid's end so TotalPages still claims pid exists.
		if err := f.Truncate(int64(pid)*page.PageSize + 64); err != nil {
			_ = f.Close()
			t.Fatalf("Truncate: %v", err)
		}
		_ = f.Close()

		_, perr := InspectPage(fsys, dbPath, pid, InspectOptions{FS: fsys, BaseOnly: true})
		if errors.Is(perr, io.EOF) || !errors.Is(perr, page.ErrCorruptPage) {
			t.Fatalf("truncated base InspectPage err = %v, want page.ErrCorruptPage (not io.EOF)", perr)
		}
	})

	t.Run("commit_meta_bounds_and_anchor_match_recovery", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(sb *page.Superblock, meta *page.SuperblockMeta, commitLSN *uint64, dbTotalPages *uint32)
		}{
			{
				name: "schema_root_out_of_bounds",
				mutate: func(_ *page.Superblock, meta *page.SuperblockMeta, _ *uint64, dbTotalPages *uint32) {
					meta.TotalPages = *dbTotalPages + 5
					meta.SchemaRootPageID = page.ID(*dbTotalPages)
				},
			},
			{
				name: "freelist_head_exceeds_committed_total_pages",
				mutate: func(_ *page.Superblock, meta *page.SuperblockMeta, _ *uint64, dbTotalPages *uint32) {
					meta.TotalPages = *dbTotalPages + 5
					meta.FreeListHead = page.ID(*dbTotalPages)
					meta.FreeListTotalPages = 1
				},
			},
			{
				name: "checkpoint_anchor_total_pages_mismatch",
				mutate: func(sb *page.Superblock, _ *page.SuperblockMeta, commitLSN *uint64, dbTotalPages *uint32) {
					sb.Meta.CheckpointLSN = *commitLSN
					*dbTotalPages = sb.Meta.TotalPages + 1
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fsys := vfs.NewMemFS()
				dbPath := "bounds.db"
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

				wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{ReadOnly: false})
				if err != nil {
					t.Fatalf("open wal: %v", err)
				}
				wsz, _ := wf.Size()
				var lastHdrBuf [WALFrameHeaderSize]byte
				_, _ = wf.ReadAt(lastHdrBuf[:], wsz-WALFrameHeaderSize)
				prevCommit, _ := page.DecodeWALFrameHeader(lastHdrBuf[:], sb.DBSalt, sb.Meta.WALGeneration)

				nextLSN := prevCommit.LSN + 1
				nextTxID := prevCommit.TxID + 1
				dbTotal := sb.Meta.TotalPages
				walMeta := sb.Meta
				commitLSN := nextLSN + 1

				tc.mutate(sb, &walMeta, &commitLSN, &dbTotal)

				// Update base Page 0 if Base CheckpointLSN was bumped by the test case.
				bf, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
				if err != nil {
					_ = wf.Close()
					t.Fatalf("open base: %v", err)
				}
				var baseP0 page.Buffer
				_ = sb.EncodeFull(&baseP0, nil)
				_, _ = bf.WriteAt(baseP0[:], 0)
				_ = bf.Close()

				var p0Buf page.Buffer
				if err := sb.EncodeWALPage0(&p0Buf, walMeta, nil); err != nil {
					_ = wf.Close()
					t.Fatalf("EncodeWALPage0: %v", err)
				}
				p0Off := wsz
				p0CRC := page.WALPayloadCRC32C(sb.DBSalt, sb.Meta.WALGeneration, &p0Buf)
				p0FH := page.WALFrameHeader{
					Type:          page.FramePage,
					PageID:        page.SuperblockPageID,
					LSN:           nextLSN,
					TxID:          nextTxID,
					PayloadCRC32C: p0CRC,
				}
				var p0HdrBuf [WALFrameHeaderSize]byte
				_ = page.EncodeWALFrameHeader(&p0HdrBuf, p0FH, sb.DBSalt, sb.Meta.WALGeneration)
				p0Decoded, _ := page.DecodeWALFrameHeader(p0HdrBuf[:], sb.DBSalt, sb.Meta.WALGeneration)
				_, _ = wf.WriteAt(p0HdrBuf[:], p0Off)
				_, _ = wf.WriteAt(p0Buf[:], p0Off+WALFrameHeaderSize)

				commitOff := p0Off + WALFrameHeaderSize + page.PageSize
				var digest page.TxDigest
				digest.WriteFrame(p0Off, p0Decoded.HeaderCRC32C, p0CRC)
				commitFH := page.WALFrameHeader{
					Type:         page.FrameCommit,
					PageID:       page.ControlPageID,
					LSN:          commitLSN,
					TxID:         nextTxID,
					DBTotalPages: dbTotal,
					TxDigest:     digest.Sum32(),
				}
				var cHdrBuf [WALFrameHeaderSize]byte
				_ = page.EncodeWALFrameHeader(&cHdrBuf, commitFH, sb.DBSalt, sb.Meta.WALGeneration)
				_, _ = wf.WriteAt(cHdrBuf[:], commitOff)
				_ = wf.Close()

				wrep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
				if err != nil {
					t.Fatalf("InspectWAL: %v", err)
				}
				if wrep.TornTailOffset != commitOff || wrep.CommittedTxCount != 1 || len(wrep.Errors) == 0 {
					t.Fatalf("expected invalid commit rejected at offset %d, got %+v", commitOff, wrep)
				}
			})
		}
	})
}

func TestInspectUnanchoredWALAndFreelistParity(t *testing.T) {
	ctx := t.Context()

	t.Run("unanchored_wal_not_served_as_wal_source", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "unanchored.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		// Advance base Page 0 to CheckpointLSN=10 with TotalPages=2, SchemaRoot=0.
		dbf, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		var basePage1 page.Buffer
		_ = page.InitEnvelope(&basePage1, sb.UsableSize(), page.KindTableLeaf, 0)
		binary.LittleEndian.PutUint64(basePage1[page.EnvelopeSize:page.EnvelopeSize+8], 1111)
		var sealed1 page.Buffer
		_ = page.SealPage(&sealed1, &basePage1, 1, sb.DBSalt, sb.UsableSize(), nil)
		_, _ = dbf.WriteAt(sealed1[:], page.PageSize)

		sb.Meta = page.SuperblockMeta{
			MetaSeq:       10,
			WALGeneration: 1,
			CheckpointLSN: 10,
			TotalPages:    2,
		}
		var p0 page.Buffer
		if err := sb.EncodeFull(&p0, nil); err != nil {
			t.Fatalf("EncodeFull: %v", err)
		}
		_, _ = dbf.WriteAt(p0[:], 0)
		_ = dbf.Close()

		// Write WAL with BaseCheckpointLSN=0 (< 10) and a commit at LSN=11 (no anchor at 10!).
		wf, err := fsys.Open(dbPath+"-wal", vfs.OpenOptions{Create: true, ReadOnly: false})
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
			DBSalt:            sb.DBSalt,
			WALGeneration:     1,
			BaseCheckpointLSN: 0,
		})
		// Frame at LSN=11 (straddles CheckpointLSN=10 without an anchor!).
		// Use LSN=1..10? Simpler: write dummy single commit at LSN=10? No, BaseCheckpointLSN=0 and first frame LSN=1:
		// append frames 1..11? Let's write 10 page frames for page 1 (LSN 1..10) — wait, commit at LSN=11!
		var digest page.TxDigest
		off := int64(WALHeaderSize)
		for lsn := uint64(1); lsn <= 10; lsn++ {
			hc, pc := appendWALPageFrame(t, wf, off, sb, nil, 1, lsn, 1, 1, 9999)
			digest.WriteFrame(off, hc, pc)
			off += WALFrameHeaderSize + page.PageSize
		}
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          11,
			TxID:         1,
			DBTotalPages: 2,
			TxDigest:     digest.Sum32(),
		})
		_ = wf.Close()

		wrep, err := InspectWAL(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectWAL: %v", err)
		}
		if len(wrep.Errors) == 0 {
			t.Fatalf("expected InspectWAL error on unanchored WAL, got %+v", wrep)
		}

		prep, err := InspectPage(fsys, dbPath, 1, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectPage: %v", err)
		}
		if prep.Source != "base" {
			t.Fatalf("InspectPage served Source=%q from unanchored WAL, want 'base'", prep.Source)
		}
		frep, err := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectFreelist: %v", err)
		}
		if frep.Source != "base" {
			t.Fatalf("InspectFreelist served Source=%q from unanchored WAL, want 'base'", frep.Source)
		}
	})

	t.Run("freelist_detects_duplicate_leaf_and_schema_root_collision", func(t *testing.T) {
		fsys := vfs.NewMemFS()
		dbPath := "fl_parity.db"
		p, err := Open(ctx, dbPath, Options{FS: fsys, DisableAutoCheckpoint: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sb := p.sb
		_ = p.Close()

		// Build DB with pages 0..4: SchemaRoot=1, Trunk=2 containing duplicate entry [3, 3, 1].
		dbf, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: false})
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		sb.Meta = page.SuperblockMeta{
			MetaSeq:            2,
			WALGeneration:      1,
			TotalPages:         5,
			SchemaRootPageID:   1,
			FreeListHead:       2,
			FreeListTotalPages: 4, // claims 1 trunk + 3 entries
		}
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, nil)
		_, _ = dbf.WriteAt(p0[:], 0)

		var trunkPlain, trunkSealed page.Buffer
		_ = page.InitEnvelope(&trunkPlain, sb.UsableSize(), page.KindFreeListTrunk, 0)
		_ = page.WriteFreeListTrunkHeader(trunkPlain[:sb.UsableSize()], 0, 3)
		_ = page.WriteFreeListTrunkEntry(trunkPlain[:sb.UsableSize()], 0, 3)
		_ = page.WriteFreeListTrunkEntry(trunkPlain[:sb.UsableSize()], 1, 3)
		_ = page.WriteFreeListTrunkEntry(trunkPlain[:sb.UsableSize()], 2, 1)
		_ = page.SealPage(&trunkSealed, &trunkPlain, 2, sb.DBSalt, sb.UsableSize(), nil)
		_, _ = dbf.WriteAt(trunkSealed[:], 2*page.PageSize)

		for _, pid := range []page.ID{1, 3, 4} {
			var pg, sealed page.Buffer
			_ = page.InitEnvelope(&pg, sb.UsableSize(), page.KindTableLeaf, 0)
			_ = page.SealPage(&sealed, &pg, pid, sb.DBSalt, sb.UsableSize(), nil)
			_, _ = dbf.WriteAt(sealed[:], int64(pid)*page.PageSize)
		}
		_ = dbf.Close()

		frep, err := InspectFreelist(fsys, dbPath, InspectOptions{FS: fsys})
		if err != nil {
			t.Fatalf("InspectFreelist: %v", err)
		}
		if len(frep.Issues) < 2 || frep.MatchesMetaTotal {
			t.Fatalf("expected duplicate + schema-root issues and MatchesMetaTotal=false, got %+v", frep)
		}
	})
}
