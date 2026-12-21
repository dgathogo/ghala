package pager

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func setupRawDBWithWAL(
	t *testing.T,
	sectorSize int,
	key []byte,
	sbTransform func(sb *page.Superblock, c *page.Cipher, dbFile vfs.File),
	walBuilder func(walFile vfs.File, sb *page.Superblock, c *page.Cipher),
) (*simvfs.SimFS, *page.Superblock, *page.Cipher) {
	t.Helper()
	fs := newTestSimFS(t, sectorSize, simvfs.FaultConfig{})
	sb, c, err := page.NewSuperblock(key, 0)
	if err != nil {
		t.Fatalf("NewSuperblock: %v", err)
	}
	dbFile, err := fs.Open("rec.db", vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("create rec.db: %v", err)
	}
	if sbTransform != nil {
		sbTransform(sb, c, dbFile)
	} else {
		var p0 page.Buffer
		if err := sb.EncodeFull(&p0, c); err != nil {
			t.Fatalf("EncodeFull: %v", err)
		}
		if _, err := dbFile.WriteAt(p0[:], 0); err != nil {
			t.Fatalf("write page0: %v", err)
		}
	}
	_ = dbFile.Sync(vfs.SyncFull)
	_ = dbFile.Close()

	if walBuilder != nil {
		walFile, err := fs.Open("rec.db-wal", vfs.OpenOptions{Create: true, Exclusive: true})
		if err != nil {
			t.Fatalf("create rec.db-wal: %v", err)
		}
		walBuilder(walFile, sb, c)
		_ = walFile.Sync(vfs.SyncFull)
		_ = walFile.Close()
	}
	_ = fs.SyncDir(".")
	return fs, sb, c
}

func writeWALHeaderSlot(t *testing.T, walFile vfs.File, h page.WALHeaderSlot) {
	t.Helper()
	var slot [page.WALHeaderSlotSize]byte
	off, err := page.EncodeWALHeaderSlot(&slot, h)
	if err != nil {
		t.Fatalf("EncodeWALHeaderSlot: %v", err)
	}
	if _, err := walFile.WriteAt(slot[:], off); err != nil {
		t.Fatalf("WriteAt WALHeaderSlot: %v", err)
	}
}

func appendWALPageFrame(
	t *testing.T,
	walFile vfs.File,
	off int64,
	sb *page.Superblock,
	c *page.Cipher,
	walGen uint64,
	lsn, txID uint64,
	id page.ID,
	tag uint64,
) (hdrCRC, payloadCRC uint32) {
	t.Helper()
	var plain, sealed page.Buffer
	if id == 0 {
		panic("use appendWALPage0Frame for id == 0")
	}
	_ = page.InitEnvelope(&plain, sb.UsableSize(), page.KindTableLeaf, 0)
	binary.LittleEndian.PutUint64(plain[8:16], lsn)
	binary.LittleEndian.PutUint64(plain[page.EnvelopeSize:page.EnvelopeSize+8], tag)
	if err := page.SealPage(&sealed, &plain, id, sb.DBSalt, sb.UsableSize(), c); err != nil {
		t.Fatalf("SealPage: %v", err)
	}
	payloadCRC = page.WALPayloadCRC32C(sb.DBSalt, walGen, &sealed)
	var hdr [WALFrameHeaderSize]byte
	if err := page.EncodeWALFrameHeader(&hdr, page.WALFrameHeader{
		Type:          page.FramePage,
		PageID:        id,
		LSN:           lsn,
		TxID:          txID,
		PayloadCRC32C: payloadCRC,
	}, sb.DBSalt, walGen); err != nil {
		t.Fatalf("EncodeWALFrameHeader: %v", err)
	}
	hdrCRC = binary.LittleEndian.Uint32(hdr[44:48])
	if _, err := walFile.WriteAt(hdr[:], off); err != nil {
		t.Fatalf("WriteAt frame hdr: %v", err)
	}
	if _, err := walFile.WriteAt(sealed[:], off+WALFrameHeaderSize); err != nil {
		t.Fatalf("WriteAt frame payload: %v", err)
	}
	return hdrCRC, payloadCRC
}

func appendWALPage0Frame(
	t *testing.T,
	walFile vfs.File,
	off int64,
	sb *page.Superblock,
	c *page.Cipher,
	walGen uint64,
	lsn, txID uint64,
	meta page.SuperblockMeta,
) (hdrCRC, payloadCRC uint32) {
	t.Helper()
	var p0 page.Buffer
	if err := sb.EncodeWALPage0(&p0, meta, c); err != nil {
		t.Fatalf("EncodeWALPage0: %v", err)
	}
	return appendWALRawPage0Frame(t, walFile, off, sb, walGen, lsn, txID, &p0)
}

func appendWALRawPage0Frame(
	t *testing.T,
	walFile vfs.File,
	off int64,
	sb *page.Superblock,
	walGen uint64,
	lsn, txID uint64,
	p0 *page.Buffer,
) (hdrCRC, payloadCRC uint32) {
	t.Helper()
	payloadCRC = page.WALPayloadCRC32C(sb.DBSalt, walGen, p0)
	var hdr [WALFrameHeaderSize]byte
	if err := page.EncodeWALFrameHeader(&hdr, page.WALFrameHeader{
		Type:          page.FramePage,
		PageID:        page.SuperblockPageID,
		LSN:           lsn,
		TxID:          txID,
		PayloadCRC32C: payloadCRC,
	}, sb.DBSalt, walGen); err != nil {
		t.Fatalf("EncodeWALFrameHeader page0: %v", err)
	}
	hdrCRC = binary.LittleEndian.Uint32(hdr[44:48])
	if _, err := walFile.WriteAt(hdr[:], off); err != nil {
		t.Fatalf("WriteAt p0 hdr: %v", err)
	}
	if _, err := walFile.WriteAt(p0[:], off+WALFrameHeaderSize); err != nil {
		t.Fatalf("WriteAt p0 payload: %v", err)
	}
	return hdrCRC, payloadCRC
}

func appendWALControlFrame(
	t *testing.T,
	walFile vfs.File,
	off int64,
	sb *page.Superblock,
	walGen uint64,
	fh page.WALFrameHeader,
) {
	t.Helper()
	var hdr [WALFrameHeaderSize]byte
	if err := page.EncodeWALFrameHeader(&hdr, fh, sb.DBSalt, walGen); err != nil {
		t.Fatalf("EncodeWALFrameHeader ctrl: %v", err)
	}
	if _, err := walFile.WriteAt(hdr[:], off); err != nil {
		t.Fatalf("WriteAt ctrl: %v", err)
	}
}

func TestWALHeaderPingPongTornRepairAndFaultAbort(t *testing.T) {
	ctx := t.Context()

	// 1. Torn < 8192 B WAL header with valid 48 B Slot 0 must pad to 8192 B on rw Open.
	fs, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
			DBSalt:            sb.DBSalt,
			WALGeneration:     1,
			BaseCheckpointLSN: 0,
		})
	})
	fi, err := fs.Stat("rec.db-wal")
	if err != nil || fi.Size() != 48 {
		t.Fatalf("precondition size = %d (err=%v), want 48", fi.Size(), err)
	}
	p, err := Open(ctx, "rec.db", Options{FS: fs, Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("Open torn <8192 WAL: %v", err)
	}
	fiAfter, _ := fs.Stat("rec.db-wal")
	if fiAfter.Size() != WALHeaderSize || p.Stats().WALSizeBytes != WALHeaderSize {
		t.Fatalf("repaired WAL size = (%d, %d), want %d", fiAfter.Size(), p.Stats().WALSizeBytes, WALHeaderSize)
	}
	_ = p.Close()

	// 2. Ping-pong fallback: Slot 1 corrupt, Slot 0 valid -> recovers Slot 0.
	//    When Page0.WALGeneration == 3 and WAL Slot 0 has gen=1 (obsolete), rw resets WAL to gen=3.
	fs2, _, _ := setupRawDBWithWAL(t, 4096, nil, func(sb *page.Superblock, c *page.Cipher, df vfs.File) {
		sb.Meta.WALGeneration = 3
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, c)
		_, _ = df.WriteAt(p0[:], 0)
	}, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
		// Corrupt Slot 1.
		_, _ = wf.WriteAt([]byte("CORRUPT!"), page.WALHeaderSlot1Off)
	})
	p2, err := Open(ctx, "rec.db", Options{FS: fs2})
	if err != nil {
		t.Fatalf("Open obsolete WAL: %v", err)
	}
	_ = p2.Close()

	// 3. WALGeneration > Page0.WALGeneration -> ErrWALMismatch.
	fs3, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 2, BaseCheckpointLSN: 0})
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fs3, ReadOnly: true}); !errors.Is(err, ErrWALMismatch) {
		t.Fatalf("higher WALGeneration err = %v, want ErrWALMismatch", err)
	}

	// 4. Non-io.EOF read fault during WAL header read aborts Open immediately with zero writes.
	fs4, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
	})
	_ = fs4.SetFaults(simvfs.FaultConfig{FailAfterReads: 2}) // 1st read = Page0, 2nd read = WAL header
	fs4.ResetMetrics()
	if _, err := Open(ctx, "rec.db", Options{FS: fs4}); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("ReadAt fault err = %v, want simvfs.ErrInjected", err)
	}
	if fs4.Metrics().Writes != 0 || fs4.Metrics().Truncates != 0 {
		t.Fatalf("Open performed writes/truncates after ReadAt fault: %+v", fs4.Metrics())
	}

	// 5. Missing checkpoint anchor when BaseCheckpointLSN < Page0.CheckpointLSN -> ErrCorruptWAL.
	fs5, _, _ := setupRawDBWithWAL(t, 4096, nil, func(sb *page.Superblock, c *page.Cipher, df vfs.File) {
		sb.Meta.CheckpointLSN = 5
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, c)
		_, _ = df.WriteAt(p0[:], 0)
	}, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fs5, ReadOnly: true}); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("missing checkpoint anchor err = %v, want ErrCorruptWAL", err)
	}
}

func TestWALRecoveryRollbackToAbortDeduplicationAndEncryptedAccounting(t *testing.T) {
	ctx := t.Context()
	key := testKey(55)

	// Build an encrypted WAL with:
	// - BaseCheckpointLSN = 0, Page0.CheckpointLSN = 2 (anchor Commit at LSN 2, TotalPages = 2)
	// - Tx 1 (LSN 1..2): Page 1 + Commit (anchor at LSN 2)
	// - Tx 2 (LSN 3..7): Page 1 (LSN 3), Page 1 (LSN 4), RollbackTo(3) (LSN 5), Page0 SchemaRoot=1 (LSN 6), Commit (LSN 7, DBTotalPages=2)
	// - Tx 3 (LSN 8..9): Page 1 (LSN 8), Abort (LSN 9)
	// - Tx 4 (LSN 10..11): Page 1 (LSN 10), REJECTED Commit (LSN 11, bad TxDigest!) -> tests deferred prevWALCommitEncWrites & trailingUncommittedPageFrames!
	fs, _, _ := setupRawDBWithWAL(t, 4096, key, func(sb *page.Superblock, c *page.Cipher, df vfs.File) {
		sb.Meta.CheckpointLSN = 2
		sb.Meta.TotalPages = 2
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, c)
		var p1, p1Sealed page.Buffer
		_ = page.InitEnvelope(&p1, sb.UsableSize(), page.KindTableLeaf, 0)
		_ = page.SealPage(&p1Sealed, &p1, 1, sb.DBSalt, sb.UsableSize(), c)
		_, _ = df.WriteAt(p0[:], 0)
		_, _ = df.WriteAt(p1Sealed[:], page.PageSize)
	}, func(wf vfs.File, sb *page.Superblock, c *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
			Flags:             page.WALFlagEncrypted,
			DBSalt:            sb.DBSalt,
			WALGeneration:     1,
			BaseCheckpointLSN: 0,
		})

		off := int64(WALHeaderSize)
		// Tx 1 (anchor at LSN 2)
		h1, p1 := appendWALPageFrame(t, wf, off, sb, c, 1, 1, 1, 1, 10)
		d1 := page.TxDigestSum([]page.TxDigestEntry{{WALOffset: off, HeaderCRC32C: h1, PayloadCRC32C: p1}})
		off += WALFrameHeaderSize + page.PageSize
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          2,
			TxID:         1,
			Aux64:        c.EncryptedWrites(),
			DBTotalPages: 2,
			TxDigest:     d1,
		})
		off += WALFrameHeaderSize

		// Tx 2: Page 1 (LSN 3), Page 1 (LSN 4, unwound!), RollbackTo(3) (LSN 5), Page 0 (LSN 6), Commit (LSN 7)
		off3 := off
		h3, p3 := appendWALPageFrame(t, wf, off3, sb, c, 1, 3, 2, 1, 333)
		off += WALFrameHeaderSize + page.PageSize
		_, _ = appendWALPageFrame(t, wf, off, sb, c, 1, 4, 2, 1, 999) // unwound by RollbackTo(3)
		off += WALFrameHeaderSize + page.PageSize
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:   page.FrameRollbackTo,
			PageID: page.ControlPageID,
			LSN:    5,
			TxID:   2,
			Aux64:  3,
		})
		off += WALFrameHeaderSize
		off6 := off
		meta2 := sb.Meta
		meta2.SchemaRootPageID = 1
		meta2.SchemaEpoch = 42
		h6, p6 := appendWALPage0Frame(t, wf, off6, sb, c, 1, 6, 2, meta2)
		off += WALFrameHeaderSize + page.PageSize
		d2 := page.TxDigestSum([]page.TxDigestEntry{
			{WALOffset: off3, HeaderCRC32C: h3, PayloadCRC32C: p3},
			{WALOffset: off6, HeaderCRC32C: h6, PayloadCRC32C: p6},
		})
		offCommit2 := off
		appendWALControlFrame(t, wf, offCommit2, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          7,
			TxID:         2,
			Aux64:        c.EncryptedWrites(),
			DBTotalPages: 2,
			TxDigest:     d2,
		})
		off += WALFrameHeaderSize

		// Tx 3: Page 1 (LSN 8), Abort (LSN 9)
		_, _ = appendWALPageFrame(t, wf, off, sb, c, 1, 8, 3, 1, 888)
		off += WALFrameHeaderSize + page.PageSize
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:   page.FrameAbort,
			PageID: page.ControlPageID,
			LSN:    9,
			TxID:   3,
		})
		off += WALFrameHeaderSize

		// Tx 4: Page 1 (LSN 10), invalid Commit (LSN 11, bad TxDigest) with inflated Aux64
		_, _ = appendWALPageFrame(t, wf, off, sb, c, 1, 10, 4, 1, 1010)
		off += WALFrameHeaderSize + page.PageSize
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          11,
			TxID:         4,
			Aux64:        c.EncryptedWrites() + 500, // must NOT poison prevWALCommitEncWrites!
			DBTotalPages: 2,
			TxDigest:     0xDEADBEEF, // invalid digest
		})
	})

	p, err := Open(ctx, "rec.db", Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open recovered encrypted DB: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Verify Tx 2 committed (LSN 7, SchemaEpoch=42) and Tx 3/4 discarded; trailing uncommitted frames (LSN 8, LSN 10) counted (+2).
	if err := p.View(ctx, func(rtx *ReadTx) error {
		if rtx.SnapshotLSN() != 7 {
			t.Fatalf("SnapshotLSN = %d, want 7", rtx.SnapshotLSN())
		}
		if rtx.Superblock().SchemaEpoch != 42 || rtx.Superblock().SchemaRootPageID != 1 {
			t.Fatalf("recovered Schema meta = %+v", rtx.Superblock())
		}
		v, err := rtx.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		defer v.Release()
		if tag := binary.LittleEndian.Uint64(v.Payload()[:8]); tag != 333 {
			t.Fatalf("recovered Page 1 tag = %d, want 333 (LSN 3)", tag)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	// Verify EncryptedPageWrites did NOT jump by +500 from rejected Tx 4 commit, and nextTxID == 3.
	st := p.Stats()
	if st.EncryptedPageWrites >= 500 {
		t.Fatalf("rejected commit poisoned EncryptedPageWrites = %d", st.EncryptedPageWrites)
	}
	if st.WALFramesReplayed != 3 {
		t.Fatalf("WALFramesReplayed = %d, want 3", st.WALFramesReplayed)
	}
	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite post-recovery: %v", err)
	}
	if wtx.TxID() != 3 {
		_ = wtx.Rollback()
		t.Fatalf("post-recovery TxID = %d, want 3 (lastValidCommitTxID=2 + 1)", wtx.TxID())
	}
	_ = wtx.Rollback()

	// Spilling pages during an aborted tx still counts WALFramesWritten while keeping WALFramesCommitted unchanged.
	fsSpill := vfs.NewMemFS()
	pSpill, err := Open(ctx, "spill_count.db", Options{
		FS:             fsSpill,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open spill_count: %v", err)
	}
	defer func() { _ = pSpill.Close() }()
	wtxSpill, err := pSpill.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite spill: %v", err)
	}
	for range MinCacheFrames + 6 {
		wp, aerr := wtxSpill.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			t.Fatalf("AllocPage: %v", aerr)
		}
		wp.Release()
	}
	if err := wtxSpill.Rollback(); err != nil {
		t.Fatalf("Rollback spill: %v", err)
	}
	stSpill := pSpill.Stats()
	if stSpill.WALFramesWritten == 0 || stSpill.WALFramesCommitted != 0 {
		t.Fatalf("after spilled rollback WALFramesWritten=%d WALFramesCommitted=%d, want >0 and 0",
			stSpill.WALFramesWritten, stSpill.WALFramesCommitted)
	}
}

func TestWALRecoveryValidationBranchesAndColdBaseRead(t *testing.T) {
	ctx := t.Context()

	// 1. Slot 1 winning over Slot 0 (WALGeneration 2 > 1) and reading cold page from <db>.
	fs, _, _ := setupRawDBWithWAL(t, 4096, nil, func(sb *page.Superblock, c *page.Cipher, df vfs.File) {
		sb.Meta.WALGeneration = 2
		sb.Meta.TotalPages = 2
		var p0 page.Buffer
		_ = sb.EncodeFull(&p0, c)
		var p1, p1Sealed page.Buffer
		_ = page.InitEnvelope(&p1, sb.UsableSize(), page.KindTableLeaf, 0)
		binary.LittleEndian.PutUint64(p1[page.EnvelopeSize:], 0xABCD1234)
		_ = page.SealPage(&p1Sealed, &p1, 1, sb.DBSalt, sb.UsableSize(), c)
		_, _ = df.WriteAt(p0[:], 0)
		_, _ = df.WriteAt(p1Sealed[:], page.PageSize)
	}, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 2, BaseCheckpointLSN: 0})
	})
	p, err := Open(ctx, "rec.db", Options{FS: fs, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open Slot 1 winner: %v", err)
	}
	if err := p.View(ctx, func(rtx *ReadTx) error {
		v, err := rtx.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		defer v.Release()
		if got := binary.LittleEndian.Uint64(v.Payload()[:8]); got != 0xABCD1234 {
			t.Fatalf("cold base page 1 payload = %x, want 0xABCD1234", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("View cold base: %v", err)
	}
	_ = p.Close()

	// 2. Zero valid slots with walSize > WALHeaderSize -> ErrCorruptWAL; <= WALHeaderSize -> repaired/ignored.
	fsBadLong, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, _ *page.Superblock, _ *page.Cipher) {
		junk := make([]byte, WALHeaderSize+100)
		_, _ = wf.WriteAt(junk, 0)
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fsBadLong, ReadOnly: true}); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("corrupt WAL > 8192 err = %v, want ErrCorruptWAL", err)
	}
	fsBadShort, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, _ *page.Superblock, _ *page.Cipher) {
		junk := make([]byte, 128)
		_, _ = wf.WriteAt(junk, 0)
	})
	pShortRO, err := Open(ctx, "rec.db", Options{FS: fsBadShort, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro Open torn initial WAL <= 8192: %v", err)
	}
	_ = pShortRO.Close()
	pShortRW, err := Open(ctx, "rec.db", Options{FS: fsBadShort})
	if err != nil {
		t.Fatalf("rw Open torn initial WAL <= 8192: %v", err)
	}
	_ = pShortRW.Close()

	// 3. BaseCheckpointLSN > Page0.CheckpointLSN -> ErrCorruptWAL.
	fsBadCkpt, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 5})
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fsBadCkpt, ReadOnly: true}); !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("BaseCheckpointLSN > Page0.CheckpointLSN err = %v, want ErrCorruptWAL", err)
	}

	// 4. WAL DBSalt mismatch -> ErrWALMismatch.
	fsSaltMismatch, _, _ := setupRawDBWithWAL(
		t,
		4096,
		nil,
		nil,
		func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
			var zeros [WALHeaderSize]byte
			_, _ = wf.WriteAt(zeros[:], 0)
			writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt ^ 1, WALGeneration: 1, BaseCheckpointLSN: 0})
		},
	)
	if _, err := Open(ctx, "rec.db", Options{FS: fsSaltMismatch, ReadOnly: true}); !errors.Is(err, ErrWALMismatch) {
		t.Fatalf("WAL DBSalt mismatch err = %v, want ErrWALMismatch", err)
	}

	// 5. Implicit tx discard (Tx 1 uncommitted followed by Tx 2 committed), PageID >= DBTotalPages rejection,
	//    and trailing torn payload EOF.
	fsMixed, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, c *page.Cipher) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
		off := int64(WALHeaderSize)
		// Tx 1 writes Page 1 (LSN 1) and never commits.
		_, _ = appendWALPageFrame(t, wf, off, sb, c, 1, 1, 1, 1, 11)
		off += WALFrameHeaderSize + page.PageSize
		// Tx 2 writes Page 1 (LSN 2) and commits (LSN 3, DBTotalPages=2).
		off2 := off
		h2, p2 := appendWALPageFrame(t, wf, off2, sb, c, 1, 2, 2, 1, 22)
		off += WALFrameHeaderSize + page.PageSize
		d2 := page.TxDigestSum([]page.TxDigestEntry{{WALOffset: off2, HeaderCRC32C: h2, PayloadCRC32C: p2}})
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          3,
			TxID:         2,
			DBTotalPages: 2,
			TxDigest:     d2,
		})
		off += WALFrameHeaderSize
		// Tx 3 writes Page 5 (LSN 4) and invalid Commit (LSN 5, DBTotalPages=2 -> PageID 5 >= DBTotalPages!).
		off4 := off
		h4, p4 := appendWALPageFrame(t, wf, off4, sb, c, 1, 4, 3, 5, 55)
		off += WALFrameHeaderSize + page.PageSize
		d3 := page.TxDigestSum([]page.TxDigestEntry{{WALOffset: off4, HeaderCRC32C: h4, PayloadCRC32C: p4}})
		appendWALControlFrame(t, wf, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          5,
			TxID:         3,
			DBTotalPages: 2,
			TxDigest:     d3,
		})
	})
	pm, err := Open(ctx, "rec.db", Options{FS: fsMixed})
	if err != nil {
		t.Fatalf("Open mixed recovery: %v", err)
	}
	if err := pm.View(ctx, func(rtx *ReadTx) error {
		if rtx.SnapshotLSN() != 3 || rtx.TotalPages() != 2 {
			t.Fatalf("snapshot=(%d,%d), want (3,2)", rtx.SnapshotLSN(), rtx.TotalPages())
		}
		v, err := rtx.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		defer v.Release()
		if got := binary.LittleEndian.Uint64(v.Payload()[:8]); got != 22 {
			t.Fatalf("page 1 tag = %d, want 22", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("View mixed: %v", err)
	}
	_ = pm.Close()
}

func TestWALRecoveryDynamicCompatFlags(t *testing.T) {
	ctx := t.Context()

	appendWALPage0Tx := func(wf vfs.File, sb *page.Superblock, dynRead, dynWrite uint64, withResMut bool) {
		var zeros [WALHeaderSize]byte
		_, _ = wf.WriteAt(zeros[:], 0)
		writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})

		var p0 page.Buffer
		meta := page.SuperblockMeta{
			MetaSeq:                 1,
			WALGeneration:           1,
			TotalPages:              2,
			DynamicReadCompatFlags:  dynRead,
			DynamicWriteCompatFlags: dynWrite,
		}
		if err := sb.EncodeWALPage0(&p0, meta, nil); err != nil {
			t.Fatalf("EncodeWALPage0: %v", err)
		}
		if withResMut {
			p0[page.SuperblockSlot0Off+76] = 0x5A
			var crcIn [1 + page.SuperblockPrefixLen + 468]byte
			crcIn[0] = 0
			copy(crcIn[1:], p0[:page.SuperblockPrefixLen])
			copy(crcIn[1+page.SuperblockPrefixLen:], p0[page.SuperblockSlot0Off+4:page.SuperblockSlot0Off+472])
			binary.LittleEndian.PutUint32(
				p0[page.SuperblockSlot0Off:page.SuperblockSlot0Off+4],
				crc32.Checksum(crcIn[:], crc32.MakeTable(crc32.Castagnoli)),
			)
		}
		h0, pCRC0 := appendWALRawPage0Frame(t, wf, WALHeaderSize, sb, 1, 1, 1, &p0)
		d1 := page.TxDigestSum([]page.TxDigestEntry{{
			WALOffset:     WALHeaderSize,
			HeaderCRC32C:  h0,
			PayloadCRC32C: pCRC0,
		}})
		appendWALControlFrame(t, wf, WALHeaderSize+WALFrameHeaderSize+page.PageSize, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          2,
			TxID:         1,
			DBTotalPages: 2,
			TxDigest:     d1,
		})
	}

	// 1. Committed WAL Page 0 with DynamicReadCompatFlags != 0 (+ ReservedMutable) -> ErrUnsupportedFormat on rw & ro.
	fsRead, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		appendWALPage0Tx(wf, sb, 1<<3, 0, true)
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fsRead}); !errors.Is(err, page.ErrUnsupportedFormat) {
		t.Fatalf("WAL DynamicReadCompat rw err = %v, want ErrUnsupportedFormat", err)
	}
	if _, err := Open(ctx, "rec.db", Options{FS: fsRead, ReadOnly: true}); !errors.Is(err, page.ErrUnsupportedFormat) {
		t.Fatalf("WAL DynamicReadCompat ro err = %v, want ErrUnsupportedFormat", err)
	}

	// 2. Committed WAL Page 0 with DynamicWriteCompatFlags != 0 -> rw ErrUnsupportedFormat, ro succeeds & preserves flag.
	fsWrite, _, _ := setupRawDBWithWAL(t, 4096, nil, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
		appendWALPage0Tx(wf, sb, 0, 1<<5, true)
	})
	if _, err := Open(ctx, "rec.db", Options{FS: fsWrite}); !errors.Is(err, page.ErrUnsupportedFormat) {
		t.Fatalf("WAL DynamicWriteCompat rw err = %v, want ErrUnsupportedFormat", err)
	}
	roP, err := Open(ctx, "rec.db", Options{FS: fsWrite, ReadOnly: true})
	if err != nil {
		t.Fatalf("WAL DynamicWriteCompat ro err = %v", err)
	}
	defer func() { _ = roP.Close() }()
	_ = roP.View(ctx, func(rtx *ReadTx) error {
		if rtx.Superblock().DynamicWriteCompatFlags != 1<<5 {
			t.Fatalf("recovered DynamicWriteCompatFlags = %#x, want 0x20", rtx.Superblock().DynamicWriteCompatFlags)
		}
		return nil
	})
}

type recordingWriteFS struct {
	vfs.FS
	target string
	writes []struct {
		off int64
		n   int
	}
	truncs []int64
}

func (r *recordingWriteFS) Open(path string, opts vfs.OpenOptions) (vfs.File, error) {
	f, err := r.FS.Open(path, opts)
	if err != nil || path != r.target {
		return f, err
	}
	return &recordingWriteFile{File: f, parent: r}, nil
}

type recordingWriteFile struct {
	vfs.File
	parent *recordingWriteFS
}

func (f *recordingWriteFile) WriteAt(p []byte, off int64) (int, error) {
	f.parent.writes = append(f.parent.writes, struct {
		off int64
		n   int
	}{off: off, n: len(p)})
	return f.File.WriteAt(p, off)
}

func (f *recordingWriteFile) Truncate(size int64) error {
	f.parent.truncs = append(f.parent.truncs, size)
	return f.File.Truncate(size)
}

func TestWALRecoveryStaleGenSingleHalfAndTornEOFFuzzPenalty(t *testing.T) {
	ctx := t.Context()

	t.Run("stale_gen_reset_writes_single_alternate_half_before_truncate", func(t *testing.T) {
		fs, _, _ := setupRawDBWithWAL(
			t,
			4096,
			nil,
			func(sb *page.Superblock, _ *page.Cipher, dbFile vfs.File) {
				sb.Meta = page.SuperblockMeta{
					MetaSeq:       2,
					WALGeneration: 2,
					TotalPages:    1,
				}
				var p0 page.Buffer
				if err := sb.EncodeFull(&p0, nil); err != nil {
					t.Fatalf("EncodeFull: %v", err)
				}
				if err := writeFullAt(dbFile, p0[:], 0); err != nil {
					t.Fatalf("write page0: %v", err)
				}
			},
			func(wf vfs.File, sb *page.Superblock, c *page.Cipher) {
				var zeros [WALHeaderSize]byte
				_, _ = wf.WriteAt(zeros[:], 0)
				writeWALHeaderSlot(t, wf, page.WALHeaderSlot{DBSalt: sb.DBSalt, WALGeneration: 1, BaseCheckpointLSN: 0})
				_, _ = appendWALPageFrame(t, wf, WALHeaderSize, sb, c, 1, 1, 1, 1, 99)
			},
		)

		rfs := &recordingWriteFS{FS: fs, target: "rec.db-wal"}
		p, err := Open(ctx, "rec.db", Options{FS: rfs})
		if err != nil {
			t.Fatalf("Open stale-gen WAL: %v", err)
		}
		_ = p.Close()

		if len(rfs.writes) != 1 || rfs.writes[0].off != page.WALHeaderSlot1Off ||
			rfs.writes[0].n != page.WALHeaderSlot1Off {
			t.Fatalf("stale-gen WAL writes = %+v, want single 4096B write at offset 4096", rfs.writes)
		}
		if len(rfs.truncs) != 1 || rfs.truncs[0] != WALHeaderSize {
			t.Fatalf("stale-gen WAL truncs = %+v, want [%d]", rfs.truncs, WALHeaderSize)
		}
	})

	t.Run("encrypted_torn_eof_header_and_payload_add_nonce_penalty", func(t *testing.T) {
		key := testKey(55)
		// Clean baseline (no torn tail) to measure exact +1 penalty delta.
		fsClean, _, _ := setupRawDBWithWAL(t, 4096, key, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
			var zeros [WALHeaderSize]byte
			_, _ = wf.WriteAt(zeros[:], 0)
			writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
				Flags:             page.WALFlagEncrypted,
				DBSalt:            sb.DBSalt,
				WALGeneration:     1,
				BaseCheckpointLSN: 0,
			})
		})
		pClean, err := Open(ctx, "rec.db", Options{FS: fsClean, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open clean encrypted WAL: %v", err)
		}
		baseWrites := pClean.Stats().EncryptedPageWrites
		_ = pClean.Close()

		// 1. Partial <48B trailing frame header.
		fsHdr, _, _ := setupRawDBWithWAL(t, 4096, key, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
			var zeros [WALHeaderSize]byte
			_, _ = wf.WriteAt(zeros[:], 0)
			writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
				Flags:             page.WALFlagEncrypted,
				DBSalt:            sb.DBSalt,
				WALGeneration:     1,
				BaseCheckpointLSN: 0,
			})
			var partial [17]byte
			partial[0] = 0xAA
			_, _ = wf.WriteAt(partial[:], WALHeaderSize)
		})
		p1, err := Open(ctx, "rec.db", Options{FS: fsHdr, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open torn <48B header: %v", err)
		}
		if w := p1.Stats().EncryptedPageWrites; w != baseWrites+1 {
			t.Fatalf("torn header EncryptedPageWrites = %d, want %d (+1 penalty)", w, baseWrites+1)
		}
		wf1, _ := fsHdr.Open("rec.db-wal", vfs.OpenOptions{ReadOnly: true})
		sz1, _ := wf1.Size()
		_ = wf1.Close()
		if sz1 != WALHeaderSize {
			t.Fatalf("torn header WAL size = %d, want %d", sz1, WALHeaderSize)
		}
		_ = p1.Close()

		// 2. Valid 48B FramePage header + truncated <8192B payload.
		fsPay, _, _ := setupRawDBWithWAL(t, 4096, key, nil, func(wf vfs.File, sb *page.Superblock, _ *page.Cipher) {
			var zeros [WALHeaderSize]byte
			_, _ = wf.WriteAt(zeros[:], 0)
			writeWALHeaderSlot(t, wf, page.WALHeaderSlot{
				Flags:             page.WALFlagEncrypted,
				DBSalt:            sb.DBSalt,
				WALGeneration:     1,
				BaseCheckpointLSN: 0,
			})
			var fh [WALFrameHeaderSize]byte
			if err := page.EncodeWALFrameHeader(&fh, page.WALFrameHeader{
				Type:   page.FramePage,
				PageID: 1,
				LSN:    1,
				TxID:   1,
			}, sb.DBSalt, 1); err != nil {
				t.Fatalf("EncodeWALFrameHeader: %v", err)
			}
			_, _ = wf.WriteAt(fh[:], WALHeaderSize)
			var partial [1024]byte
			_, _ = wf.WriteAt(partial[:], WALHeaderSize+WALFrameHeaderSize)
		})
		p2, err := Open(ctx, "rec.db", Options{FS: fsPay, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open torn <8192B payload: %v", err)
		}
		if w := p2.Stats().EncryptedPageWrites; w != baseWrites+1 {
			t.Fatalf("torn payload EncryptedPageWrites = %d, want %d (+1 penalty)", w, baseWrites+1)
		}
		wf2, _ := fsPay.Open("rec.db-wal", vfs.OpenOptions{ReadOnly: true})
		sz2, _ := wf2.Size()
		_ = wf2.Close()
		if sz2 != WALHeaderSize {
			t.Fatalf("torn payload WAL size = %d, want %d", sz2, WALHeaderSize)
		}
		_ = p2.Close()
	})
}
