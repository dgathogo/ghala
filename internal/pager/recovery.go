package pager

import (
	"encoding/binary"
	"errors"
	"io"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

type recoveredWAL struct {
	walIndex       *WALIndex
	walWriteOffset int64
	nextLSN        uint64
	nextTxID       uint64
	walSizeBytes   int64
	replayedFrames uint64
}

type walFrameRec struct {
	pageID     page.ID
	lsn        uint64
	walOffset  int64
	hdrCRC     uint32
	payloadCRC uint32
	page0Buf   *page.Buffer
}

type walFrameTxState struct {
	activeTxID   uint64
	txStartLSN   uint64
	maxSeenTxID  uint64
	activeFrames []walFrameRec
}

func (tx *walFrameTxState) reset() {
	tx.activeTxID = 0
	tx.activeFrames = tx.activeFrames[:0]
}

func (tx *walFrameTxState) advance(fh page.WALFrameHeader) bool {
	if tx.activeTxID == 0 {
		if fh.Type == page.FrameRollbackTo || fh.Type == page.FrameAbort || fh.TxID <= tx.maxSeenTxID {
			return false
		}
		tx.activeTxID = fh.TxID
		tx.maxSeenTxID = fh.TxID
		tx.txStartLSN = fh.LSN
		tx.activeFrames = tx.activeFrames[:0]
		return true
	}
	if fh.TxID != tx.activeTxID {
		if fh.TxID <= tx.maxSeenTxID || (fh.Type != page.FramePage && fh.Type != page.FrameCommit) {
			return false
		}
		tx.activeTxID = fh.TxID
		tx.maxSeenTxID = fh.TxID
		tx.txStartLSN = fh.LSN
		tx.activeFrames = tx.activeFrames[:0]
	}
	return true
}

func (tx *walFrameTxState) rollbackTo(baseCheckpointLSN uint64, fh page.WALFrameHeader) bool {
	minTarget := max(baseCheckpointLSN, tx.txStartLSN-1)
	if fh.Aux64 < minTarget || fh.Aux64 >= fh.LSN {
		return false
	}
	for len(tx.activeFrames) > 0 && tx.activeFrames[len(tx.activeFrames)-1].lsn > fh.Aux64 {
		tx.activeFrames = tx.activeFrames[:len(tx.activeFrames)-1]
	}
	return true
}

func (tx *walFrameTxState) prepareCommit(
	fh page.WALFrameHeader,
	encrypted bool,
	prevEncWrites uint64,
) (*page.Buffer, bool) {
	var digest page.TxDigest
	var lastPage0 *page.Buffer
	for i := range tx.activeFrames {
		f := &tx.activeFrames[i]
		if uint32(f.pageID) >= fh.DBTotalPages {
			return nil, false
		}
		digest.WriteFrame(f.walOffset, f.hdrCRC, f.payloadCRC)
		if f.pageID == page.SuperblockPageID && f.page0Buf != nil {
			lastPage0 = f.page0Buf
		}
	}
	if fh.DBTotalPages == 0 || digest.Sum32() != fh.TxDigest {
		return nil, false
	}
	if !encrypted {
		if fh.Aux64 != 0 {
			return nil, false
		}
	} else if fh.Aux64 == 0 || fh.Aux64 > page.MaxEncryptedPageWrites || fh.Aux64 < prevEncWrites {
		return nil, false
	}
	return lastPage0, true
}

func decodeWALHeaderSlots(
	hdrBytes []byte,
	dbSalt uint64,
	encrypted bool,
	slotReports *[2]WALHeaderSlotInspect,
) (page.WALHeaderSlot, bool, error) {
	offs := [2]int{0, page.WALHeaderSlot1Off}
	var slots [2]page.WALHeaderSlot
	var valid [2]bool
	var fatalErr error

	for i, off := range offs {
		if slotReports != nil {
			slotReports[i].SlotIndex = i
		}
		if len(hdrBytes) < off+page.WALHeaderSlotSize {
			if slotReports != nil {
				slotReports[i].Error = ErrCorruptWAL.Error()
			}
			continue
		}
		slot, err := page.DecodeWALHeaderSlot(hdrBytes[off:off+page.WALHeaderSlotSize], i)
		if err != nil {
			if slotReports != nil {
				slotReports[i].Error = err.Error()
			}
			if fatalErr == nil && errors.Is(err, page.ErrUnsupportedFormat) {
				fatalErr = err
			}
			continue
		}
		if slot.DBSalt != dbSalt || slot.Encrypted() != encrypted {
			if slotReports != nil {
				slotReports[i].Error = ErrWALMismatch.Error()
			}
			if fatalErr == nil {
				fatalErr = ErrWALMismatch
			}
			continue
		}
		if slotReports != nil {
			slotReports[i].Valid = true
			slotReports[i].Flags = slot.Flags
			slotReports[i].WALGeneration = slot.WALGeneration
			slotReports[i].BaseCheckpointLSN = slot.BaseCheckpointLSN
		}
		slots[i] = slot
		valid[i] = true
	}

	if fatalErr != nil {
		return page.WALHeaderSlot{}, false, fatalErr
	}

	switch {
	case valid[0] && valid[1]:
		if slots[1].WALGeneration > slots[0].WALGeneration {
			return slots[1], true, nil
		}
		return slots[0], true, nil
	case valid[0]:
		return slots[0], true, nil
	case valid[1]:
		return slots[1], true, nil
	default:
		return page.WALHeaderSlot{}, false, nil
	}
}

type recCommittedTx struct {
	commitLSN uint64
	postMeta  page.SuperblockMeta
	versions  []WALPageVersion
}

func readFullAt(f vfs.ReadOnlyFile, buf []byte, off int64) error {
	pos := 0
	for pos < len(buf) {
		n, err := f.ReadAt(buf[pos:], off+int64(pos))
		pos += n
		if err != nil {
			if errors.Is(err, io.EOF) && pos == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return vfs.ErrShortRead
		}
	}
	return nil
}

func readPrefixUpTo(f vfs.ReadOnlyFile, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, nil
	}
	buf := make([]byte, maxBytes)
	pos := 0
	for pos < len(buf) {
		n, err := f.ReadAt(buf[pos:], int64(pos))
		pos += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf[:pos], nil
			}
			return nil, err
		}
		if n == 0 {
			return nil, vfs.ErrShortRead
		}
	}
	return buf, nil
}

func writeFullAt(f vfs.File, buf []byte, off int64) error {
	pos := 0
	for pos < len(buf) {
		n, err := f.WriteAt(buf[pos:], off+int64(pos))
		pos += n
		if err != nil {
			return err
		}
		if n == 0 {
			return vfs.ErrShortWrite
		}
	}
	return nil
}

func selectWALHeaderSlot(hdrBytes []byte, sb *page.Superblock) (page.WALHeaderSlot, bool, error) {
	return decodeWALHeaderSlots(hdrBytes, sb.DBSalt, sb.Encrypted(), nil)
}

func writeWALHeaderImage(walFile vfs.File, h page.WALHeaderSlot) error {
	var buf [WALHeaderSize]byte
	var slot [page.WALHeaderSlotSize]byte
	off, err := page.EncodeWALHeaderSlot(&slot, h)
	if err != nil {
		return err
	}
	copy(buf[off:off+page.WALHeaderSlotSize], slot[:])
	return writeFullAt(walFile, buf[:], 0)
}

func makeWALHeaderFromSuperblock(sb *page.Superblock) page.WALHeaderSlot {
	var flags uint32
	if sb.Encrypted() {
		flags = page.WALFlagEncrypted
	}
	return page.WALHeaderSlot{
		Flags:             flags,
		DBSalt:            sb.DBSalt,
		WALGeneration:     sb.Meta.WALGeneration,
		BaseCheckpointLSN: sb.Meta.CheckpointLSN,
	}
}

func emptyRecoveredWAL(sb *page.Superblock, cipher *page.Cipher, walSizeBytes int64) recoveredWAL {
	walIdx := NewWALIndex(sb.Meta.CheckpointLSN, sb.Meta)
	if cipher != nil {
		walIdx.setLatestEncryptedWrites(cipher.EncryptedWrites())
	}
	return recoveredWAL{
		walIndex:       walIdx,
		walWriteOffset: WALHeaderSize,
		nextLSN:        sb.Meta.CheckpointLSN + 1,
		nextTxID:       1,
		walSizeBytes:   walSizeBytes,
	}
}

func recoverWAL(
	walFile vfs.File,
	walSize int64,
	sb *page.Superblock,
	cipher *page.Cipher,
	readOnly bool,
) (recoveredWAL, error) {
	if walFile == nil || walSize == 0 {
		if !readOnly && walFile != nil {
			if err := writeWALHeaderImage(walFile, makeWALHeaderFromSuperblock(sb)); err != nil {
				return recoveredWAL{}, err
			}
			return emptyRecoveredWAL(sb, cipher, WALHeaderSize), nil
		}
		return emptyRecoveredWAL(sb, cipher, 0), nil
	}

	hdrBytes, err := readPrefixUpTo(walFile, min(walSize, int64(WALHeaderSize)))
	if err != nil {
		return recoveredWAL{}, err
	}

	hdr, found, err := selectWALHeaderSlot(hdrBytes, sb)
	if err != nil {
		return recoveredWAL{}, err
	}

	if !found {
		if walSize <= WALHeaderSize {
			if !readOnly {
				if err := writeWALHeaderImage(walFile, makeWALHeaderFromSuperblock(sb)); err != nil {
					return recoveredWAL{}, err
				}
				return emptyRecoveredWAL(sb, cipher, WALHeaderSize), nil
			}
			return emptyRecoveredWAL(sb, cipher, walSize), nil
		}
		return recoveredWAL{}, ErrCorruptWAL
	}

	if hdr.WALGeneration > sb.Meta.WALGeneration {
		return recoveredWAL{}, ErrWALMismatch
	}
	if hdr.WALGeneration < sb.Meta.WALGeneration {
		if !readOnly {
			if walSize > WALHeaderSize {
				var walSlot [page.WALHeaderSlotSize]byte
				halfOff, err := page.EncodeWALHeaderSlot(&walSlot, makeWALHeaderFromSuperblock(sb))
				if err != nil {
					return recoveredWAL{}, err
				}
				var sectorHalf [page.WALHeaderSlot1Off]byte
				copy(sectorHalf[:page.WALHeaderSlotSize], walSlot[:])
				if err := writeFullAt(walFile, sectorHalf[:], halfOff); err != nil {
					return recoveredWAL{}, err
				}
				if err := walFile.Truncate(WALHeaderSize); err != nil {
					return recoveredWAL{}, err
				}
				if err := walFile.Sync(vfs.SyncFull); err != nil {
					return recoveredWAL{}, err
				}
			} else {
				if err := writeWALHeaderImage(walFile, makeWALHeaderFromSuperblock(sb)); err != nil {
					return recoveredWAL{}, err
				}
			}
			return emptyRecoveredWAL(sb, cipher, WALHeaderSize), nil
		}
		return emptyRecoveredWAL(sb, cipher, walSize), nil
	}

	if hdr.BaseCheckpointLSN > sb.Meta.CheckpointLSN {
		return recoveredWAL{}, ErrCorruptWAL
	}

	return scanAndRecoverFrames(walFile, walSize, hdr, sb, cipher, readOnly)
}

func scanAndRecoverFrames(
	walFile vfs.File,
	walSize int64,
	hdr page.WALHeaderSlot,
	sb *page.Superblock,
	cipher *page.Cipher,
	readOnly bool,
) (recoveredWAL, error) {
	st := walScanState{
		sb:                 sb,
		cipher:             cipher,
		hdr:                hdr,
		readOnly:           readOnly,
		expectedLSN:        hdr.BaseCheckpointLSN + 1,
		lastValidCommitLSN: hdr.BaseCheckpointLSN,
		recoverEndOffset:   WALHeaderSize,
		priorMeta:          sb.Meta,
	}

	if err := st.scanLoop(walFile, walSize); err != nil {
		return recoveredWAL{}, err
	}

	if st.lastValidCommitLSN < sb.Meta.CheckpointLSN {
		return recoveredWAL{}, ErrCorruptWAL
	}
	if hdr.BaseCheckpointLSN < sb.Meta.CheckpointLSN && !st.sawCheckpointAnchor {
		return recoveredWAL{}, ErrCorruptWAL
	}

	walIdx := NewWALIndex(sb.Meta.CheckpointLSN, sb.Meta)
	for _, ct := range st.committedTxs {
		if err := walIdx.AppendCommittedTx(ct.commitLSN, ct.postMeta, ct.versions); err != nil {
			return recoveredWAL{}, err
		}
	}

	if cipher != nil {
		var penalty uint64
		if st.sawTornTail {
			penalty = 1
		}
		minWrites := max(sb.Meta.EncryptedPageWrites, st.prevWALCommitEncWrites) +
			st.trailingUncommittedPageFrames + penalty
		cipher.AdvanceWrites(minWrites)
		walIdx.setLatestEncryptedWrites(cipher.EncryptedWrites())
	}

	finalWALSize := walSize
	if !readOnly {
		if walSize < WALHeaderSize {
			if err := writeWALHeaderImage(walFile, hdr); err != nil {
				return recoveredWAL{}, err
			}
			finalWALSize = WALHeaderSize
		} else if st.recoverEndOffset < walSize {
			if err := walFile.Truncate(st.recoverEndOffset); err != nil {
				return recoveredWAL{}, err
			}
			finalWALSize = st.recoverEndOffset
		}
	}

	return recoveredWAL{
		walIndex:       walIdx,
		walWriteOffset: st.recoverEndOffset,
		nextLSN:        st.lastValidCommitLSN + 1,
		nextTxID:       st.lastValidCommitTxID + 1,
		walSizeBytes:   finalWALSize,
		replayedFrames: st.replayedFrames,
	}, nil
}

type walScanState struct {
	sb                            *page.Superblock
	cipher                        *page.Cipher
	hdr                           page.WALHeaderSlot
	readOnly                      bool
	expectedLSN                   uint64
	tx                            walFrameTxState
	prevWALCommitEncWrites        uint64
	sawCheckpointAnchor           bool
	lastValidCommitLSN            uint64
	lastValidCommitTxID           uint64
	recoverEndOffset              int64
	trailingUncommittedPageFrames uint64
	replayedFrames                uint64
	sawTornTail                   bool
	priorMeta                     page.SuperblockMeta
	committedTxs                  []recCommittedTx
	fatalErr                      error
}

func (st *walScanState) scanLoop(walFile vfs.File, walSize int64) error {
	var hdrBuf [WALFrameHeaderSize]byte
	var pageBuf page.Buffer
	off := int64(WALHeaderSize)

	for off < walSize {
		if err := readFullAt(walFile, hdrBuf[:], off); err != nil {
			if errors.Is(err, io.EOF) {
				st.sawTornTail = true
				break
			}
			return err
		}

		fh, err := page.DecodeWALFrameHeader(hdrBuf[:], st.sb.DBSalt, st.hdr.WALGeneration)
		if err != nil || fh.LSN != st.expectedLSN {
			st.sawTornTail = true
			break
		}

		if !st.tx.advance(fh) {
			break
		}

		switch fh.Type {
		case page.FramePage:
			if err := readFullAt(walFile, pageBuf[:], off+WALFrameHeaderSize); err != nil {
				if errors.Is(err, io.EOF) {
					st.sawTornTail = true
					return nil
				}
				return err
			}
			payloadCRC := page.WALPayloadCRC32C(st.sb.DBSalt, st.hdr.WALGeneration, &pageBuf)
			if payloadCRC != fh.PayloadCRC32C {
				st.sawTornTail = true
				return nil
			}
			st.trailingUncommittedPageFrames++
			var p0Copy *page.Buffer
			if fh.PageID == page.SuperblockPageID {
				cp := pageBuf
				p0Copy = &cp
			}
			st.tx.activeFrames = append(st.tx.activeFrames, walFrameRec{
				pageID:     fh.PageID,
				lsn:        fh.LSN,
				walOffset:  off,
				hdrCRC:     fh.HeaderCRC32C,
				payloadCRC: fh.PayloadCRC32C,
				page0Buf:   p0Copy,
			})
			st.expectedLSN++
			off += walFrameStride

		case page.FrameRollbackTo:
			if !st.tx.rollbackTo(st.hdr.BaseCheckpointLSN, fh) {
				return nil
			}
			st.expectedLSN++
			off += WALFrameHeaderSize

		case page.FrameAbort:
			st.tx.reset()
			st.expectedLSN++
			off += WALFrameHeaderSize

		case page.FrameCommit:
			endOff := off + WALFrameHeaderSize
			if !st.validateAndApplyCommit(fh, endOff) {
				return st.fatalErr
			}
			st.expectedLSN++
			off = endOff
		}
	}
	return st.fatalErr
}

func (st *walScanState) validateAndApplyCommit(fh page.WALFrameHeader, frameEndOff int64) bool {
	lastPage0, ok := st.tx.prepareCommit(fh, st.sb.Encrypted(), st.prevWALCommitEncWrites)
	if !ok {
		return false
	}

	var page0Meta page.SuperblockMeta
	hasPage0 := false
	if lastPage0 != nil {
		m, err := st.sb.DecodeWALPage0(lastPage0, st.cipher)
		if err != nil {
			if errors.Is(err, page.ErrUnsupportedFormat) {
				st.fatalErr = err
			}
			return false
		}
		if !st.readOnly && m.DynamicWriteCompatFlags != 0 {
			st.fatalErr = page.ErrUnsupportedFormat
			return false
		}
		page0Meta = m
		hasPage0 = true
	}

	postTxMeta, isAnchor, ok := applyCommittedMeta(
		st.sb.Meta,
		st.priorMeta,
		page0Meta,
		hasPage0,
		fh.LSN,
		fh.DBTotalPages,
		fh.Aux64,
	)
	if !ok {
		return false
	}
	if isAnchor {
		st.sawCheckpointAnchor = true
	}

	st.prevWALCommitEncWrites = fh.Aux64
	st.priorMeta = postTxMeta
	st.lastValidCommitLSN = fh.LSN
	st.lastValidCommitTxID = fh.TxID
	st.recoverEndOffset = frameEndOff
	st.trailingUncommittedPageFrames = 0

	if fh.LSN > st.sb.Meta.CheckpointLSN {
		st.replayedFrames += uint64(len(st.tx.activeFrames) + 1)
		st.committedTxs = append(st.committedTxs, recCommittedTx{
			commitLSN: fh.LSN,
			postMeta:  postTxMeta,
			versions:  dedupActiveVersions(st.tx.activeFrames),
		})
	}

	st.tx.reset()
	return true
}

func applyCommittedMeta(
	baseMeta page.SuperblockMeta,
	priorMeta page.SuperblockMeta,
	page0Meta page.SuperblockMeta,
	hasPage0 bool,
	commitLSN uint64,
	dbTotalPages uint32,
	encWrites uint64,
) (postMeta page.SuperblockMeta, isCheckpointAnchor, ok bool) {
	if commitLSN <= baseMeta.CheckpointLSN {
		postMeta = baseMeta
		if commitLSN == baseMeta.CheckpointLSN {
			if dbTotalPages != baseMeta.TotalPages {
				return page.SuperblockMeta{}, false, false
			}
			isCheckpointAnchor = true
		}
		return postMeta, isCheckpointAnchor, true
	}

	postMeta = priorMeta
	if hasPage0 {
		postMeta.SchemaRootPageID = page0Meta.SchemaRootPageID
		postMeta.SchemaEpoch = page0Meta.SchemaEpoch
		postMeta.FreeListHead = page0Meta.FreeListHead
		postMeta.FreeListTotalPages = page0Meta.FreeListTotalPages
		postMeta.DynamicReadCompatFlags = page0Meta.DynamicReadCompatFlags
		postMeta.DynamicWriteCompatFlags = page0Meta.DynamicWriteCompatFlags
	}
	postMeta.TotalPages = dbTotalPages
	postMeta.EncryptedPageWrites = max(priorMeta.EncryptedPageWrites, encWrites)
	if !validCommittedMetaBounds(postMeta) {
		return page.SuperblockMeta{}, false, false
	}
	return postMeta, false, true
}

func validCommittedMetaBounds(m page.SuperblockMeta) bool {
	if m.TotalPages == 0 {
		return false
	}
	if m.SchemaRootPageID != 0 && uint32(m.SchemaRootPageID) >= m.TotalPages {
		return false
	}
	if m.FreeListHead != 0 && uint32(m.FreeListHead) >= m.TotalPages {
		return false
	}
	if (m.FreeListHead == 0) != (m.FreeListTotalPages == 0) || m.FreeListTotalPages >= m.TotalPages {
		return false
	}
	return true
}

func dedupActiveVersions(frames []walFrameRec) []WALPageVersion {
	if len(frames) == 0 {
		return nil
	}
	latest := make(map[page.ID]WALPageVersion, len(frames))
	order := make([]page.ID, 0, len(frames))
	for i := range frames {
		f := &frames[i]
		if f.pageID == page.SuperblockPageID || f.pageID > page.MaxPageID {
			continue
		}
		prev, exists := latest[f.pageID]
		if !exists {
			order = append(order, f.pageID)
		}
		if !exists || f.lsn >= prev.LSN {
			latest[f.pageID] = WALPageVersion{
				PageID:    f.pageID,
				LSN:       f.lsn,
				WALOffset: f.walOffset,
			}
		}
	}
	versions := make([]WALPageVersion, 0, len(order))
	for _, id := range order {
		versions = append(versions, latest[id])
	}
	return versions
}

func walFrameHeaderCRC(hdr []byte) uint32 {
	return binary.LittleEndian.Uint32(hdr[44:48])
}
