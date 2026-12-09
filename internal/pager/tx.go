package pager

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

type writeTxState uint8

const (
	txActive writeTxState = iota
	txRolledBack
	txCommitted
)

type txFrameRec struct {
	lsn        uint64
	walOffset  int64
	pageID     page.ID
	hdrCRC     uint32
	payloadCRC uint32
	torn       bool
}

type savepointRec struct {
	name           string
	internal       bool
	targetLSN      uint64
	walOffset      int64
	walRecLen      int
	meta           page.SuperblockMeta
	onCommitLen    int
	freelistOpsLen int
}

// ReadTx is a non-blocking snapshot read transaction. A single ReadTx instance
// must be used by at most one goroutine at a time.
type ReadTx struct {
	pager       *Pager
	snapshotLSN uint64
	meta        page.SuperblockMeta
	startedAt   time.Time
	prevReader  *ReadTx
	nextReader  *ReadTx
	pins        pinTable
	managed     bool
	closed      bool
}

var _ PageReader = (*ReadTx)(nil)

// SnapshotLSN returns the committed WAL LSN visible to this snapshot.
func (tx *ReadTx) SnapshotLSN() uint64 {
	return tx.snapshotLSN
}

// PinnedCount returns the number of active page pins held by this transaction.
func (tx *ReadTx) PinnedCount() int {
	return tx.pins.pinnedCount
}

// UsableSize returns the usable byte capacity per non-superblock page.
func (tx *ReadTx) UsableSize() int {
	return tx.pager.usableSize
}

// TotalPages returns the database page count visible at this snapshot.
func (tx *ReadTx) TotalPages() uint32 {
	return tx.meta.TotalPages
}

// Superblock returns the superblock metadata visible at this snapshot.
func (tx *ReadTx) Superblock() page.SuperblockMeta {
	return tx.meta
}

// ReadPage reads and pins page id as of this snapshot.
func (tx *ReadTx) ReadPage(ctx context.Context, id page.ID) (PageView, error) {
	if err := checkContext(ctx); err != nil {
		return PageView{}, err
	}
	if tx == nil || tx.closed {
		return PageView{}, ErrTxClosed
	}
	return tx.pager.pool.readPage(
		ctx,
		&tx.pager.stateMu,
		tx.pager.walIndex,
		tx.snapshotLSN,
		tx.meta.TotalPages,
		&tx.pins,
		id,
	)
}

// Close releases all remaining pins and finishes an unmanaged read transaction.
func (tx *ReadTx) Close() error {
	if tx == nil {
		return nil
	}
	if tx.managed {
		return ErrTxClosed
	}
	if tx.closed {
		return nil
	}
	tx.closed = true
	tx.pager.unlinkReader(tx)
	return nil
}

func (tx *ReadTx) closeManaged() {
	if tx == nil || tx.closed {
		return
	}
	tx.closed = true
	tx.pager.unlinkReader(tx)
}

// WriteTx is the single active serialized read-write transaction. A single WriteTx
// instance must be used by at most one goroutine at a time.
type WriteTx struct {
	pager             *Pager
	id                uint64
	managed           bool
	state             writeTxState
	baseSnapshotLSN   uint64
	startMeta         page.SuperblockMeta
	meta              page.SuperblockMeta
	preTxTotalPages   uint32
	startLSN          uint64
	nextLSN           uint64
	walStartOffset    int64
	walWriteOffset    int64
	walWriteAttempted bool
	walRecords        []txFrameRec
	txSlots           map[page.ID][]int
	savepoints        []savepointRec
	onCommitFns       []func()
	freedPreTx        map[page.ID]struct{}
	freedCurrent      map[page.ID]struct{}
	freedNew          map[page.ID]struct{}
	allocatedFromBase map[page.ID]struct{}
	freelistOps       []freelistUndoOp
	pins              pinTable
	frameScratch      [WALFrameHeaderSize + page.PageSize]byte
}

var _ PageReadWriter = (*WriteTx)(nil)

func (tx *WriteTx) checkActive() error {
	if tx == nil || tx.state != txActive {
		return ErrTxClosed
	}
	if err := tx.pager.getBrokenErr(); err != nil {
		return err
	}
	return nil
}

// TxID returns the monotonic transaction identifier assigned to this WriteTx.
func (tx *WriteTx) TxID() uint64 {
	return tx.id
}

// PinnedCount returns the number of active page pins held by this transaction.
func (tx *WriteTx) PinnedCount() int {
	return tx.pins.pinnedCount
}

// UsableSize returns the usable byte capacity per non-superblock page.
func (tx *WriteTx) UsableSize() int {
	return tx.pager.usableSize
}

// TotalPages returns the current uncommitted database page count in this transaction.
func (tx *WriteTx) TotalPages() uint32 {
	return tx.meta.TotalPages
}

// Superblock returns the current uncommitted superblock metadata in this transaction.
func (tx *WriteTx) Superblock() page.SuperblockMeta {
	return tx.meta
}

func (tx *WriteTx) spillLookup(id page.ID) (uint64, int64, bool) {
	indices := tx.txSlots[id]
	if len(indices) == 0 {
		return 0, 0, false
	}
	rec := tx.walRecords[indices[len(indices)-1]]
	return rec.lsn, rec.walOffset, true
}

func (tx *WriteTx) spillPage(ctx context.Context, id page.ID, buf *page.Buffer) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}

	var guardLSN uint64
	if n := len(tx.savepoints); n > 0 {
		guardLSN = tx.savepoints[n-1].targetLSN
	}

	indices := tx.txSlots[id]
	if len(indices) > 0 && tx.walRecords[indices[len(indices)-1]].lsn > guardLSN {
		topIdx := indices[len(indices)-1]
		top := &tx.walRecords[topIdx]
		targetLSN := top.lsn

		hdrCRC, payloadCRC, err := tx.encodePageFrameScratch(id, targetLSN, buf)
		if err != nil {
			return 0, err
		}

		top.torn = true
		tx.walWriteAttempted = true
		if err := writeFullAt(tx.pager.walFile, tx.frameScratch[:], top.walOffset); err != nil {
			return 0, err
		}

		top.torn = false
		top.hdrCRC = hdrCRC
		top.payloadCRC = payloadCRC
		tx.pager.inPlaceSlotReuses.Add(1)
		return targetLSN, nil
	}

	if tx.nextLSN > math.MaxUint64-3 {
		return 0, ErrCounterExhausted
	}
	if err := tx.pager.checkWALAppendLimit(tx.walWriteOffset + int64(len(tx.frameScratch))); err != nil {
		return 0, err
	}
	appendedLSN := tx.nextLSN

	hdrCRC, payloadCRC, err := tx.encodePageFrameScratch(id, appendedLSN, buf)
	if err != nil {
		return 0, err
	}

	tx.walWriteAttempted = true
	n, err := tx.pager.walFile.WriteAt(tx.frameScratch[:], tx.walWriteOffset)
	if n > 0 {
		tx.pager.updateWALSizeMax(tx.walWriteOffset + int64(n))
	}
	if err != nil || n != len(tx.frameScratch) {
		if err == nil {
			err = vfs.ErrShortWrite
		}
		return 0, err
	}

	recIdx := len(tx.walRecords)
	tx.walRecords = append(tx.walRecords, txFrameRec{
		lsn:        appendedLSN,
		walOffset:  tx.walWriteOffset,
		pageID:     id,
		hdrCRC:     hdrCRC,
		payloadCRC: payloadCRC,
		torn:       false,
	})
	if id >= 1 {
		tx.txSlots[id] = append(tx.txSlots[id], recIdx)
	}
	tx.walWriteOffset += int64(len(tx.frameScratch))
	tx.nextLSN++
	tx.pager.updateWALSizeMax(tx.walWriteOffset)
	return appendedLSN, nil
}

func (tx *WriteTx) encodePageFrameScratch(
	id page.ID,
	lsn uint64,
	buf *page.Buffer,
) (hdrCRC, payloadCRC uint32, err error) {
	p := tx.pager
	binary.LittleEndian.PutUint64(buf[8:16], lsn)
	sealedDst := (*page.Buffer)(tx.frameScratch[WALFrameHeaderSize:])
	if err := page.SealPage(sealedDst, buf, id, p.sb.DBSalt, p.usableSize, p.cipher); err != nil {
		return 0, 0, err
	}
	payloadCRC = page.WALPayloadCRC32C(p.sb.DBSalt, p.walGen, sealedDst)
	hdrDst := (*[WALFrameHeaderSize]byte)(tx.frameScratch[:WALFrameHeaderSize])
	if err := page.EncodeWALFrameHeader(hdrDst, page.WALFrameHeader{
		Type:          page.FramePage,
		PageID:        id,
		LSN:           lsn,
		TxID:          tx.id,
		PayloadCRC32C: payloadCRC,
	}, p.sb.DBSalt, p.walGen); err != nil {
		return 0, 0, err
	}
	return walFrameHeaderCRC(tx.frameScratch[:WALFrameHeaderSize]), payloadCRC, nil
}

// ReadPage reads and pins page id from uncommitted transaction state or the base snapshot.
func (tx *WriteTx) ReadPage(ctx context.Context, id page.ID) (PageView, error) {
	if err := checkContext(ctx); err != nil {
		return PageView{}, err
	}
	if err := tx.checkActive(); err != nil {
		return PageView{}, err
	}
	return tx.pager.pool.writerReadPage(
		ctx,
		&tx.pager.stateMu,
		tx.pager.walIndex,
		tx.id,
		tx.baseSnapshotLSN,
		tx.meta.TotalPages,
		&tx.pins,
		tx.spillLookup,
		id,
	)
}

// WritePage pins page id for in-transaction modification.
func (tx *WriteTx) WritePage(ctx context.Context, id page.ID) (WritablePage, error) {
	if err := checkContext(ctx); err != nil {
		return WritablePage{}, err
	}
	if err := tx.checkActive(); err != nil {
		return WritablePage{}, err
	}
	return tx.pager.pool.writerWritePage(
		ctx,
		&tx.pager.stateMu,
		tx.pager.walIndex,
		tx.id,
		tx.baseSnapshotLSN,
		tx.meta.TotalPages,
		&tx.pins,
		tx.spillLookup,
		id,
	)
}

// AllocPage allocates and pins a page initialized with kind, reusing available freelist pages first.
func (tx *WriteTx) AllocPage(ctx context.Context, kind page.Kind) (WritablePage, error) {
	if err := checkContext(ctx); err != nil {
		return WritablePage{}, err
	}
	if err := tx.checkActive(); err != nil {
		return WritablePage{}, err
	}
	if !kind.ValidEnvelopeKind() {
		return WritablePage{}, page.ErrInvalidPageKind
	}
	return tx.allocPageFromFreelist(ctx, kind)
}

// FreePage frees page id into the transaction's freelist, preserving MVCC snapshot isolation.
func (tx *WriteTx) FreePage(ctx context.Context, id page.ID) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	return tx.freePageImpl(ctx, id)
}

// SetSchemaMeta updates the catalog schema root page ID and schema epoch.
func (tx *WriteTx) SetSchemaMeta(ctx context.Context, schemaRoot page.ID, schemaEpoch uint64) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	if schemaRoot != 0 && uint32(schemaRoot) >= tx.meta.TotalPages {
		return ErrInvalidPageID
	}
	if schemaEpoch == math.MaxUint64 {
		return ErrCounterExhausted
	}
	if schemaRoot != 0 && (tx.meta.FreeListTotalPages > 0 || tx.startMeta.FreeListTotalPages > 0 ||
		len(tx.freedCurrent) > 0) {
		if err := tx.pager.ensureFreeBitmapLoaded(ctx); err != nil {
			return err
		}
		if tx.isFreeInTx(schemaRoot) {
			return ErrInvalidPageID
		}
	}
	tx.meta.SchemaRootPageID = schemaRoot
	tx.meta.SchemaEpoch = schemaEpoch
	return nil
}

// Savepoint flushes dirty pages and records a named rollback point.
func (tx *WriteTx) Savepoint(ctx context.Context, name string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	if tx.PinnedCount() > 0 {
		return ErrPinnedPages
	}
	if err := tx.pager.pool.flushAllDirty(ctx, tx.id); err != nil {
		return err
	}
	for i := range tx.walRecords {
		if tx.walRecords[i].torn {
			return ErrCorruptWAL
		}
	}
	tx.savepoints = append(tx.savepoints, savepointRec{
		name:           name,
		targetLSN:      tx.nextLSN - 1,
		walOffset:      tx.walWriteOffset,
		walRecLen:      len(tx.walRecords),
		meta:           tx.meta,
		onCommitLen:    len(tx.onCommitFns),
		freelistOpsLen: len(tx.freelistOps),
	})
	return nil
}

// RollbackTo reverts transaction state and truncates the WAL back to the most recent savepoint named name.
func (tx *WriteTx) RollbackTo(ctx context.Context, name string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	if tx.PinnedCount() > 0 {
		return ErrPinnedPages
	}

	spIdx := -1
	for i, sp := range slices.Backward(tx.savepoints) {
		if sp.internal {
			break
		}
		if sp.name == name {
			spIdx = i
			break
		}
	}
	if spIdx < 0 {
		return ErrNoSuchSavepoint
	}
	return tx.rollbackToSavepointIdx(ctx, spIdx)
}

func (tx *WriteTx) pushInternalSavepoint() int {
	spIdx := len(tx.savepoints)
	tx.savepoints = append(tx.savepoints, savepointRec{
		internal:       true,
		targetLSN:      tx.nextLSN - 1,
		walOffset:      tx.walWriteOffset,
		walRecLen:      len(tx.walRecords),
		meta:           tx.meta,
		onCommitLen:    len(tx.onCommitFns),
		freelistOpsLen: len(tx.freelistOps),
	})
	return spIdx
}

func (tx *WriteTx) popInternalSavepoint(spIdx int) {
	if spIdx >= 0 && spIdx <= len(tx.savepoints) {
		tx.savepoints = tx.savepoints[:spIdx]
	}
}

func (tx *WriteTx) rollbackToInternalSavepoint(spIdx int) error {
	if err := tx.rollbackToSavepointIdx(context.Background(), spIdx); err != nil {
		return err
	}
	tx.popInternalSavepoint(spIdx)
	return nil
}

func (tx *WriteTx) rollbackToSavepointIdx(ctx context.Context, spIdx int) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	sp := tx.savepoints[spIdx]
	tx.savepoints = tx.savepoints[:spIdx+1]
	tx.pager.pool.discardDirtySlots(tx.id, sp.targetLSN, false)

	for i := sp.walRecLen; i < len(tx.walRecords); i++ {
		pid := tx.walRecords[i].pageID
		if pid >= 1 {
			s := tx.txSlots[pid]
			for len(s) > 0 && s[len(s)-1] >= sp.walRecLen {
				s = s[:len(s)-1]
			}
			if len(s) == 0 {
				delete(tx.txSlots, pid)
			} else {
				tx.txSlots[pid] = s
			}
		}
	}
	tx.walRecords = tx.walRecords[:sp.walRecLen]
	tx.meta = sp.meta
	clear(tx.onCommitFns[sp.onCommitLen:])
	tx.onCommitFns = tx.onCommitFns[:sp.onCommitLen]
	tx.undoFreelistOpsTo(sp.freelistOpsLen)

	prevWriteOff := tx.walWriteOffset
	tx.walWriteOffset = sp.walOffset
	tx.nextLSN = sp.targetLSN + 1

	walSize, err := tx.pager.walFile.Size()
	if err == nil && (prevWriteOff > sp.walOffset || walSize > sp.walOffset) {
		err = tx.pager.walFile.Truncate(sp.walOffset)
	}
	if err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.pager.pool.discardDirtySlots(tx.id, 0, true)
		tx.finishRolledBack()
		return broken
	}
	tx.pager.walSizeBytes.Store(sp.walOffset)
	return nil
}

// ReleaseSavepoint removes the most recent savepoint named name and any newer savepoints.
func (tx *WriteTx) ReleaseSavepoint(name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	for i, sp := range slices.Backward(tx.savepoints) {
		if sp.internal {
			break
		}
		if sp.name == name {
			tx.savepoints = tx.savepoints[:i]
			return nil
		}
	}
	return ErrNoSuchSavepoint
}

// OnCommit registers fn to run after WAL durability and WALIndex publication succeed.
func (tx *WriteTx) OnCommit(fn func()) {
	if tx != nil && tx.state == txActive && fn != nil {
		tx.onCommitFns = append(tx.onCommitFns, fn)
	}
}

func (tx *WriteTx) finishRolledBack() {
	tx.pager.stateMu.Lock()
	tx.state = txRolledBack
	tx.pager.activeWriteTx = nil
	tx.pager.stateMu.Unlock()
	<-tx.pager.writeSem
}

// Rollback discards all uncommitted changes and releases writer serialization.
func (tx *WriteTx) Rollback() error {
	if tx == nil || tx.managed {
		return ErrTxClosed
	}
	return tx.rollbackInternal()
}

func (tx *WriteTx) rollbackInternal() error {
	if tx == nil {
		return ErrTxClosed
	}
	if tx.state == txRolledBack {
		return nil
	}
	if tx.state == txCommitted {
		return ErrTxClosed
	}

	tx.pins.releaseAll()
	tx.pager.pool.discardDirtySlots(tx.id, 0, true)
	tx.meta = tx.startMeta
	clear(tx.onCommitFns)
	tx.onCommitFns = nil
	tx.savepoints = nil
	tx.walRecords = nil
	clear(tx.txSlots)
	tx.resetFreelistState()

	tx.walWriteOffset = tx.walStartOffset
	tx.nextLSN = tx.startLSN

	walSize, err := tx.pager.walFile.Size()
	if err == nil && (tx.walWriteAttempted || walSize > tx.walStartOffset) {
		err = tx.pager.walFile.Truncate(tx.walStartOffset)
	}
	if err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.finishRolledBack()
		return broken
	}

	tx.pager.walSizeBytes.Store(tx.walStartOffset)
	tx.finishRolledBack()
	tx.pager.maybeWakeAutoCheckpoint()
	return nil
}

// Commit durably commits all transaction changes to the WAL and publishes the snapshot.
func (tx *WriteTx) Commit(ctx context.Context) error {
	if tx == nil || tx.state != txActive || tx.managed {
		return ErrTxClosed
	}
	return tx.commitInternal(ctx)
}

func (tx *WriteTx) commitInternal(ctx context.Context) error {
	if tx == nil || tx.state != txActive {
		return ErrTxClosed
	}
	if err := tx.pager.getBrokenErr(); err != nil {
		return err
	}
	if tx.PinnedCount() > 0 {
		return ErrPinnedPages
	}

	if err := checkContext(ctx); err != nil {
		if rbErr := tx.rollbackInternal(); rbErr != nil {
			return rbErr
		}
		return err
	}

	// Empty fast-path: zero WAL writes or syncs.
	if len(tx.walRecords) == 0 && !tx.pager.pool.hasDirtyForTx(tx.id) && tx.meta == tx.startMeta &&
		len(tx.freedCurrent) == 0 && len(tx.allocatedFromBase) == 0 {
		callbacks := tx.onCommitFns
		tx.onCommitFns = nil
		tx.savepoints = nil
		tx.pager.stateMu.Lock()
		tx.state = txCommitted
		tx.pager.activeWriteTx = nil
		tx.pager.stateMu.Unlock()
		for _, fn := range callbacks {
			fn()
		}
		<-tx.pager.writeSem
		tx.pager.maybeWakeAutoCheckpoint()
		return nil
	}

	unwindErr := func(err error) error {
		if rbErr := tx.rollbackInternal(); rbErr != nil {
			return rbErr
		}
		return err
	}

	// Step 1: flush remaining dirty pages and verify zero torn records.
	if err := tx.pager.pool.flushAllDirty(ctx, tx.id); err != nil {
		return unwindErr(err)
	}
	for i := range tx.walRecords {
		if tx.walRecords[i].torn {
			return unwindErr(ErrCorruptWAL)
		}
	}

	// Step 2: optional PageID == 0 frame if superblock metadata changed.
	if err := tx.appendPage0FrameIfNeeded(); err != nil {
		return unwindErr(err)
	}

	// Step 3: FrameCommit.
	commitLSN, err := tx.appendCommitFrame()
	if err != nil {
		return unwindErr(err)
	}

	// Step 4: Durability Sync (post-commit failure fences ErrPagerBroken without truncating WAL).
	if err := tx.syncCommittedWAL(); err != nil {
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.pager.pool.discardDirtySlots(tx.id, 0, true)
		tx.finishRolledBack()
		return broken
	}

	// Step 5: Atomic WALIndex + BufferPool publication, then OnCommit callbacks before releasing writeSem.
	return tx.publishCommitted(commitLSN)
}

func (tx *WriteTx) appendPage0FrameIfNeeded() error {
	if tx.meta.SchemaRootPageID == tx.startMeta.SchemaRootPageID &&
		tx.meta.SchemaEpoch == tx.startMeta.SchemaEpoch &&
		tx.meta.FreeListHead == tx.startMeta.FreeListHead &&
		tx.meta.FreeListTotalPages == tx.startMeta.FreeListTotalPages {
		return nil
	}
	if tx.nextLSN >= math.MaxUint64-1 {
		return ErrCounterExhausted
	}
	if err := tx.pager.checkWALAppendLimit(tx.walWriteOffset + int64(len(tx.frameScratch))); err != nil {
		return err
	}

	p := tx.pager
	p0LSN := tx.nextLSN
	p0Dst := (*page.Buffer)(tx.frameScratch[WALFrameHeaderSize:])
	if err := p.sb.EncodeWALPage0(p0Dst, tx.meta, p.cipher); err != nil {
		return err
	}
	payloadCRC := page.WALPayloadCRC32C(p.sb.DBSalt, p.walGen, p0Dst)
	hdrDst := (*[WALFrameHeaderSize]byte)(tx.frameScratch[:WALFrameHeaderSize])
	if err := page.EncodeWALFrameHeader(hdrDst, page.WALFrameHeader{
		Type:          page.FramePage,
		PageID:        page.SuperblockPageID,
		LSN:           p0LSN,
		TxID:          tx.id,
		PayloadCRC32C: payloadCRC,
	}, p.sb.DBSalt, p.walGen); err != nil {
		return err
	}
	hdrCRC := walFrameHeaderCRC(tx.frameScratch[:WALFrameHeaderSize])

	tx.walWriteAttempted = true
	n, err := p.walFile.WriteAt(tx.frameScratch[:], tx.walWriteOffset)
	if n > 0 {
		p.updateWALSizeMax(tx.walWriteOffset + int64(n))
	}
	if err != nil || n != len(tx.frameScratch) {
		if err == nil {
			err = vfs.ErrShortWrite
		}
		return err
	}

	tx.walRecords = append(tx.walRecords, txFrameRec{
		lsn:        p0LSN,
		walOffset:  tx.walWriteOffset,
		pageID:     page.SuperblockPageID,
		hdrCRC:     hdrCRC,
		payloadCRC: payloadCRC,
	})
	tx.walWriteOffset += int64(len(tx.frameScratch))
	tx.nextLSN++
	p.updateWALSizeMax(tx.walWriteOffset)
	return nil
}

func (tx *WriteTx) appendCommitFrame() (uint64, error) {
	if tx.nextLSN == math.MaxUint64 {
		return 0, ErrCounterExhausted
	}
	if err := tx.pager.checkWALAppendLimit(tx.walWriteOffset + WALFrameHeaderSize); err != nil {
		return 0, err
	}
	p := tx.pager
	commitLSN := tx.nextLSN

	var digest page.TxDigest
	for i := range tx.walRecords {
		r := &tx.walRecords[i]
		digest.WriteFrame(r.walOffset, r.hdrCRC, r.payloadCRC)
	}

	commitEncWrites := uint64(0)
	if p.cipher != nil {
		commitEncWrites = p.cipher.EncryptedWrites()
	}

	var hdr [WALFrameHeaderSize]byte
	if err := page.EncodeWALFrameHeader(&hdr, page.WALFrameHeader{
		Type:         page.FrameCommit,
		PageID:       page.ControlPageID,
		LSN:          commitLSN,
		TxID:         tx.id,
		Aux64:        commitEncWrites,
		DBTotalPages: tx.meta.TotalPages,
		TxDigest:     digest.Sum32(),
	}, p.sb.DBSalt, p.walGen); err != nil {
		return 0, err
	}

	tx.walWriteAttempted = true
	n, err := p.walFile.WriteAt(hdr[:], tx.walWriteOffset)
	if n > 0 {
		p.updateWALSizeMax(tx.walWriteOffset + int64(n))
	}
	if err != nil || n != WALFrameHeaderSize {
		if err == nil {
			err = vfs.ErrShortWrite
		}
		return 0, err
	}

	tx.walWriteOffset += WALFrameHeaderSize
	tx.nextLSN++
	p.updateWALSizeMax(tx.walWriteOffset)
	return commitLSN, nil
}

func (tx *WriteTx) syncCommittedWAL() error {
	switch tx.pager.durability {
	case DurabilityOSCrash:
		return tx.pager.walFile.Sync(vfs.SyncOS)
	case DurabilityPowerLoss:
		return tx.pager.walFile.Sync(vfs.SyncFull)
	default:
		return nil
	}
}

func (tx *WriteTx) publishCommitted(commitLSN uint64) error {
	p := tx.pager
	versions := make([]WALPageVersion, 0, len(tx.txSlots))
	committedMap := make(map[page.ID]uint64, len(tx.txSlots))
	for id, indices := range tx.txSlots {
		if len(indices) == 0 {
			continue
		}
		top := tx.walRecords[indices[len(indices)-1]]
		versions = append(versions, WALPageVersion{
			PageID:    id,
			LSN:       top.lsn,
			WALOffset: top.walOffset,
		})
		committedMap[id] = top.lsn
	}

	if p.cipher != nil {
		tx.meta.EncryptedPageWrites = p.cipher.EncryptedWrites()
	} else {
		tx.meta.EncryptedPageWrites = 0
	}

	p.stateMu.Lock()
	if err := p.walIndex.AppendCommittedTx(commitLSN, tx.meta, versions); err != nil {
		p.brokenErr = err
		p.activeWriteTx = nil
		p.stateMu.Unlock()
		p.pool.discardDirtySlots(tx.id, 0, true)
		tx.resetFreelistState()
		tx.state = txRolledBack
		<-p.writeSem
		return err
	}
	p.publishFreelistCommitLocked(commitLSN, tx)
	p.pool.commitSlots(tx.id, committedMap)
	p.nextLSN = tx.nextLSN
	p.walWriteOffset = tx.walWriteOffset
	p.walFramesCommitted.Add(uint64(len(tx.walRecords) + 1))
	tx.state = txCommitted
	p.activeWriteTx = nil
	p.stateMu.Unlock()

	callbacks := tx.onCommitFns
	tx.onCommitFns = nil
	tx.savepoints = nil
	tx.walRecords = nil
	clear(tx.txSlots)
	tx.resetFreelistState()

	for _, fn := range callbacks {
		fn()
	}
	<-p.writeSem
	p.maybeWakeAutoCheckpoint()
	return nil
}
