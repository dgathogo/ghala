package pager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"runtime/trace"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

const (
	checkpointBatchPages = 16
	walFrameStride       = WALFrameHeaderSize + page.PageSize
)

func acquireSem(ctx context.Context, sem chan struct{}) error {
	if ctx != nil {
		select {
		case sem <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	sem <- struct{}{}
	return nil
}

func tryAcquireSem(sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// Checkpoint flushes committed WAL frames into the base database file and, in
// CheckpointRestart mode, drains active readers and resets the WAL generation.
func (p *Pager) Checkpoint(ctx context.Context, mode CheckpointMode) (CheckpointResult, error) {
	result := CheckpointResult{Mode: mode}
	if err := checkContext(ctx); err != nil {
		return result, err
	}

	p.stateMu.RLock()
	closed := p.closed || p.closing
	readOnly := p.readOnly
	broken := p.brokenErr
	p.stateMu.RUnlock()

	if closed {
		return result, ErrClosed
	}
	if readOnly {
		return result, ErrReadOnly
	}
	if broken != nil {
		return result, broken
	}
	if !mode.Valid() {
		return result, fmt.Errorf("%w: invalid checkpoint mode %d", vfs.ErrInvalidOptions, mode)
	}

	if err := acquireSem(ctx, p.ckptSem); err != nil {
		return result, err
	}
	defer func() { <-p.ckptSem }()

	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return result, ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return result, err
	}
	prevBaseCkptLSN := p.diskMeta.CheckpointLSN
	result.WALGeneration = p.walGen
	result.WALSizeBytes = p.walSizeBytes.Load()
	p.stateMu.RUnlock()

	safeLSN, flushed, sync1Dur, err := p.runCheckpointStage1WithSync(ctx)
	result.SafeCommitLSN = safeLSN
	result.PagesCheckpointed += flushed
	result.SyncDuration += sync1Dur
	result.WALSizeBytes = p.walSizeBytes.Load()
	if err != nil {
		return result, err
	}

	if mode == CheckpointPassive {
		if result.SafeCommitLSN > prevBaseCkptLSN {
			p.checkpointsCompleted.Add(1)
		}
		p.stateMu.RLock()
		latestCommitted, _ := p.walIndex.LatestSnapshot()
		readers := p.activeReaders.Load()
		var (
			oldestLSN       uint64
			oldestStartedAt time.Time
			hasOldest       bool
		)
		if readers > 0 && result.SafeCommitLSN < latestCommitted {
			oldestLSN, oldestStartedAt, hasOldest = p.extractBlockedReaderLocked(readers)
		}
		p.stateMu.RUnlock()
		if hasOldest {
			result.BlockedByReaderLSN = oldestLSN
			if p.logger != nil && p.logger.Enabled(ctx, slog.LevelWarn) {
				p.logBlockedReaderIfStalled(ctx, oldestLSN, oldestStartedAt, readers)
			}
		}
		return result, nil
	}

	if err := acquireSem(ctx, p.writeSem); err != nil {
		return result, err
	}

	for {
		p.stateMu.Lock()
		if p.closed || p.closing {
			p.stateMu.Unlock()
			<-p.writeSem
			return result, ErrClosed
		}
		if p.brokenErr != nil {
			err := p.brokenErr
			p.stateMu.Unlock()
			<-p.writeSem
			return result, err
		}

		baseCkpt := p.walIndex.BaseCheckpointLSN()
		latestCommitted, _ := p.walIndex.LatestSnapshot()
		readers := p.activeReaders.Load()
		needCatchUp := baseCkpt < latestCommitted &&
			(readers == 0 || (p.readerHead != nil && p.readerHead.snapshotLSN > baseCkpt))
		if needCatchUp {
			p.stateMu.Unlock()
			sLSN, catchFlushed, catchSyncDur, err := p.runCheckpointStage1WithSync(ctx)
			result.PagesCheckpointed += catchFlushed
			result.SyncDuration += catchSyncDur
			result.WALSizeBytes = p.walSizeBytes.Load()
			if err != nil {
				<-p.writeSem
				return result, err
			}
			result.SafeCommitLSN = sLSN
			continue
		}

		if readers > 0 {
			oldestLSN, oldestStartedAt, hasOldest := p.extractBlockedReaderLocked(readers)
			ch := p.readersZeroCh
			p.stateMu.Unlock()
			if hasOldest {
				result.BlockedByReaderLSN = oldestLSN
				p.logBlockedReaderIfStalled(ctx, oldestLSN, oldestStartedAt, readers)
			}
			if ctx != nil {
				select {
				case <-ch:
				case <-ctx.Done():
					<-p.writeSem
					return result, ctx.Err()
				}
			} else {
				<-ch
			}
			continue
		}

		p.stateMu.Unlock()
		break
	}

	preResetWAL := p.walSizeBytes.Load()
	newGen, walReset, resetLSN, sync2Dur, err := p.executeStage2ResetWithSync(ctx)
	<-p.writeSem
	result.SyncDuration += sync2Dur
	if err != nil {
		return result, err
	}
	result.SafeCommitLSN = resetLSN
	result.WALReset = walReset
	if walReset && preResetWAL > WALHeaderSize {
		result.WALResetBytes = preResetWAL - WALHeaderSize
	}
	result.WALGeneration = newGen
	result.WALSizeBytes = p.walSizeBytes.Load()

	if result.SafeCommitLSN > prevBaseCkptLSN || result.WALReset {
		p.checkpointsCompleted.Add(1)
	}
	return result, nil
}

func (p *Pager) runCheckpointStage1(ctx context.Context) (uint64, uint32, error) {
	safeLSN, flushed, _, err := p.runCheckpointStage1WithSync(ctx)
	return safeLSN, flushed, err
}

func (p *Pager) runCheckpointStage1WithSync(ctx context.Context) (uint64, uint32, time.Duration, error) {
	if trace.IsEnabled() {
		defer trace.StartRegion(traceCtx(ctx), "ghala.checkpoint_stage1").End()
	}
	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return 0, 0, 0, ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return 0, 0, 0, err
	}

	baseCkpt := p.walIndex.BaseCheckpointLSN()
	latestCommitted, _ := p.walIndex.LatestSnapshot()
	targetLSN := latestCommitted
	if p.readerHead != nil && p.readerHead.snapshotLSN < targetLSN {
		targetLSN = p.readerHead.snapshotLSN
	}
	safeLSN, safeMeta := p.walIndex.SelectSafeCheckpoint(targetLSN)
	if safeLSN <= baseCkpt {
		p.stateMu.RUnlock()
		return baseCkpt, 0, 0, nil
	}

	dirtyPages := p.walIndex.CollectDirtyPages(safeLSN)
	diskMeta := p.diskMeta
	walGen := p.walGen
	dbSalt := p.sb.DBSalt
	p.stateMu.RUnlock()

	if diskMeta.MetaSeq >= math.MaxUint64-1 {
		return baseCkpt, 0, 0, ErrCounterExhausted
	}

	// Mandatory WAL media barrier before touching the base database file.
	syncStart := p.nowFn()
	if err := p.walFile.Sync(vfs.SyncFull); err != nil {
		return baseCkpt, 0, p.nowFn().Sub(syncStart), err
	}
	totalSync := p.nowFn().Sub(syncStart)

	if len(dirtyPages) > 0 {
		needReadBytes := checkpointBatchPages * walFrameStride
		if cap(p.ckptReadBuf) < needReadBytes {
			p.ckptReadBuf = make([]byte, needReadBytes)
		} else {
			p.ckptReadBuf = p.ckptReadBuf[:needReadBytes]
		}
		needWriteBytes := checkpointBatchPages * page.PageSize
		if cap(p.ckptWriteBuf) < needWriteBytes {
			p.ckptWriteBuf = make([]byte, needWriteBytes)
		} else {
			p.ckptWriteBuf = p.ckptWriteBuf[:needWriteBytes]
		}
	}

	for start := 0; start < len(dirtyPages); {
		if err := checkContext(ctx); err != nil {
			return baseCkpt, 0, totalSync, err
		}
		end := start + 1
		for end < len(dirtyPages) &&
			end-start < checkpointBatchPages &&
			dirtyPages[end].PageID == dirtyPages[end-1].PageID+1 {
			end++
		}
		run := dirtyPages[start:end]

		for subStart := 0; subStart < len(run); {
			subEnd := subStart + 1
			for subEnd < len(run) &&
				run[subEnd].WALOffset == run[subEnd-1].WALOffset+walFrameStride {
				subEnd++
			}
			subLen := subEnd - subStart
			readSlice := p.ckptReadBuf[:subLen*walFrameStride]
			if err := readFullAt(p.walFile, readSlice, run[subStart].WALOffset); err != nil {
				if errors.Is(err, io.EOF) {
					return baseCkpt, 0, totalSync, ErrCorruptWAL
				}
				return baseCkpt, 0, totalSync, err
			}
			for k := range subLen {
				dp := run[subStart+k]
				frame := readSlice[k*walFrameStride : (k+1)*walFrameStride]
				fh, err := page.DecodeWALFrameHeader(frame[:WALFrameHeaderSize], dbSalt, walGen)
				if err != nil || fh.Type != page.FramePage || fh.PageID != dp.PageID || fh.LSN != dp.LSN {
					return baseCkpt, 0, totalSync, ErrCorruptWAL
				}
				gotPayloadCRC := page.WALPayloadCRC32C(
					dbSalt,
					walGen,
					(*page.Buffer)(frame[WALFrameHeaderSize:]),
				)
				if gotPayloadCRC != fh.PayloadCRC32C {
					return baseCkpt, 0, totalSync, ErrCorruptWAL
				}
				dstOff := (subStart + k) * page.PageSize
				copy(p.ckptWriteBuf[dstOff:dstOff+page.PageSize], frame[WALFrameHeaderSize:])
			}
			subStart = subEnd
		}

		if err := writeFullAt(
			p.dbFile,
			p.ckptWriteBuf[:len(run)*page.PageSize],
			int64(run[0].PageID)*page.PageSize,
		); err != nil {
			return baseCkpt, 0, totalSync, err
		}
		start = end
	}

	if len(dirtyPages) > 0 {
		dataSyncStart := p.nowFn()
		if err := p.dbFile.Sync(vfs.SyncFull); err != nil {
			totalSync += p.nowFn().Sub(dataSyncStart)
			return baseCkpt, 0, totalSync, err
		}
		totalSync += p.nowFn().Sub(dataSyncStart)
	}

	newDiskMeta := safeMeta
	newDiskMeta.MetaSeq = diskMeta.MetaSeq + 1
	newDiskMeta.CheckpointLSN = safeLSN
	newDiskMeta.WALGeneration = walGen

	var slot [page.SuperblockSlotSize]byte
	slotOff, err := p.sb.EncodeSlot(&slot, newDiskMeta, p.cipher)
	if err != nil {
		return baseCkpt, 0, totalSync, err
	}
	if p.cipher != nil {
		newDiskMeta.EncryptedPageWrites = max(newDiskMeta.EncryptedPageWrites, p.cipher.EncryptedWrites())
	} else {
		newDiskMeta.EncryptedPageWrites = 0
	}

	if err := writeFullAt(p.dbFile, slot[:], slotOff); err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return baseCkpt, 0, totalSync, broken
	}
	dbSyncStart := p.nowFn()
	if err := p.dbFile.Sync(vfs.SyncFull); err != nil {
		totalSync += p.nowFn().Sub(dbSyncStart)
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return baseCkpt, 0, totalSync, broken
	}
	totalSync += p.nowFn().Sub(dbSyncStart)

	p.stateMu.Lock()
	p.diskMeta = newDiskMeta
	p.walIndex.AdvanceCheckpoint(safeLSN, newDiskMeta)
	p.stateMu.Unlock()

	return safeLSN, uint32(len(dirtyPages)), totalSync, nil
}

func (p *Pager) executeStage2Reset(ctx context.Context) (uint64, bool, uint64, error) {
	newGen, walReset, resetLSN, _, err := p.executeStage2ResetWithSync(ctx)
	return newGen, walReset, resetLSN, err
}

// executeStage2ResetWithSync performs the Page-0-before-WALHeader WAL generation reset.
// Caller must hold ckptSem and writeSem with activeReaders == 0 and baseCheckpointLSN == latestCommittedLSN.
func (p *Pager) executeStage2ResetWithSync(ctx context.Context) (uint64, bool, uint64, time.Duration, error) {
	if trace.IsEnabled() {
		defer trace.StartRegion(traceCtx(ctx), "ghala.checkpoint_stage2").End()
	}
	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return 0, false, 0, 0, ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return 0, false, 0, 0, err
	}
	diskMeta := p.diskMeta
	resetLSN := diskMeta.CheckpointLSN
	walWriteOff := p.walWriteOffset
	walSize := p.walSizeBytes.Load()
	walGen := p.walGen
	dbSalt := p.sb.DBSalt
	encrypted := p.sb.Encrypted()
	p.stateMu.RUnlock()

	if walWriteOff == WALHeaderSize && walSize == WALHeaderSize {
		return walGen, false, resetLSN, 0, nil
	}
	if diskMeta.MetaSeq >= math.MaxUint64-1 ||
		diskMeta.WALGeneration >= math.MaxUint64-1 ||
		resetLSN >= math.MaxUint64-1 {
		return walGen, false, resetLSN, 0, ErrCounterExhausted
	}
	if err := checkContext(ctx); err != nil {
		return walGen, false, resetLSN, 0, err
	}

	newGen := diskMeta.WALGeneration + 1
	newDiskMeta := diskMeta
	newDiskMeta.MetaSeq = diskMeta.MetaSeq + 1
	newDiskMeta.WALGeneration = newGen
	newDiskMeta.CheckpointLSN = resetLSN

	var sbSlot [page.SuperblockSlotSize]byte
	sbSlotOff, err := p.sb.EncodeSlot(&sbSlot, newDiskMeta, p.cipher)
	if err != nil {
		return walGen, false, resetLSN, 0, err
	}
	if p.cipher != nil {
		newDiskMeta.EncryptedPageWrites = max(newDiskMeta.EncryptedPageWrites, p.cipher.EncryptedWrites())
	} else {
		newDiskMeta.EncryptedPageWrites = 0
	}

	// Step 2a: persist Page 0 WALGeneration + 1 before updating the WAL header.
	var syncDur time.Duration
	if err := writeFullAt(p.dbFile, sbSlot[:], sbSlotOff); err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	dbSyncStart := p.nowFn()
	if err := p.dbFile.Sync(vfs.SyncFull); err != nil {
		syncDur += p.nowFn().Sub(dbSyncStart)
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	syncDur += p.nowFn().Sub(dbSyncStart)

	// Step 2b: write the alternate 4 KiB-isolated WAL header half, truncate, and sync.
	var walFlags uint32
	if encrypted {
		walFlags = page.WALFlagEncrypted
	}
	var walSlot [page.WALHeaderSlotSize]byte
	halfOff, err := page.EncodeWALHeaderSlot(&walSlot, page.WALHeaderSlot{
		Flags:             walFlags,
		DBSalt:            dbSalt,
		WALGeneration:     newGen,
		BaseCheckpointLSN: resetLSN,
	})
	if err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	var sectorHalf [page.WALHeaderSlot1Off]byte
	copy(sectorHalf[:page.WALHeaderSlotSize], walSlot[:])
	if err := writeFullAt(p.walFile, sectorHalf[:], halfOff); err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	if err := p.walFile.Truncate(WALHeaderSize); err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	walSyncStart := p.nowFn()
	if err := p.walFile.Sync(vfs.SyncFull); err != nil {
		syncDur += p.nowFn().Sub(walSyncStart)
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		p.fenceBroken(broken)
		return walGen, false, resetLSN, syncDur, broken
	}
	syncDur += p.nowFn().Sub(walSyncStart)

	// Step 2c: atomically publish the new generation and reset WALIndex and pool metadata.
	p.stateMu.Lock()
	p.diskMeta = newDiskMeta
	p.walGen = newGen
	p.walWriteOffset = WALHeaderSize
	p.walSizeBytes.Store(WALHeaderSize)
	p.nextLSN = resetLSN + 1
	p.walIndex.Reset(resetLSN, newDiskMeta)
	p.promotePendingFreeLocked()
	p.pool.resetForCheckpoint(resetLSN)
	p.stateMu.Unlock()

	return newGen, true, resetLSN, syncDur, nil
}

func (p *Pager) runCheckpointStage2(ctx context.Context) (uint64, error) {
	if err := acquireSem(ctx, p.writeSem); err != nil {
		return 0, err
	}
	defer func() { <-p.writeSem }()
	newGen, _, _, err := p.executeStage2Reset(ctx)
	return newGen, err
}

func (p *Pager) checkWALAppendLimit(nextOffset int64) error {
	if p.maxWALSizeBytes <= 0 || nextOffset <= p.maxWALSizeBytes {
		return nil
	}
	p.stateMu.RLock()
	hasReaders := p.activeReaders.Load() > 0
	p.stateMu.RUnlock()
	if hasReaders {
		p.logWALSizeLimitExceeded()
		return ErrWALSizeLimitExceeded
	}
	return nil
}

func (p *Pager) logWALSizeLimitExceeded() {
	if p.logger != nil && p.logger.Enabled(context.Background(), slog.LevelWarn) {
		p.logger.Warn("wal size limit exceeded",
			slog.Int64("wal_size_bytes", p.walSizeBytes.Load()),
			slog.Int64("max_wal_size_bytes", p.maxWALSizeBytes),
			slog.Int64("active_readers", p.activeReaders.Load()),
		)
	}
}

const blockedReaderWarnThreshold = 30 * time.Second

func (p *Pager) maybeLogBlockedReader(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.logger == nil || !p.logger.Enabled(ctx, slog.LevelWarn) {
		return
	}
	p.stateMu.RLock()
	readers := p.activeReaders.Load()
	oldestLSN, oldestStartedAt, hasOldest := p.extractBlockedReaderLocked(readers)
	p.stateMu.RUnlock()

	if !hasOldest {
		p.lastBlockedReaderLSN.Store(0)
		return
	}
	p.logBlockedReaderIfStalled(ctx, oldestLSN, oldestStartedAt, readers)
}

func (p *Pager) extractBlockedReaderLocked(readers int64) (uint64, time.Time, bool) {
	if readers > 0 && p.readerHead != nil {
		return p.readerHead.snapshotLSN, p.readerHead.startedAt, true
	}
	return 0, time.Time{}, false
}

func (p *Pager) logBlockedReaderIfStalled(
	ctx context.Context,
	oldestLSN uint64,
	oldestStartedAt time.Time,
	readers int64,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.logger == nil || !p.logger.Enabled(ctx, slog.LevelWarn) {
		return
	}
	age := p.nowFn().Sub(oldestStartedAt)
	if age < blockedReaderWarnThreshold {
		return
	}
	sentinel := oldestLSN + 1
	p.stateMu.RLock()
	stillStalled := p.activeReaders.Load() > 0 &&
		p.readerHead != nil &&
		p.readerHead.snapshotLSN == oldestLSN
	if stillStalled && p.lastBlockedReaderLSN.Swap(sentinel) == sentinel {
		stillStalled = false
	}
	p.stateMu.RUnlock()
	if !stillStalled {
		return
	}
	p.logger.WarnContext(ctx, "checkpoint blocked by active reader",
		slog.Uint64("oldest_reader_lsn", oldestLSN),
		slog.Duration("oldest_reader_age", age),
		slog.Int64("active_readers", readers),
	)
}

func (p *Pager) checkEncryptedNonceBudgetWarn(cipher *page.Cipher) {
	if cipher == nil || p.logger == nil || !p.logger.Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	writes := cipher.EncryptedWrites()
	threshold95 := page.MaxEncryptedPageWrites * 95 / 100
	threshold80 := page.MaxEncryptedPageWrites * 80 / 100
	if writes >= threshold95 && p.nonceWarn95.CompareAndSwap(false, true) {
		p.nonceWarn80.Store(true)
		p.logger.Warn("encrypted nonce budget reached 95% threshold; run VACUUM to rotate salts",
			slog.Uint64("encrypted_page_writes", writes),
			slog.Uint64("max_encrypted_page_writes", page.MaxEncryptedPageWrites),
		)
		return
	}
	if writes >= threshold80 && p.nonceWarn80.CompareAndSwap(false, true) {
		p.logger.Warn("encrypted nonce budget reached 80% threshold; consider VACUUM to rotate salts",
			slog.Uint64("encrypted_page_writes", writes),
			slog.Uint64("max_encrypted_page_writes", page.MaxEncryptedPageWrites),
		)
	}
}

func (p *Pager) enforceMaxWALSize(ctx context.Context) error {
	if p.maxWALSizeBytes <= 0 || p.walSizeBytes.Load() < p.maxWALSizeBytes {
		return nil
	}
	if WALHeaderSize >= p.maxWALSizeBytes {
		p.logWALSizeLimitExceeded()
		return ErrWALSizeLimitExceeded
	}

	if err := acquireSem(ctx, p.ckptSem); err != nil {
		return err
	}
	defer func() { <-p.ckptSem }()

	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return err
	}
	prevBase := p.diskMeta.CheckpointLSN
	p.stateMu.RUnlock()

	if p.walSizeBytes.Load() < p.maxWALSizeBytes {
		return nil
	}

	safeLSN, _, err := p.runCheckpointStage1(ctx)
	if err != nil {
		return err
	}
	advanced := safeLSN > prevBase
	walReset := false
	defer func() {
		if advanced || walReset {
			p.checkpointsCompleted.Add(1)
		}
	}()

	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return err
	}
	hasReaders := p.activeReaders.Load() > 0
	p.stateMu.RUnlock()

	if hasReaders {
		p.logWALSizeLimitExceeded()
		return ErrWALSizeLimitExceeded
	}

	if err := acquireSem(ctx, p.writeSem); err != nil {
		return err
	}
	defer func() { <-p.writeSem }()

	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return err
	}
	if p.activeReaders.Load() > 0 {
		p.stateMu.RUnlock()
		p.logWALSizeLimitExceeded()
		return ErrWALSizeLimitExceeded
	}
	baseCkpt := p.walIndex.BaseCheckpointLSN()
	latestCommitted, _ := p.walIndex.LatestSnapshot()
	p.stateMu.RUnlock()

	if baseCkpt < latestCommitted {
		sLSN, _, err := p.runCheckpointStage1(ctx)
		if err != nil {
			return err
		}
		if sLSN > prevBase {
			advanced = true
		}
	}

	p.stateMu.RLock()
	if p.closed || p.closing {
		p.stateMu.RUnlock()
		return ErrClosed
	}
	if p.brokenErr != nil {
		err := p.brokenErr
		p.stateMu.RUnlock()
		return err
	}
	if p.activeReaders.Load() > 0 {
		p.stateMu.RUnlock()
		p.logWALSizeLimitExceeded()
		return ErrWALSizeLimitExceeded
	}
	p.stateMu.RUnlock()

	_, walReset, _, err = p.executeStage2Reset(ctx)
	return err
}

func (p *Pager) evaluateAutoCheckpointState() (canStage1, canStage2, ok bool) {
	p.stateMu.RLock()
	if p.closed || p.closing || p.brokenErr != nil {
		p.stateMu.RUnlock()
		return false, false, false
	}
	unckpt := p.walIndex.UncheckpointedPages()
	baseCkpt := p.walIndex.BaseCheckpointLSN()
	readers := p.activeReaders.Load()
	var minReaderLSN uint64
	if p.readerHead != nil {
		minReaderLSN = p.readerHead.snapshotLSN
	}
	p.stateMu.RUnlock()

	walSize := p.walSizeBytes.Load()
	canStage1 = unckpt >= uint64(p.autoCkptPages) && (readers == 0 || minReaderLSN > baseCkpt)
	canStage2 = readers == 0 && walSize >= p.resetThresholdBytes
	if readers > 0 && (unckpt >= uint64(p.autoCkptPages) || walSize >= p.resetThresholdBytes) &&
		(!canStage1 || !canStage2) {
		p.maybeLogBlockedReader(p.bgCtx)
	}
	return canStage1, canStage2, true
}

func (p *Pager) maybeWakeAutoCheckpoint() {
	if p.readOnly || p.disableAutoCkpt || p.autoCkptWakeCh == nil {
		return
	}
	canStage1, canStage2, ok := p.evaluateAutoCheckpointState()
	if ok && (canStage1 || canStage2) {
		select {
		case p.autoCkptWakeCh <- struct{}{}:
		default:
		}
	}
}

func (p *Pager) autoCheckpointLoop() {
	defer close(p.bgDone)
	for {
		select {
		case <-p.bgCtx.Done():
			return
		case <-p.autoCkptWakeCh:
		}
		if p.bgCtx.Err() != nil {
			return
		}
		p.runAutoCheckpointStep()
	}
}

func (p *Pager) runAutoCheckpointStep() {
	canStage1, canStage2, ok := p.evaluateAutoCheckpointState()
	if !ok || (!canStage1 && !canStage2) {
		return
	}

	if err := acquireSem(p.bgCtx, p.ckptSem); err != nil {
		return
	}
	defer func() { <-p.ckptSem }()

	p.stateMu.RLock()
	if p.closed || p.closing || p.brokenErr != nil {
		p.stateMu.RUnlock()
		return
	}
	unckpt := p.walIndex.UncheckpointedPages()
	prevBase := p.diskMeta.CheckpointLSN
	readers := p.activeReaders.Load()
	var minReaderLSN uint64
	if p.readerHead != nil {
		minReaderLSN = p.readerHead.snapshotLSN
	}
	p.stateMu.RUnlock()

	walSize := p.walSizeBytes.Load()
	canStage1 = unckpt >= uint64(p.autoCkptPages) && (readers == 0 || minReaderLSN > prevBase)
	canStage2 = readers == 0 && walSize >= p.resetThresholdBytes
	if !canStage1 && !canStage2 {
		return
	}

	advanced := false
	if canStage1 {
		safeLSN, _, err := p.runCheckpointStage1(p.bgCtx)
		if err != nil {
			if p.bgCtx.Err() == nil && !errors.Is(err, ErrClosed) {
				p.backgroundErrors.Add(1)
				if p.logger != nil && p.logger.Enabled(p.bgCtx, slog.LevelWarn) {
					p.logger.Warn("background checkpoint failed", slog.String("error", err.Error()))
				}
			}
			return
		}
		if safeLSN > prevBase {
			advanced = true
		}
		if p.activeReaders.Load() == 0 && p.walSizeBytes.Load() > WALHeaderSize {
			if tryAcquireSem(p.writeSem) {
				walReset := p.tryAutoStage2LockedCkptAndWrite(prevBase, &advanced)
				<-p.writeSem
				if advanced || walReset {
					p.checkpointsCompleted.Add(1)
				}
				return
			}
		}
		if advanced {
			p.checkpointsCompleted.Add(1)
		}
		return
	}

	if !tryAcquireSem(p.writeSem) {
		return
	}
	walReset := p.tryAutoStage2LockedCkptAndWrite(prevBase, &advanced)
	<-p.writeSem
	if advanced || walReset {
		p.checkpointsCompleted.Add(1)
	}
}

func (p *Pager) tryAutoStage2LockedCkptAndWrite(prevBase uint64, advanced *bool) bool {
	p.stateMu.RLock()
	if p.closed || p.closing || p.brokenErr != nil || p.activeReaders.Load() > 0 {
		p.stateMu.RUnlock()
		return false
	}
	baseCkpt := p.walIndex.BaseCheckpointLSN()
	latestCommitted, _ := p.walIndex.LatestSnapshot()
	p.stateMu.RUnlock()

	if baseCkpt < latestCommitted {
		sLSN, _, err := p.runCheckpointStage1(p.bgCtx)
		if err != nil {
			if p.bgCtx.Err() == nil && !errors.Is(err, ErrClosed) {
				p.backgroundErrors.Add(1)
				if p.logger != nil && p.logger.Enabled(p.bgCtx, slog.LevelWarn) {
					p.logger.Warn("background checkpoint stage 1 failed", slog.String("error", err.Error()))
				}
			}
			return false
		}
		if sLSN > prevBase {
			*advanced = true
		}
	}

	p.stateMu.RLock()
	if p.closed || p.closing || p.brokenErr != nil || p.activeReaders.Load() > 0 {
		p.stateMu.RUnlock()
		return false
	}
	baseCkpt = p.walIndex.BaseCheckpointLSN()
	latestCommitted, _ = p.walIndex.LatestSnapshot()
	p.stateMu.RUnlock()

	if baseCkpt != latestCommitted {
		return false
	}

	_, walReset, _, err := p.executeStage2Reset(p.bgCtx)
	if err != nil {
		if p.bgCtx.Err() == nil && !errors.Is(err, ErrClosed) {
			p.backgroundErrors.Add(1)
			if p.logger != nil && p.logger.Enabled(p.bgCtx, slog.LevelWarn) {
				p.logger.Warn("background checkpoint WAL reset failed", slog.String("error", err.Error()))
			}
		}
		return false
	}
	return walReset
}
