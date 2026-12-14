package pager

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

// InspectOptions configures offline read-only forensic inspection of a database file.
type InspectOptions struct {
	FS            vfs.FS
	EncryptionKey []byte
	RawBase       bool
	BaseOnly      bool
}

// HeaderInspectReport summarizes Page 0 superblock inspection results.
type HeaderInspectReport struct {
	FileSizeBytes  int64
	FromVacuumTemp bool
	Superblock     page.SuperblockInspect
}

// WALHeaderSlotInspect describes one 48-byte ping-pong header slot in <db>-wal.
type WALHeaderSlotInspect struct {
	SlotIndex         int
	Valid             bool
	Error             string
	Flags             uint32
	WALGeneration     uint64
	BaseCheckpointLSN uint64
}

// WALInspectReport summarizes read-only structural and TxDigest inspection of <db>-wal.
type WALInspectReport struct {
	Exists              bool
	SizeBytes           int64
	FromVacuumTemp      bool
	HeaderSlots         [2]WALHeaderSlotInspect
	ActiveWALGeneration uint64
	BaseWALGeneration   uint64
	StaleGeneration     bool
	TotalFrames         int
	CommittedTxCount    int
	CommittedPageFrames int
	AbortedTxCount      int
	UncommittedFrames   int
	TornTailOffset      int64
	MaxCommittedLSN     uint64
	KeylessWarning      string
	Errors              []string
}

// PageInspectReport summarizes one non-superblock page resolved from WAL or base image.
type PageInspectReport struct {
	Source         string
	FromVacuumTemp bool
	WALOffset      int64
	WALLSN         uint64
	Page           page.BufferInspect
}

// FreeListTrunkInspect summarizes one freelist trunk page encountered along FreeListHead.
type FreeListTrunkInspect struct {
	PageID     page.ID
	NextTrunk  page.ID
	EntryCount uint32
	Source     string
}

// FreelistInspectReport summarizes walking the Format v1 freelist trunk chain.
type FreelistInspectReport struct {
	FromVacuumTemp     bool
	Source             string
	FreeListHead       page.ID
	FreeListTotalPages uint32
	CountedFreePages   uint32
	TrunkCount         int
	Trunks             []FreeListTrunkInspect
	MatchesMetaTotal   bool
	Issues             []string
}

const keylessWALWarningMsg = "encrypted database inspected without key: Page 0 WALGeneration/CheckpointLSN and " +
	"PageID 0 WAL frames cannot be unsealed to detect stale earlier-generation WALs"

type inspectSession struct {
	fsys           vfs.FS
	dbPath         string
	lockFile       vfs.File
	baseFile       vfs.File
	baseSize       int64
	fromVacuumTemp bool
	sb             page.SuperblockInspect
	cipher         *page.Cipher
}

func openInspectBase(fsys vfs.FS, dbPath string, opts InspectOptions) (*inspectSession, error) {
	if dbPath == "" || dbPath == ":memory:" {
		return nil, fmt.Errorf("%w: offline inspect requires a database file path", vfs.ErrInvalidOptions)
	}
	if fsys == nil {
		fsys = vfs.NewOSFS()
	}

	lockFile, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		return nil, wrapLockError(dbPath, err)
	}

	sess := &inspectSession{
		fsys:     fsys,
		dbPath:   dbPath,
		lockFile: lockFile,
		baseFile: lockFile,
	}

	if !opts.RawBase {
		tmpPath := dbPath + VacuumTmpSuffix
		tmpFile, terr := fsys.Open(tmpPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
		if terr == nil {
			tmpSz, serr := tmpFile.Size()
			if serr != nil {
				_ = tmpFile.Close()
				sess.close()
				return nil, serr
			}
			if tmpSz >= page.PageSize {
				sess.baseFile = tmpFile
				sess.baseSize = tmpSz
				sess.fromVacuumTemp = true
			} else {
				_ = tmpFile.Close()
			}
		} else if !errors.Is(terr, vfs.ErrNotExist) {
			sess.close()
			return nil, terr
		}
	}

	if !sess.fromVacuumTemp {
		dbSz, serr := sess.baseFile.Size()
		if serr != nil {
			sess.close()
			return nil, serr
		}
		sess.baseSize = dbSz
	}

	if sess.baseSize < page.PageSize {
		sess.close()
		return nil, page.ErrCorruptSuperblock
	}

	var page0Buf page.Buffer
	if rerr := readFullAt(sess.baseFile, page0Buf[:], 0); rerr != nil {
		sess.close()
		if errors.Is(rerr, io.EOF) {
			return nil, page.ErrCorruptSuperblock
		}
		return nil, rerr
	}

	sbInspect, cipher, sbErr := page.InspectSuperblock(&page0Buf, opts.EncryptionKey)
	sess.sb = sbInspect
	sess.cipher = cipher
	if sbErr != nil {
		return sess, sbErr
	}
	return sess, nil
}

func (s *inspectSession) close() {
	if s == nil {
		return
	}
	if s.baseFile != nil && s.baseFile != s.lockFile {
		_ = s.baseFile.Close()
	}
	if s.lockFile != nil {
		_ = s.lockFile.Unlock()
		_ = s.lockFile.Close()
	}
}

type committedWALPage struct {
	walOffset int64
	lsn       uint64
}

type walInspectScan struct {
	report              WALInspectReport
	walFile             vfs.File
	committedPages      map[page.ID]committedWALPage
	latestEncWrites     uint64
	priorMeta           page.SuperblockMeta
	hasPriorMeta        bool
	lastValidCommitLSN  uint64
	sawCheckpointAnchor bool
}

func (w *walInspectScan) close() {
	if w != nil && w.walFile != nil {
		_ = w.walFile.Close()
	}
}

type inspectFrameRec struct {
	pageID     page.ID
	lsn        uint64
	walOffset  int64
	hdrCRC     uint32
	payloadCRC uint32
	page0Buf   *page.Buffer
}

func scanWALForInspect(sess *inspectSession) (*walInspectScan, error) {
	rep := WALInspectReport{
		FromVacuumTemp: sess.fromVacuumTemp,
	}
	if sess.sb.Decrypted && sess.sb.ActiveMeta != nil {
		rep.BaseWALGeneration = sess.sb.ActiveMeta.WALGeneration
	}
	if sess.sb.Encrypted && !sess.sb.Decrypted {
		rep.KeylessWarning = keylessWALWarningMsg
	}

	walFile, err := sess.fsys.Open(sess.dbPath+"-wal", vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return &walInspectScan{report: rep}, nil
		}
		return nil, err
	}
	walSize, err := walFile.Size()
	if err != nil {
		_ = walFile.Close()
		return nil, err
	}
	rep.Exists = true
	rep.SizeBytes = walSize

	scan := &walInspectScan{
		report:         rep,
		walFile:        walFile,
		committedPages: make(map[page.ID]committedWALPage),
	}
	if sess.sb.Decrypted && sess.sb.ActiveMeta != nil {
		scan.priorMeta = *sess.sb.ActiveMeta
		scan.hasPriorMeta = true
	}

	hdrBytes, err := readPrefixUpTo(walFile, min(walSize, int64(WALHeaderSize)))
	if err != nil {
		// Forensic WAL report surfaces header read error in scan.report.Errors.
		scan.report.Errors = append(scan.report.Errors, err.Error())
		return scan, nil
	}

	activeHdr, found, hdrErr := decodeWALInspectHeaders(hdrBytes, &sess.sb, &scan.report)
	if hdrErr != nil {
		scan.report.Errors = append(scan.report.Errors, hdrErr.Error())
		return scan, nil
	}
	if !found {
		if walSize > WALHeaderSize {
			scan.report.Errors = append(scan.report.Errors, ErrCorruptWAL.Error())
		}
		return scan, nil
	}
	scan.report.ActiveWALGeneration = activeHdr.WALGeneration
	if sess.sb.Decrypted && sess.sb.ActiveMeta != nil {
		switch {
		case activeHdr.WALGeneration < sess.sb.ActiveMeta.WALGeneration:
			scan.report.StaleGeneration = true
			return scan, nil
		case activeHdr.WALGeneration > sess.sb.ActiveMeta.WALGeneration:
			scan.report.Errors = append(scan.report.Errors, ErrWALMismatch.Error())
			return scan, nil
		}
		if activeHdr.BaseCheckpointLSN > sess.sb.ActiveMeta.CheckpointLSN {
			scan.report.Errors = append(scan.report.Errors, ErrCorruptWAL.Error())
			return scan, nil
		}
	}
	scan.lastValidCommitLSN = activeHdr.BaseCheckpointLSN
	if walSize > WALHeaderSize {
		scanWALFramesForInspect(scan, walSize, activeHdr, &sess.sb, sess.cipher)
	}
	if sess.sb.Decrypted && sess.sb.ActiveMeta != nil {
		if scan.lastValidCommitLSN < sess.sb.ActiveMeta.CheckpointLSN ||
			(activeHdr.BaseCheckpointLSN < sess.sb.ActiveMeta.CheckpointLSN && !scan.sawCheckpointAnchor) {
			scan.report.Errors = append(scan.report.Errors, ErrCorruptWAL.Error())
		}
	}
	return scan, nil
}

func decodeWALInspectHeaders(
	hdrBytes []byte,
	sb *page.SuperblockInspect,
	rep *WALInspectReport,
) (page.WALHeaderSlot, bool, error) {
	offs := [2]int{0, page.WALHeaderSlot1Off}
	var valid [2]page.WALHeaderSlot
	var ok [2]bool
	var fatalErr error

	for i, off := range offs {
		rep.HeaderSlots[i].SlotIndex = i
		if len(hdrBytes) < off+page.WALHeaderSlotSize {
			rep.HeaderSlots[i].Error = ErrCorruptWAL.Error()
			continue
		}
		slot, err := page.DecodeWALHeaderSlot(hdrBytes[off:off+page.WALHeaderSlotSize], i)
		if err != nil {
			rep.HeaderSlots[i].Error = err.Error()
			if fatalErr == nil && errors.Is(err, page.ErrUnsupportedFormat) {
				fatalErr = err
			}
			continue
		}
		if slot.DBSalt != sb.DBSalt || slot.Encrypted() != sb.Encrypted {
			rep.HeaderSlots[i].Error = ErrWALMismatch.Error()
			if fatalErr == nil {
				fatalErr = ErrWALMismatch
			}
			continue
		}
		rep.HeaderSlots[i].Valid = true
		rep.HeaderSlots[i].Flags = slot.Flags
		rep.HeaderSlots[i].WALGeneration = slot.WALGeneration
		rep.HeaderSlots[i].BaseCheckpointLSN = slot.BaseCheckpointLSN
		valid[i] = slot
		ok[i] = true
	}

	if fatalErr != nil {
		return page.WALHeaderSlot{}, false, fatalErr
	}

	switch {
	case ok[0] && ok[1]:
		if valid[1].WALGeneration > valid[0].WALGeneration {
			return valid[1], true, nil
		}
		return valid[0], true, nil
	case ok[0]:
		return valid[0], true, nil
	case ok[1]:
		return valid[1], true, nil
	default:
		return page.WALHeaderSlot{}, false, nil
	}
}

func scanWALFramesForInspect(
	scan *walInspectScan,
	walSize int64,
	hdr page.WALHeaderSlot,
	sb *page.SuperblockInspect,
	cipher *page.Cipher,
) {
	var hdrBuf [WALFrameHeaderSize]byte
	var pageBuf page.Buffer
	off := int64(WALHeaderSize)
	expectedLSN := hdr.BaseCheckpointLSN + 1
	var activeTxID, txStartLSN, maxSeenTxID uint64
	var activeFrames []inspectFrameRec

	for off < walSize {
		if err := readFullAt(scan.walFile, hdrBuf[:], off); err != nil {
			scan.report.TornTailOffset = off
			if !errors.Is(err, io.EOF) {
				scan.report.Errors = append(scan.report.Errors, err.Error())
			}
			break
		}
		fh, err := page.DecodeWALFrameHeader(hdrBuf[:], sb.DBSalt, hdr.WALGeneration)
		if err != nil || fh.LSN != expectedLSN {
			scan.report.TornTailOffset = off
			if err != nil {
				scan.report.Errors = append(scan.report.Errors, err.Error())
			} else {
				scan.report.Errors = append(
					scan.report.Errors,
					fmt.Sprintf("unexpected LSN %d at offset %d (want %d)", fh.LSN, off, expectedLSN),
				)
			}
			break
		}
		if !advanceInspectTxState(fh, &activeTxID, &txStartLSN, &maxSeenTxID, &activeFrames) {
			scan.report.TornTailOffset = off
			scan.report.Errors = append(scan.report.Errors, fmt.Sprintf("invalid tx transition at offset %d", off))
			break
		}

		switch fh.Type {
		case page.FramePage:
			if rerr := readFullAt(scan.walFile, pageBuf[:], off+WALFrameHeaderSize); rerr != nil {
				scan.report.TornTailOffset = off
				if !errors.Is(rerr, io.EOF) {
					scan.report.Errors = append(scan.report.Errors, rerr.Error())
				}
				scan.report.UncommittedFrames = len(activeFrames)
				return
			}
			payloadCRC := page.WALPayloadCRC32C(sb.DBSalt, hdr.WALGeneration, &pageBuf)
			if payloadCRC != fh.PayloadCRC32C {
				scan.report.TornTailOffset = off
				scan.report.Errors = append(scan.report.Errors, fmt.Sprintf("payload CRC mismatch at offset %d", off))
				scan.report.UncommittedFrames = len(activeFrames)
				return
			}
			var p0Copy *page.Buffer
			if fh.PageID == page.SuperblockPageID {
				cp := pageBuf
				p0Copy = &cp
			}
			activeFrames = append(activeFrames, inspectFrameRec{
				pageID:     fh.PageID,
				lsn:        fh.LSN,
				walOffset:  off,
				hdrCRC:     fh.HeaderCRC32C,
				payloadCRC: fh.PayloadCRC32C,
				page0Buf:   p0Copy,
			})
			scan.report.TotalFrames++
			expectedLSN++
			off += WALFrameHeaderSize + page.PageSize

		case page.FrameRollbackTo:
			minTarget := max(hdr.BaseCheckpointLSN, txStartLSN-1)
			if fh.Aux64 < minTarget || fh.Aux64 >= fh.LSN {
				scan.report.TornTailOffset = off
				scan.report.Errors = append(scan.report.Errors, fmt.Sprintf("invalid rollback LSN at offset %d", off))
				scan.report.UncommittedFrames = len(activeFrames)
				return
			}
			for len(activeFrames) > 0 && activeFrames[len(activeFrames)-1].lsn > fh.Aux64 {
				activeFrames = activeFrames[:len(activeFrames)-1]
			}
			scan.report.TotalFrames++
			expectedLSN++
			off += WALFrameHeaderSize

		case page.FrameAbort:
			activeTxID = 0
			activeFrames = activeFrames[:0]
			scan.report.TotalFrames++
			scan.report.AbortedTxCount++
			expectedLSN++
			off += WALFrameHeaderSize

		case page.FrameCommit:
			if !applyInspectCommit(scan, fh, activeFrames, sb, cipher) {
				scan.report.TornTailOffset = off
				scan.report.Errors = append(scan.report.Errors, fmt.Sprintf("invalid commit frame at offset %d", off))
				scan.report.UncommittedFrames = len(activeFrames)
				return
			}
			activeTxID = 0
			activeFrames = activeFrames[:0]
			scan.report.TotalFrames++
			expectedLSN++
			off += WALFrameHeaderSize
		}
	}
	scan.report.UncommittedFrames = len(activeFrames)
}

func advanceInspectTxState(
	fh page.WALFrameHeader,
	activeTxID, txStartLSN, maxSeenTxID *uint64,
	activeFrames *[]inspectFrameRec,
) bool {
	if *activeTxID == 0 {
		if fh.Type == page.FrameRollbackTo || fh.Type == page.FrameAbort || fh.TxID <= *maxSeenTxID {
			return false
		}
		*activeTxID = fh.TxID
		*maxSeenTxID = fh.TxID
		*txStartLSN = fh.LSN
		*activeFrames = (*activeFrames)[:0]
		return true
	}
	if fh.TxID != *activeTxID {
		if fh.TxID <= *maxSeenTxID || (fh.Type != page.FramePage && fh.Type != page.FrameCommit) {
			return false
		}
		*activeTxID = fh.TxID
		*maxSeenTxID = fh.TxID
		*txStartLSN = fh.LSN
		*activeFrames = (*activeFrames)[:0]
	}
	return true
}

func applyInspectCommit(
	scan *walInspectScan,
	fh page.WALFrameHeader,
	activeFrames []inspectFrameRec,
	sb *page.SuperblockInspect,
	cipher *page.Cipher,
) bool {
	var digest page.TxDigest
	var lastPage0 *page.Buffer
	for i := range activeFrames {
		f := &activeFrames[i]
		if uint32(f.pageID) >= fh.DBTotalPages {
			return false
		}
		digest.WriteFrame(f.walOffset, f.hdrCRC, f.payloadCRC)
		if f.pageID == page.SuperblockPageID && f.page0Buf != nil {
			lastPage0 = f.page0Buf
		}
	}
	if fh.DBTotalPages == 0 || digest.Sum32() != fh.TxDigest {
		return false
	}
	if !sb.Encrypted {
		if fh.Aux64 != 0 {
			return false
		}
	} else if fh.Aux64 == 0 || fh.Aux64 > page.MaxEncryptedPageWrites || fh.Aux64 < scan.latestEncWrites {
		return false
	}
	var page0Meta page.SuperblockMeta
	hasPage0 := false
	if lastPage0 != nil {
		if !bytes.Equal(lastPage0[:page.SuperblockPrefixLen], sb.RawPrefix[:]) {
			return false
		}
		if sb.Decrypted {
			m, err := page.InspectWALPage0(lastPage0, sb.RawPrefix, sb.WriteCompatFlags, cipher)
			if err != nil {
				return false
			}
			page0Meta = m
			hasPage0 = true
		}
	}
	if scan.hasPriorMeta && sb.ActiveMeta != nil {
		postMeta, isAnchor, ok := applyCommittedMeta(
			*sb.ActiveMeta,
			scan.priorMeta,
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
			scan.sawCheckpointAnchor = true
		}
		scan.priorMeta = postMeta
	} else if sb.ActiveMeta != nil && fh.LSN == sb.ActiveMeta.CheckpointLSN &&
		fh.DBTotalPages == sb.ActiveMeta.TotalPages {
		scan.sawCheckpointAnchor = true
	}
	scan.lastValidCommitLSN = fh.LSN

	recordPages := !scan.hasPriorMeta || sb.ActiveMeta == nil || fh.LSN > sb.ActiveMeta.CheckpointLSN
	for i := range activeFrames {
		f := &activeFrames[i]
		if recordPages {
			if f.pageID != page.SuperblockPageID {
				scan.committedPages[f.pageID] = committedWALPage{
					walOffset: f.walOffset,
					lsn:       f.lsn,
				}
			}
		}
		scan.report.CommittedPageFrames++
	}
	scan.report.CommittedTxCount++
	scan.report.MaxCommittedLSN = fh.LSN
	scan.latestEncWrites = fh.Aux64
	return true
}

// InspectHeader inspects Page 0 of dbPath strictly read-only without WAL replay or mutation.
func InspectHeader(fsys vfs.FS, dbPath string, opts InspectOptions) (HeaderInspectReport, error) {
	sess, err := openInspectBase(fsys, dbPath, opts)
	if sess == nil {
		return HeaderInspectReport{}, err
	}
	defer sess.close()
	return HeaderInspectReport{
		FileSizeBytes:  sess.baseSize,
		FromVacuumTemp: sess.fromVacuumTemp,
		Superblock:     sess.sb,
	}, err
}

// InspectWAL inspects <db>-wal headers, frames, and TxDigests strictly read-only.
func InspectWAL(fsys vfs.FS, dbPath string, opts InspectOptions) (WALInspectReport, error) {
	sess, err := openInspectBase(fsys, dbPath, opts)
	if sess != nil {
		defer sess.close()
	}
	if err != nil {
		return WALInspectReport{}, err
	}
	scan, err := scanWALForInspect(sess)
	if scan != nil {
		defer scan.close()
	}
	if err != nil {
		return WALInspectReport{}, err
	}
	return scan.report, nil
}

// InspectPage inspects pageID in dbPath strictly read-only, resolving committed WAL frames by
// default unless opts.BaseOnly or an active .vacuum-tmp image is used. Page 0 is rejected.
func InspectPage(fsys vfs.FS, dbPath string, pageID page.ID, opts InspectOptions) (PageInspectReport, error) {
	if pageID == page.SuperblockPageID {
		return PageInspectReport{}, fmt.Errorf(
			"%w: page 0 is the superblock; use inspect header",
			page.ErrInvalidPageID,
		)
	}
	if pageID > page.MaxPageID {
		return PageInspectReport{}, page.ErrInvalidPageID
	}

	sess, err := openInspectBase(fsys, dbPath, opts)
	if sess != nil {
		defer sess.close()
	}
	if err != nil {
		return PageInspectReport{}, err
	}

	var scan *walInspectScan
	if !opts.BaseOnly && !sess.fromVacuumTemp {
		scan, err = scanWALForInspect(sess)
		if scan != nil {
			defer scan.close()
		}
		if err != nil {
			return PageInspectReport{}, err
		}
	}

	var buf page.Buffer
	rep := PageInspectReport{
		FromVacuumTemp: sess.fromVacuumTemp,
		Source:         "base",
	}

	if scan != nil && !scan.report.StaleGeneration {
		if loc, ok := scan.committedPages[pageID]; ok {
			if rerr := readFullAt(scan.walFile, buf[:], loc.walOffset+WALFrameHeaderSize); rerr != nil {
				if errors.Is(rerr, io.EOF) {
					return PageInspectReport{}, ErrCorruptWAL
				}
				return PageInspectReport{}, rerr
			}
			rep.Source = "wal"
			rep.WALOffset = loc.walOffset
			rep.WALLSN = loc.lsn
			pInspect, perr := page.InspectPageBuffer(
				&buf, pageID, sess.sb.DBSalt, sess.sb.ReservedBytesPerPage, sess.sb.Encrypted, sess.cipher,
			)
			if perr != nil {
				return PageInspectReport{}, perr
			}
			rep.Page = pInspect
			return rep, nil
		}
	}

	maxPages := uint64(sess.baseSize / page.PageSize)
	if sess.sb.Decrypted && sess.sb.ActiveMeta != nil {
		maxPages = uint64(sess.sb.ActiveMeta.TotalPages)
	}
	if uint64(pageID) >= maxPages {
		return PageInspectReport{}, fmt.Errorf(
			"%w: page %d out of range [1, %d)",
			page.ErrInvalidPageID,
			pageID,
			maxPages,
		)
	}

	if rerr := readFullAt(sess.baseFile, buf[:], int64(pageID)*page.PageSize); rerr != nil {
		if errors.Is(rerr, io.EOF) {
			return PageInspectReport{}, page.ErrCorruptPage
		}
		return PageInspectReport{}, rerr
	}
	pInspect, perr := page.InspectPageBuffer(
		&buf, pageID, sess.sb.DBSalt, sess.sb.ReservedBytesPerPage, sess.sb.Encrypted, sess.cipher,
	)
	if perr != nil {
		return PageInspectReport{}, perr
	}
	rep.Page = pInspect
	return rep, nil
}

// InspectFreelist walks the Format v1 freelist trunk chain strictly read-only, rejecting encrypted
// databases when no valid encryption key is provided.
func InspectFreelist(fsys vfs.FS, dbPath string, opts InspectOptions) (FreelistInspectReport, error) {
	sess, err := openInspectBase(fsys, dbPath, opts)
	if sess != nil {
		defer sess.close()
	}
	if err != nil {
		return FreelistInspectReport{}, err
	}
	if sess.sb.Encrypted && !sess.sb.Decrypted {
		return FreelistInspectReport{}, page.ErrInvalidKey
	}
	if sess.sb.ActiveMeta == nil {
		return FreelistInspectReport{}, page.ErrCorruptSuperblock
	}

	meta := *sess.sb.ActiveMeta
	source := "base"
	var scan *walInspectScan
	if !opts.BaseOnly && !sess.fromVacuumTemp {
		scan, err = scanWALForInspect(sess)
		if scan != nil {
			defer scan.close()
		}
		if err != nil {
			return FreelistInspectReport{}, err
		}
		if scan != nil && !scan.report.StaleGeneration && scan.hasPriorMeta &&
			scan.lastValidCommitLSN > meta.CheckpointLSN {
			meta = scan.priorMeta
			source = "wal"
		}
	}

	rep := FreelistInspectReport{
		FromVacuumTemp:     sess.fromVacuumTemp,
		Source:             source,
		FreeListHead:       meta.FreeListHead,
		FreeListTotalPages: meta.FreeListTotalPages,
	}

	usable, err := page.UsableSize(sess.sb.ReservedBytesPerPage, sess.sb.Encrypted)
	if err != nil {
		return FreelistInspectReport{}, err
	}

	seen := make(map[page.ID]struct{})
	curr := meta.FreeListHead
	for curr != 0 {
		if _, dup := seen[curr]; dup {
			rep.Issues = append(rep.Issues, fmt.Sprintf("freelist trunk cycle at page %d", curr))
			break
		}
		seen[curr] = struct{}{}
		if curr == page.SuperblockPageID || uint32(curr) >= meta.TotalPages {
			rep.Issues = append(
				rep.Issues,
				fmt.Sprintf("freelist trunk page %d out of bounds [1, %d)", curr, meta.TotalPages),
			)
			break
		}

		rawBuf, srcLabel, rerr := readInspectRawPage(sess, scan, curr)
		if rerr != nil {
			rep.Issues = append(rep.Issues, fmt.Sprintf("read trunk page %d: %v", curr, rerr))
			break
		}
		var plain page.Buffer
		if oerr := page.OpenPage(&plain, &rawBuf, curr, sess.sb.DBSalt, usable, sess.cipher); oerr != nil {
			rep.Issues = append(rep.Issues, fmt.Sprintf("verify trunk page %d: %v", curr, oerr))
			break
		}
		nextTrunk, entryCount, herr := page.ReadFreeListTrunkHeader(plain[:usable])
		if herr != nil {
			rep.Issues = append(rep.Issues, fmt.Sprintf("decode trunk header page %d: %v", curr, herr))
			break
		}
		for i := range entryCount {
			eid, eerr := page.ReadFreeListTrunkEntry(plain[:usable], i)
			if eerr != nil {
				rep.Issues = append(rep.Issues, fmt.Sprintf("trunk page %d entry %d: %v", curr, i, eerr))
				break
			}
			if eid == page.SuperblockPageID || uint32(eid) >= meta.TotalPages {
				rep.Issues = append(
					rep.Issues,
					fmt.Sprintf("trunk page %d entry %d page %d out of bounds", curr, i, eid),
				)
			}
		}

		rep.Trunks = append(rep.Trunks, FreeListTrunkInspect{
			PageID:     curr,
			NextTrunk:  nextTrunk,
			EntryCount: entryCount,
			Source:     srcLabel,
		})
		rep.TrunkCount++
		rep.CountedFreePages += 1 + entryCount
		curr = nextTrunk
	}

	rep.MatchesMetaTotal = len(rep.Issues) == 0 && rep.CountedFreePages == rep.FreeListTotalPages
	return rep, nil
}

func readInspectRawPage(sess *inspectSession, scan *walInspectScan, id page.ID) (page.Buffer, string, error) {
	var buf page.Buffer
	if scan != nil && !scan.report.StaleGeneration {
		if loc, ok := scan.committedPages[id]; ok {
			if err := readFullAt(scan.walFile, buf[:], loc.walOffset+WALFrameHeaderSize); err != nil {
				return buf, "", err
			}
			return buf, "wal", nil
		}
	}
	if err := readFullAt(sess.baseFile, buf[:], int64(id)*page.PageSize); err != nil {
		return buf, "", err
	}
	return buf, "base", nil
}
