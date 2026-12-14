package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime/trace"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

var internalSavepointSeq atomic.Uint64

// NextInternalSavepointName returns a unique internal savepoint name with prefix.
func NextInternalSavepointName(prefix string) string {
	return prefix + strconv.FormatUint(internalSavepointSeq.Add(1), 10)
}

// WithInternalSavepoint runs fn inside a uniquely named savepoint, rolling back and releasing on error.
func WithInternalSavepoint(ctx context.Context, rw PageReadWriter, prefix string, fn func() error) error {
	spName := NextInternalSavepointName(prefix)
	if err := rw.Savepoint(ctx, spName); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if rbErr := rw.RollbackTo(context.WithoutCancel(ctx), spName); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		if relErr := rw.ReleaseSavepoint(spName); relErr != nil {
			return errors.Join(err, relErr)
		}
		return err
	}
	return rw.ReleaseSavepoint(spName)
}

type writeTxState uint8

const (
	txActive writeTxState = iota
	txRolledBack
	txCommitted
)

const walWriteBatchBytes = 256 * 1024

type txFrameRec struct {
	lsn        uint64
	walOffset  int64
	pageID     page.ID
	hdrCRC     uint32
	payloadCRC uint32
	torn       bool
}

type savepointRec struct {
	name            string
	internal        bool
	savedGen        uint64
	targetLSN       uint64
	walOffset       int64
	walRecLen       int
	meta            page.SuperblockMeta
	onCommitLen     int
	beforeCommitLen int
	rollbackFnLen   int
	freelistOpsLen  int
	beforeImages    map[page.ID]*page.Buffer
}

// ReadTx is a non-blocking snapshot read transaction. A single ReadTx instance
// must be used by at most one goroutine at a time.
type ReadTx struct {
	pager       *Pager
	id          uint64
	snapshotLSN uint64
	meta        page.SuperblockMeta
	startedAt   time.Time
	prevReader  *ReadTx
	nextReader  *ReadTx
	pins        pinTable
	stackPCs    []uintptr
	managed     bool
	closed      bool
}

var _ PageReader = (*ReadTx)(nil)

// ID returns the monotonic pager-assigned reader identifier, or 0 if tx is nil.
func (tx *ReadTx) ID() uint64 {
	if tx == nil {
		return 0
	}
	return tx.id
}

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
	walBufStart       int64
	walWriteAttempted bool
	walRecords        []txFrameRec
	txSlots           map[page.ID][]int
	savepoints        []savepointRec
	curGen            uint64
	firstDirtyGen     map[page.ID]uint64
	undoFree          []*page.Buffer
	undoCount         int
	onCommitFns       []func()
	onTxRollbackFns   []func()
	beforeCommitFns   []func(context.Context) error
	rollbackFns       []func()
	freedPreTx        map[page.ID]struct{}
	freedCurrent      map[page.ID]struct{}
	freedNew          map[page.ID]struct{}
	allocatedFromBase map[page.ID]struct{}
	freelistOps       []freelistUndoOp
	pins              pinTable
	frameScratch      [walFrameStride]byte
	dirtySpills       uint64
	groupCommitSize   int
	startTime         time.Time
	commitSyncDur     time.Duration
	traceEmitted      bool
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

// IsActive reports whether this write transaction has neither committed nor rolled back.
func (tx *WriteTx) IsActive() bool {
	return tx != nil && tx.state == txActive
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

func (tx *WriteTx) walBufContains(offset int64, size int) bool {
	p := tx.pager
	return len(p.walWriteBuf) > 0 &&
		offset >= tx.walBufStart &&
		offset+int64(size) <= tx.walBufStart+int64(len(p.walWriteBuf))
}

func (tx *WriteTx) loadFromWALOrBuf(
	ctx context.Context,
	id page.ID,
	lsn uint64,
	walOffset int64,
	dst *page.Buffer,
) error {
	p := tx.pager
	if tx.walBufContains(walOffset, walFrameStride) {
		if err := checkContext(ctx); err != nil {
			return err
		}
		rel := walOffset - tx.walBufStart + WALFrameHeaderSize
		copy(dst[:], p.walWriteBuf[rel:rel+page.PageSize])
		return page.OpenPage(dst, dst, id, p.sb.DBSalt, p.usableSize, p.cipher)
	}
	return p.loadPageFromWAL(ctx, id, lsn, walOffset, dst)
}

func (tx *WriteTx) flushWALBuffer() error {
	p := tx.pager
	if len(p.walWriteBuf) == 0 {
		return nil
	}
	tx.walWriteAttempted = true
	n, err := p.walFile.WriteAt(p.walWriteBuf, tx.walBufStart)
	if n > 0 {
		p.updateWALSizeMax(tx.walBufStart + int64(n))
	}
	if err != nil || n != len(p.walWriteBuf) {
		if err == nil {
			err = vfs.ErrShortWrite
		}
		return err
	}
	p.walWriteBuf = p.walWriteBuf[:0]
	return nil
}

func (tx *WriteTx) appendWALBuffered(frame []byte) error {
	p := tx.pager
	if len(p.walWriteBuf) > 0 && tx.walBufStart+int64(len(p.walWriteBuf)) != tx.walWriteOffset {
		if err := tx.flushWALBuffer(); err != nil {
			return err
		}
	}
	if cap(p.walWriteBuf) < walWriteBatchBytes {
		grown := make([]byte, len(p.walWriteBuf), walWriteBatchBytes)
		copy(grown, p.walWriteBuf)
		p.walWriteBuf = grown
	}
	if len(p.walWriteBuf)+len(frame) > cap(p.walWriteBuf) {
		if err := tx.flushWALBuffer(); err != nil {
			return err
		}
		if len(frame) > cap(p.walWriteBuf) {
			tx.walWriteAttempted = true
			n, err := p.walFile.WriteAt(frame, tx.walWriteOffset)
			if n > 0 {
				p.updateWALSizeMax(tx.walWriteOffset + int64(n))
			}
			if err != nil || n != len(frame) {
				if err == nil {
					err = vfs.ErrShortWrite
				}
				return err
			}
			p.walFramesWritten.Add(1)
			return nil
		}
	}
	if len(p.walWriteBuf) == 0 {
		tx.walBufStart = tx.walWriteOffset
	}
	p.walWriteBuf = append(p.walWriteBuf, frame...)
	p.updateWALSizeMax(tx.walWriteOffset + int64(len(frame)))
	p.walFramesWritten.Add(1)
	return nil
}

func (tx *WriteTx) spillPage(ctx context.Context, id page.ID, buf *page.Buffer) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	tx.dirtySpills++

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
		if tx.walBufContains(top.walOffset, len(tx.frameScratch)) {
			rel := top.walOffset - tx.walBufStart
			copy(tx.pager.walWriteBuf[rel:rel+int64(len(tx.frameScratch))], tx.frameScratch[:])
		} else {
			tx.walWriteAttempted = true
			if err := writeFullAt(tx.pager.walFile, tx.frameScratch[:], top.walOffset); err != nil {
				return 0, err
			}
		}

		top.torn = false
		top.hdrCRC = hdrCRC
		top.payloadCRC = payloadCRC
		tx.pager.inPlaceSlotReuses.Add(1)
		tx.pager.walFramesWritten.Add(1)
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

	if err := tx.appendWALBuffered(tx.frameScratch[:]); err != nil {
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
	return tx.pager.pool.writerReadPageTracked(
		ctx,
		&tx.pager.stateMu,
		tx.pager.walIndex,
		tx.id,
		tx.baseSnapshotLSN,
		tx.meta.TotalPages,
		&tx.pins,
		tx.spillLookup,
		tx.loadFromWALOrBuf,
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
	return tx.pager.pool.writerWritePageTracked(
		ctx,
		&tx.pager.stateMu,
		tx.pager.walIndex,
		tx.id,
		tx.baseSnapshotLSN,
		tx.meta.TotalPages,
		&tx.pins,
		tx.spillLookup,
		tx.loadFromWALOrBuf,
		tx.captureHookFor(id),
		tx.recordFirstDirty,
		id,
	)
}

func (tx *WriteTx) allocUndoBuf() *page.Buffer {
	if n := len(tx.undoFree); n > 0 {
		b := tx.undoFree[n-1]
		tx.undoFree[n-1] = nil
		tx.undoFree = tx.undoFree[:n-1]
		return b
	}
	return new(page.Buffer)
}

func (tx *WriteTx) freeUndoBuf(b *page.Buffer) {
	if b == nil {
		return
	}
	if len(tx.undoFree) < 16 {
		tx.undoFree = append(tx.undoFree, b)
	}
}

func (tx *WriteTx) recordFirstDirty(id page.ID) {
	if tx.firstDirtyGen == nil {
		tx.firstDirtyGen = make(map[page.ID]uint64)
	}
	if _, ok := tx.firstDirtyGen[id]; !ok {
		tx.firstDirtyGen[id] = tx.curGen
	}
}

func (tx *WriteTx) needsBeforeImage(id page.ID) bool {
	if len(tx.savepoints) == 0 || tx.firstDirtyGen == nil {
		return false
	}
	gen, ok := tx.firstDirtyGen[id]
	if !ok {
		return false
	}
	top := &tx.savepoints[len(tx.savepoints)-1]
	if gen > top.savedGen {
		return false
	}
	return top.beforeImages[id] == nil
}

func (tx *WriteTx) captureHookFor(id page.ID) func(*page.Buffer) {
	if !tx.needsBeforeImage(id) {
		return nil
	}
	return func(src *page.Buffer) {
		tx.captureBeforeImage(id, src)
	}
}

func (tx *WriteTx) captureBeforeImage(id page.ID, src *page.Buffer) {
	if len(tx.savepoints) == 0 || src == nil {
		return
	}
	top := &tx.savepoints[len(tx.savepoints)-1]
	if top.beforeImages == nil {
		top.beforeImages = make(map[page.ID]*page.Buffer)
	}
	if top.beforeImages[id] != nil {
		return
	}
	buf := tx.allocUndoBuf()
	*buf = *src
	top.beforeImages[id] = buf
	tx.undoCount++
}

func (tx *WriteTx) ensureBeforeImage(ctx context.Context, id page.ID) error {
	if !tx.needsBeforeImage(id) {
		return nil
	}
	v, err := tx.ReadPage(ctx, id)
	if err != nil {
		return err
	}
	tx.captureBeforeImage(id, v.h.buf)
	v.Release()
	return nil
}

func (tx *WriteTx) clearAllUndoState() {
	for i := range tx.savepoints {
		for pid, buf := range tx.savepoints[i].beforeImages {
			tx.freeUndoBuf(buf)
			delete(tx.savepoints[i].beforeImages, pid)
		}
		tx.savepoints[i].beforeImages = nil
	}
	tx.undoCount = 0
	clear(tx.firstDirtyGen)
}

func (tx *WriteTx) lastSpilledLSN(id page.ID) uint64 {
	indices := tx.txSlots[id]
	if len(indices) == 0 {
		return 0
	}
	return tx.walRecords[indices[len(indices)-1]].lsn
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

// Savepoint records a named rollback point without eagerly flushing dirty pages to WAL.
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
	if err := tx.spillIfUndoBudgetExceeded(ctx); err != nil {
		return err
	}
	savedGen := tx.curGen
	tx.curGen++
	tx.savepoints = append(tx.savepoints, savepointRec{
		name:            name,
		savedGen:        savedGen,
		targetLSN:       tx.nextLSN - 1,
		walOffset:       tx.walWriteOffset,
		walRecLen:       len(tx.walRecords),
		meta:            tx.meta,
		onCommitLen:     len(tx.onCommitFns),
		beforeCommitLen: len(tx.beforeCommitFns),
		rollbackFnLen:   len(tx.rollbackFns),
		freelistOpsLen:  len(tx.freelistOps),
	})
	return nil
}

func (tx *WriteTx) spillIfUndoBudgetExceeded(ctx context.Context) error {
	limit := max(tx.pager.pool.maxDirtyFrames, 128)
	if tx.undoCount < limit {
		return nil
	}
	if err := tx.pager.pool.flushAllDirty(ctx, tx.id); err != nil {
		return err
	}
	for i := range tx.walRecords {
		if tx.walRecords[i].torn {
			return ErrCorruptWAL
		}
	}
	return nil
}

// RollbackTo reverts transaction state back to the most recent savepoint named name.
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

func (tx *WriteTx) pushInternalSavepoint(ctx context.Context) (int, error) {
	if err := tx.spillIfUndoBudgetExceeded(ctx); err != nil {
		return -1, err
	}
	savedGen := tx.curGen
	tx.curGen++
	spIdx := len(tx.savepoints)
	tx.savepoints = append(tx.savepoints, savepointRec{
		internal:        true,
		savedGen:        savedGen,
		targetLSN:       tx.nextLSN - 1,
		walOffset:       tx.walWriteOffset,
		walRecLen:       len(tx.walRecords),
		meta:            tx.meta,
		onCommitLen:     len(tx.onCommitFns),
		beforeCommitLen: len(tx.beforeCommitFns),
		rollbackFnLen:   len(tx.rollbackFns),
		freelistOpsLen:  len(tx.freelistOps),
	})
	return spIdx, nil
}

func (tx *WriteTx) promoteSavepointsFrom(startIdx int) {
	var parent *savepointRec
	if startIdx > 0 {
		parent = &tx.savepoints[startIdx-1]
	}
	for k := startIdx; k < len(tx.savepoints); k++ {
		sp := &tx.savepoints[k]
		for pid, buf := range sp.beforeImages {
			tx.undoCount--
			if parent != nil {
				if gen, ok := tx.firstDirtyGen[pid]; ok && gen <= parent.savedGen {
					if parent.beforeImages == nil {
						parent.beforeImages = make(map[page.ID]*page.Buffer)
					}
					if parent.beforeImages[pid] == nil {
						parent.beforeImages[pid] = buf
						tx.undoCount++
						continue
					}
				}
			}
			tx.freeUndoBuf(buf)
		}
		sp.beforeImages = nil
	}
	rbStart := tx.savepoints[startIdx].rollbackFnLen
	tx.savepoints = tx.savepoints[:startIdx]
	if parent == nil && rbStart < len(tx.rollbackFns) {
		clear(tx.rollbackFns[rbStart:])
		tx.rollbackFns = tx.rollbackFns[:rbStart]
	}
}

func (tx *WriteTx) popInternalSavepoint(spIdx int) {
	if spIdx >= 0 && spIdx < len(tx.savepoints) {
		tx.promoteSavepointsFrom(spIdx)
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

	// 1. Collect earliest beforeImages across spIdx..top for pages born at or before sp.savedGen.
	var restored map[page.ID]*page.Buffer
	for k := len(tx.savepoints) - 1; k >= spIdx; k-- {
		for pid, buf := range tx.savepoints[k].beforeImages {
			tx.undoCount--
			if gen, ok := tx.firstDirtyGen[pid]; ok && gen <= sp.savedGen {
				if restored == nil {
					restored = make(map[page.ID]*page.Buffer)
				}
				if prev, exists := restored[pid]; exists {
					tx.freeUndoBuf(prev)
				}
				restored[pid] = buf
			} else {
				tx.freeUndoBuf(buf)
			}
		}
		tx.savepoints[k].beforeImages = nil
	}
	tx.savepoints = tx.savepoints[:spIdx+1]
	// sp.savedGen remains valid if caller mutates and calls RollbackTo(spIdx) again,
	// because tx.curGen > sp.savedGen and Step 4 removes all gen > sp.savedGen.
	savedGen := sp.savedGen

	// 2. Preserve any pre-savepoint dirty page spilled and evicted during the rolled-back savepoint
	// BEFORE truncating WAL records past sp.walRecLen.
	if sp.walRecLen < len(tx.walRecords) {
		type evictedRec struct {
			lsn uint64
			off int64
		}
		var needReload map[page.ID]evictedRec
		for i := sp.walRecLen; i < len(tx.walRecords); i++ {
			rec := tx.walRecords[i]
			pid := rec.pageID
			if pid < 1 {
				continue
			}
			if gen, ok := tx.firstDirtyGen[pid]; !ok || gen > savedGen {
				continue
			}
			if restored != nil && restored[pid] != nil {
				continue
			}
			if tx.pager.pool.hasDirtySlot(tx.id, pid) {
				continue
			}
			if needReload == nil {
				needReload = make(map[page.ID]evictedRec)
			}
			needReload[pid] = evictedRec{lsn: rec.lsn, off: rec.walOffset}
		}
		for pid, rec := range needReload {
			buf := tx.allocUndoBuf()
			if err := tx.loadFromWALOrBuf(ctx, pid, rec.lsn, rec.off, buf); err != nil {
				tx.freeUndoBuf(buf)
				for _, b := range restored {
					tx.freeUndoBuf(b)
				}
				dirtyPages := tx.dirtyPageCount()
				broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
				tx.pager.fenceBroken(broken)
				tx.clearAllUndoState()
				tx.pager.pool.discardDirtySlots(tx.id)
				tx.finishRolledBack(dirtyPages, broken)
				return broken
			}
			if restored == nil {
				restored = make(map[page.ID]*page.Buffer)
			}
			restored[pid] = buf
		}
	}

	// 3. Truncate txSlots / walRecords back to sp.walRecLen so lastSpilledLSN reflects pre-sp WAL state.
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

	// 4. Discard dirty slots born after savedGen and restore needsWALFlush/slotLSN on kept spilled slots.
	tx.pager.pool.rollbackDirtySlots(
		tx.id,
		sp.targetLSN,
		func(id page.ID) bool {
			gen, ok := tx.firstDirtyGen[id]
			return !ok || gen > savedGen
		},
		tx.lastSpilledLSN,
	)
	for pid, gen := range tx.firstDirtyGen {
		if gen > savedGen {
			delete(tx.firstDirtyGen, pid)
		}
	}

	// 5. Rewind metadata & truncate WAL back to sp.walOffset BEFORE restoreDirtySlot,
	// so any pool-pressure spill triggered by restoreDirtySlot appends at sp.walOffset.
	tx.meta = sp.meta
	clear(tx.onCommitFns[sp.onCommitLen:])
	tx.onCommitFns = tx.onCommitFns[:sp.onCommitLen]
	clear(tx.beforeCommitFns[sp.beforeCommitLen:])
	tx.beforeCommitFns = tx.beforeCommitFns[:sp.beforeCommitLen]
	tx.undoFreelistOpsTo(sp.freelistOpsLen)

	tx.walWriteOffset = sp.walOffset
	tx.nextLSN = sp.targetLSN + 1

	if len(tx.pager.walWriteBuf) > 0 {
		if sp.walOffset >= tx.walBufStart &&
			sp.walOffset <= tx.walBufStart+int64(len(tx.pager.walWriteBuf)) {
			tx.pager.walWriteBuf = tx.pager.walWriteBuf[:sp.walOffset-tx.walBufStart]
		} else {
			tx.pager.walWriteBuf = tx.pager.walWriteBuf[:0]
		}
	}

	walSize, err := tx.pager.walFile.Size()
	if err == nil && walSize > sp.walOffset {
		err = tx.pager.walFile.Truncate(sp.walOffset)
	}
	if err != nil {
		for _, rem := range restored {
			tx.freeUndoBuf(rem)
		}
		dirtyPages := tx.dirtyPageCount()
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.clearAllUndoState()
		tx.pager.pool.discardDirtySlots(tx.id)
		tx.finishRolledBack(dirtyPages, broken)
		return broken
	}
	tx.pager.walSizeBytes.Store(sp.walOffset)

	// 6. Restore captured beforeImages into the buffer pool with needsWALFlush=true.
	for pid, buf := range restored {
		prevLSN := tx.lastSpilledLSN(pid)
		if err := tx.pager.pool.restoreDirtySlot(ctx, tx.id, pid, buf, prevLSN); err != nil {
			tx.freeUndoBuf(buf)
			delete(restored, pid)
			for _, rem := range restored {
				tx.freeUndoBuf(rem)
			}
			dirtyPages := tx.dirtyPageCount()
			broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
			tx.pager.fenceBroken(broken)
			tx.clearAllUndoState()
			tx.pager.pool.discardDirtySlots(tx.id)
			tx.finishRolledBack(dirtyPages, broken)
			return broken
		}
		tx.freeUndoBuf(buf)
		delete(restored, pid)
	}
	rbStart := sp.rollbackFnLen
	for i := len(tx.rollbackFns) - 1; i >= rbStart; i-- {
		if fn := tx.rollbackFns[i]; fn != nil {
			fn()
		}
	}
	if rbStart < len(tx.rollbackFns) {
		clear(tx.rollbackFns[rbStart:])
		tx.rollbackFns = tx.rollbackFns[:rbStart]
	}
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
			tx.promoteSavepointsFrom(i)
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

// OnTxRollback registers fn to run if the entire WriteTx rolls back.
func (tx *WriteTx) OnTxRollback(fn func()) {
	if tx != nil && tx.state == txActive && fn != nil {
		tx.onTxRollbackFns = append(tx.onTxRollbackFns, fn)
	}
}

// OnSavepointRollback registers fn to run if the current savepoint is rolled back.
func (tx *WriteTx) OnSavepointRollback(fn func()) {
	if tx != nil && tx.state == txActive && fn != nil {
		tx.rollbackFns = append(tx.rollbackFns, fn)
	}
}

// BeforeCommit registers fn to run at the start of Commit before WAL framing.
func (tx *WriteTx) BeforeCommit(fn func(context.Context) error) {
	if tx != nil && tx.state == txActive && fn != nil {
		tx.beforeCommitFns = append(tx.beforeCommitFns, fn)
	}
}

// FlushBeforeCommit invokes registered BeforeCommit callbacks immediately without clearing them.
func (tx *WriteTx) FlushBeforeCommit(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	for _, fn := range tx.beforeCommitFns {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (tx *WriteTx) dirtyPageCount() int {
	if tx == nil || tx.pager == nil || tx.pager.commitTrace == nil {
		return 0
	}
	if len(tx.txSlots) == 0 {
		return len(tx.firstDirtyGen)
	}
	if len(tx.firstDirtyGen) == 0 {
		return len(tx.txSlots)
	}
	n := len(tx.firstDirtyGen)
	for id := range tx.txSlots {
		if _, ok := tx.firstDirtyGen[id]; !ok {
			n++
		}
	}
	return n
}

func (tx *WriteTx) emitCommitTrace(committed bool, dirtyPages int, err error) {
	if tx == nil || tx.pager == nil || tx.pager.commitTrace == nil || tx.traceEmitted {
		return
	}
	tx.traceEmitted = true
	var dur time.Duration
	if !tx.startTime.IsZero() {
		dur = tx.pager.nowFn().Sub(tx.startTime)
	}
	tx.pager.commitTrace(CommitTraceInfo{
		GroupCommitSize:    max(1, tx.groupCommitSize),
		DirtyPages:         dirtyPages,
		DirtySpills:        tx.dirtySpills,
		CommitSyncDuration: tx.commitSyncDur,
		Duration:           dur,
		Committed:          committed,
		Err:                err,
	})
}

func (tx *WriteTx) finishRolledBack(dirtyPages int, err error) {
	rbCallbacks := tx.onTxRollbackFns
	tx.onTxRollbackFns = nil
	tx.pager.stateMu.Lock()
	tx.state = txRolledBack
	tx.pager.activeWriteTx = nil
	tx.pager.stateMu.Unlock()
	for _, fn := range rbCallbacks {
		fn()
	}
	tx.emitCommitTrace(false, dirtyPages, err)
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

	dirtyPages := tx.dirtyPageCount()
	tx.pins.releaseAll()
	tx.clearAllUndoState()
	tx.pager.walWriteBuf = tx.pager.walWriteBuf[:0]
	tx.pager.pool.discardDirtySlots(tx.id)
	tx.meta = tx.startMeta
	clear(tx.onCommitFns)
	tx.onCommitFns = nil
	clear(tx.beforeCommitFns)
	tx.beforeCommitFns = nil
	clear(tx.rollbackFns)
	tx.rollbackFns = nil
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
		tx.finishRolledBack(dirtyPages, broken)
		return broken
	}

	tx.pager.walSizeBytes.Store(tx.walStartOffset)
	tx.finishRolledBack(dirtyPages, nil)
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

	unwindErr := func(err error) error {
		if rbErr := tx.rollbackInternal(); rbErr != nil {
			return rbErr
		}
		return err
	}

	for _, fn := range tx.beforeCommitFns {
		if err := fn(ctx); err != nil {
			return unwindErr(err)
		}
	}
	if tx.PinnedCount() > 0 {
		return unwindErr(ErrPinnedPages)
	}

	// Empty fast-path: zero WAL writes or syncs.
	if len(tx.walRecords) == 0 && !tx.pager.pool.hasDirtyForTx(tx.id) && tx.meta == tx.startMeta &&
		len(tx.freedCurrent) == 0 && len(tx.allocatedFromBase) == 0 {
		callbacks := tx.onCommitFns
		tx.onCommitFns = nil
		clear(tx.onTxRollbackFns)
		tx.onTxRollbackFns = nil
		clear(tx.beforeCommitFns)
		tx.beforeCommitFns = nil
		clear(tx.rollbackFns)
		tx.rollbackFns = nil
		tx.clearAllUndoState()
		tx.savepoints = nil
		tx.pager.stateMu.Lock()
		tx.state = txCommitted
		tx.pager.activeWriteTx = nil
		tx.pager.stateMu.Unlock()
		for _, fn := range callbacks {
			fn()
		}
		tx.emitCommitTrace(true, 0, nil)
		<-tx.pager.writeSem
		tx.pager.maybeWakeAutoCheckpoint()
		return nil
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

	// Step 3b: Flush coalesced WAL buffer before durability sync.
	if trace.IsEnabled() {
		reg := trace.StartRegion(traceCtx(ctx), "ghala.wal_commit_flush")
		err = tx.flushWALBuffer()
		reg.End()
	} else {
		err = tx.flushWALBuffer()
	}
	if err != nil {
		return unwindErr(err)
	}

	// Step 4: Durability Sync (post-commit failure fences ErrPagerBroken without truncating WAL).
	var syncStart time.Time
	if tx.pager.commitTrace != nil {
		syncStart = tx.pager.nowFn()
	}
	if trace.IsEnabled() {
		reg := trace.StartRegion(traceCtx(ctx), "ghala.wal_commit_sync")
		err = tx.syncCommittedWAL()
		reg.End()
	} else {
		err = tx.syncCommittedWAL()
	}
	if tx.pager.commitTrace != nil {
		tx.commitSyncDur = tx.pager.nowFn().Sub(syncStart)
	}
	if err != nil {
		dirtyPages := tx.dirtyPageCount()
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.clearAllUndoState()
		tx.pager.pool.discardDirtySlots(tx.id)
		tx.finishRolledBack(dirtyPages, broken)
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

	if err := tx.appendWALBuffered(tx.frameScratch[:]); err != nil {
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

	if err := tx.appendWALBuffered(hdr[:]); err != nil {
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
		tx.clearAllUndoState()
		p.pool.discardDirtySlots(tx.id)
		tx.resetFreelistState()
		tx.state = txRolledBack
		rbCallbacks := tx.onTxRollbackFns
		tx.onTxRollbackFns = nil
		for _, fn := range rbCallbacks {
			fn()
		}
		tx.emitCommitTrace(false, len(versions), err)
		<-p.writeSem
		return err
	}
	dirtyPages := len(committedMap)
	p.publishFreelistCommitLocked(commitLSN, tx)
	p.pool.commitSlots(tx.id, committedMap)
	p.nextLSN = tx.nextLSN
	p.walWriteOffset = tx.walWriteOffset
	p.walFramesCommitted.Add(uint64(len(tx.walRecords) + 1))
	tx.state = txCommitted
	p.activeWriteTx = nil
	p.stateMu.Unlock()

	p.checkEncryptedNonceBudgetWarn(p.cipher)

	callbacks := tx.onCommitFns
	tx.onCommitFns = nil
	clear(tx.onTxRollbackFns)
	tx.onTxRollbackFns = nil
	clear(tx.beforeCommitFns)
	tx.beforeCommitFns = nil
	clear(tx.rollbackFns)
	tx.rollbackFns = nil
	tx.clearAllUndoState()
	tx.savepoints = nil
	tx.walRecords = nil
	clear(tx.txSlots)
	tx.resetFreelistState()

	for _, fn := range callbacks {
		fn()
	}
	tx.emitCommitTrace(true, dirtyPages, nil)
	<-p.writeSem
	p.maybeWakeAutoCheckpoint()
	return nil
}
