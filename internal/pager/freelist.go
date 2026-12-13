package pager

import (
	"context"
	"errors"
	"fmt"
	"math"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

const freeBitmapChunkPages = 4096

type freeBitmap struct {
	chunks map[uint32]*[64]uint64
}

func (b *freeBitmap) Has(id page.ID) bool {
	if b == nil || len(b.chunks) == 0 {
		return false
	}
	v := uint32(id)
	chunk, ok := b.chunks[v/freeBitmapChunkPages]
	if !ok {
		return false
	}
	rem := v % freeBitmapChunkPages
	return (chunk[rem/64] & (uint64(1) << (rem % 64))) != 0
}

func (b *freeBitmap) Set(id page.ID) {
	if b.chunks == nil {
		b.chunks = make(map[uint32]*[64]uint64)
	}
	v := uint32(id)
	chunkIdx := v / freeBitmapChunkPages
	chunk, ok := b.chunks[chunkIdx]
	if !ok {
		chunk = new([64]uint64)
		b.chunks[chunkIdx] = chunk
	}
	rem := v % freeBitmapChunkPages
	chunk[rem/64] |= uint64(1) << (rem % 64)
}

func (b *freeBitmap) Clear(id page.ID) {
	if b == nil || len(b.chunks) == 0 {
		return
	}
	v := uint32(id)
	chunkIdx := v / freeBitmapChunkPages
	chunk, ok := b.chunks[chunkIdx]
	if !ok {
		return
	}
	rem := v % freeBitmapChunkPages
	chunk[rem/64] &^= uint64(1) << (rem % 64)
	for _, w := range chunk {
		if w != 0 {
			return
		}
	}
	delete(b.chunks, chunkIdx)
}

type pendingFreeBatch struct {
	commitLSN uint64
	ids       []page.ID
}

type freelistUndoKind uint8

const (
	undoFreePreTx freelistUndoKind = iota
	undoFreeNew
	undoAllocBase
	undoAllocNew
)

type freelistUndoOp struct {
	op freelistUndoKind
	id page.ID
}

func wrapFreeListReadErr(err error) error {
	if errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, ErrInvalidPageID) {
		return fmt.Errorf("%w: %w", ErrCorruptFreeList, err)
	}
	return err
}

func (p *Pager) oldestReaderSnapshotLSNLocked() uint64 {
	if p.readerHead == nil {
		return math.MaxUint64
	}
	return p.readerHead.snapshotLSN
}

func (p *Pager) promotePendingFreeLocked() {
	if len(p.pendingFree) == 0 {
		return
	}
	minReaderLSN := p.oldestReaderSnapshotLSNLocked()
	popped := 0
	for popped < len(p.pendingFree) && p.pendingFree[popped].commitLSN <= minReaderLSN {
		batch := p.pendingFree[popped]
		for _, id := range batch.ids {
			if curLSN, ok := p.pendingSet[id]; ok && curLSN == batch.commitLSN {
				delete(p.pendingSet, id)
			}
		}
		n := uint32(len(batch.ids))
		p.pendingCount -= n
		p.availCount += n
		p.pendingFree[popped].ids = nil
		popped++
	}
	if popped == 0 {
		return
	}
	if popped == len(p.pendingFree) {
		p.pendingFree = nil
		return
	}
	rem := copy(p.pendingFree, p.pendingFree[popped:])
	clear(p.pendingFree[rem:])
	p.pendingFree = p.pendingFree[:rem]
}

func (p *Pager) ensureFreeBitmapLoaded(ctx context.Context) error {
	if p.freeBitmapLoaded {
		return nil
	}

	p.stateMu.RLock()
	baseLSN, baseMeta := p.walIndex.LatestSnapshot()
	p.stateMu.RUnlock()

	if (baseMeta.FreeListHead == 0) != (baseMeta.FreeListTotalPages == 0) ||
		baseMeta.FreeListTotalPages >= baseMeta.TotalPages {
		return ErrCorruptFreeList
	}
	if baseMeta.FreeListHead == 0 {
		p.freeBitmap = freeBitmap{}
		p.freeBitmapLoaded = true
		return nil
	}

	var tmpBitmap freeBitmap
	var tmpPins pinTable
	tmpPins.init(p.pool)
	defer tmpPins.releaseAll()

	count := uint32(0)
	cur := baseMeta.FreeListHead
	for cur != 0 {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if cur == page.SuperblockPageID ||
			uint32(cur) >= baseMeta.TotalPages ||
			cur == baseMeta.SchemaRootPageID ||
			tmpBitmap.Has(cur) ||
			count >= baseMeta.FreeListTotalPages {
			return ErrCorruptFreeList
		}
		tmpBitmap.Set(cur)
		count++

		view, err := p.pool.readPage(
			ctx,
			&p.stateMu,
			p.walIndex,
			baseLSN,
			baseMeta.TotalPages,
			&tmpPins,
			cur,
		)
		if err != nil {
			return wrapFreeListReadErr(err)
		}

		nextTrunk, entryCount, err := validateTrunkView(
			view,
			p.usableSize,
			baseMeta.TotalPages,
			baseMeta.SchemaRootPageID,
		)
		if err != nil {
			view.Release()
			return err
		}
		if uint64(count)+uint64(entryCount) > uint64(baseMeta.FreeListTotalPages) {
			view.Release()
			return ErrCorruptFreeList
		}

		usable := view.RawUsable()
		for i := range entryCount {
			entry, err := page.ReadFreeListTrunkEntry(usable, i)
			if err != nil ||
				entry == page.SuperblockPageID ||
				uint32(entry) >= baseMeta.TotalPages ||
				entry == baseMeta.SchemaRootPageID ||
				tmpBitmap.Has(entry) {
				view.Release()
				return ErrCorruptFreeList
			}
			tmpBitmap.Set(entry)
			count++
		}
		view.Release()
		cur = nextTrunk
	}

	if count != baseMeta.FreeListTotalPages {
		return ErrCorruptFreeList
	}
	p.freeBitmap = tmpBitmap
	p.freeBitmapLoaded = true
	return nil
}

func validateTrunkView(
	view PageView,
	usableSize int,
	totalPages uint32,
	schemaRoot page.ID,
) (nextTrunk page.ID, entryCount uint32, err error) {
	if view.Kind() != page.KindFreeListTrunk || view.Flags() != 0 {
		return 0, 0, ErrCorruptFreeList
	}
	nextTrunk, entryCount, err = page.ReadFreeListTrunkHeader(view.RawUsable())
	if err != nil {
		return 0, 0, ErrCorruptFreeList
	}
	if int(entryCount) > page.MaxFreeListEntries(usableSize) {
		return 0, 0, ErrCorruptFreeList
	}
	if nextTrunk != 0 && (uint32(nextTrunk) >= totalPages || nextTrunk == schemaRoot) {
		return 0, 0, ErrCorruptFreeList
	}
	return nextTrunk, entryCount, nil
}

func (p *Pager) publishFreelistCommitLocked(commitLSN uint64, tx *WriteTx) {
	p.promotePendingFreeLocked()
	if p.freeBitmapLoaded {
		for id := range tx.allocatedFromBase {
			p.freeBitmap.Clear(id)
		}
		for id := range tx.freedCurrent {
			p.freeBitmap.Set(id)
		}
	}
	p.availCount -= uint32(len(tx.allocatedFromBase))
	if len(tx.freedCurrent) == 0 {
		return
	}
	if p.readerHead == nil {
		p.availCount += uint32(len(tx.freedCurrent))
		return
	}
	ids := make([]page.ID, 0, len(tx.freedCurrent))
	for id := range tx.freedCurrent {
		ids = append(ids, id)
		p.pendingSet[id] = commitLSN
	}
	p.pendingFree = append(p.pendingFree, pendingFreeBatch{
		commitLSN: commitLSN,
		ids:       ids,
	})
	p.pendingCount += uint32(len(ids))
}

func (tx *WriteTx) availNow() uint32 {
	tx.pager.stateMu.RLock()
	avail := tx.pager.availCount
	tx.pager.stateMu.RUnlock()
	return avail - uint32(len(tx.allocatedFromBase)) + uint32(len(tx.freedNew))
}

func (tx *WriteTx) isFreeInTx(id page.ID) bool {
	if _, ok := tx.freedCurrent[id]; ok {
		return true
	}
	if tx.pager.freeBitmap.Has(id) {
		_, allocated := tx.allocatedFromBase[id]
		return !allocated
	}
	return false
}

func (tx *WriteTx) isPendingLocked(id page.ID) bool {
	if _, ok := tx.pager.pendingSet[id]; ok {
		return true
	}
	_, ok := tx.freedPreTx[id]
	return ok
}

func (tx *WriteTx) recordFree(id page.ID) {
	tx.freedCurrent[id] = struct{}{}
	if uint32(id) < tx.preTxTotalPages {
		tx.freedPreTx[id] = struct{}{}
		tx.freelistOps = append(tx.freelistOps, freelistUndoOp{op: undoFreePreTx, id: id})
	} else {
		tx.freedNew[id] = struct{}{}
		tx.freelistOps = append(tx.freelistOps, freelistUndoOp{op: undoFreeNew, id: id})
	}
}

func (tx *WriteTx) recordAlloc(id page.ID) {
	if uint32(id) >= tx.preTxTotalPages {
		delete(tx.freedNew, id)
		delete(tx.freedCurrent, id)
		tx.freelistOps = append(tx.freelistOps, freelistUndoOp{op: undoAllocNew, id: id})
		return
	}
	tx.allocatedFromBase[id] = struct{}{}
	tx.freelistOps = append(tx.freelistOps, freelistUndoOp{op: undoAllocBase, id: id})
}

func (tx *WriteTx) undoFreelistOpsTo(targetLen int) {
	for i := len(tx.freelistOps) - 1; i >= targetLen; i-- {
		u := tx.freelistOps[i]
		switch u.op {
		case undoFreePreTx:
			delete(tx.freedPreTx, u.id)
			delete(tx.freedCurrent, u.id)
		case undoFreeNew:
			delete(tx.freedNew, u.id)
			delete(tx.freedCurrent, u.id)
		case undoAllocBase:
			delete(tx.allocatedFromBase, u.id)
		case undoAllocNew:
			tx.freedNew[u.id] = struct{}{}
			tx.freedCurrent[u.id] = struct{}{}
		}
	}
	tx.freelistOps = tx.freelistOps[:targetLen]
}

func (tx *WriteTx) resetFreelistState() {
	clear(tx.freedPreTx)
	clear(tx.freedCurrent)
	clear(tx.freedNew)
	clear(tx.allocatedFromBase)
	tx.freelistOps = nil
}

func (tx *WriteTx) freePageImpl(ctx context.Context, id page.ID) error {
	if id == page.SuperblockPageID ||
		uint32(id) >= tx.meta.TotalPages ||
		id == tx.meta.SchemaRootPageID {
		return ErrInvalidPageID
	}
	if tx.pins.hasAnyPin(id) {
		return ErrPinnedPages
	}
	if err := tx.pager.ensureFreeBitmapLoaded(ctx); err != nil {
		return err
	}
	if tx.isFreeInTx(id) {
		return ErrDoubleFree
	}
	if tx.meta.FreeListTotalPages >= tx.meta.TotalPages-1 {
		return ErrCorruptFreeList
	}
	if err := tx.ensureBeforeImage(ctx, id); err != nil {
		return err
	}

	head := tx.meta.FreeListHead
	if head != 0 {
		if uint32(head) >= tx.meta.TotalPages || head == tx.meta.SchemaRootPageID {
			return ErrCorruptFreeList
		}
		vHead, err := tx.ReadPage(ctx, head)
		if err != nil {
			return wrapFreeListReadErr(err)
		}
		nextTrunk, entryCount, err := validateTrunkView(
			vHead,
			tx.pager.usableSize,
			tx.meta.TotalPages,
			tx.meta.SchemaRootPageID,
		)
		vHead.Release()
		if err != nil {
			return err
		}

		if int(entryCount) < page.MaxFreeListEntries(tx.pager.usableSize) {
			wHead, err := tx.WritePage(ctx, head)
			if err != nil {
				return err
			}
			usable := wHead.RawUsable()
			if err := page.WriteFreeListTrunkHeader(usable, nextTrunk, entryCount+1); err != nil {
				wHead.Release()
				return ErrCorruptFreeList
			}
			if err := page.WriteFreeListTrunkEntry(usable, entryCount, id); err != nil {
				wHead.Release()
				return ErrCorruptFreeList
			}
			wHead.Release()

			tx.pager.pool.scrubDirtySlotIfPresent(tx.id, id, page.KindFreeListTrunk)
			tx.meta.FreeListTotalPages++
			tx.recordFree(id)
			return nil
		}
	}

	dstSlotIdx, err := tx.pager.pool.reserveBlindSlot(ctx, tx.id, 1)
	if err != nil {
		return err
	}
	if _, err := tx.pager.pool.installBlindOverwriteSlot(
		tx.id,
		id,
		dstSlotIdx,
		page.KindFreeListTrunk,
		false,
		&tx.pins,
		func(usable []byte) {
			_ = page.WriteFreeListTrunkHeader(usable, head, 0)
		},
	); err != nil {
		return err
	}
	tx.recordFirstDirty(id)
	tx.meta.FreeListHead = id
	tx.meta.FreeListTotalPages++
	tx.recordFree(id)
	return nil
}

func (tx *WriteTx) allocPageFromFreelist(ctx context.Context, kind page.Kind) (WritablePage, error) {
	if tx.availNow() == 0 {
		return tx.pager.pool.writerAllocPageTracked(
			ctx, tx.id, &tx.meta.TotalPages, &tx.pins, tx.recordFirstDirty, kind,
		)
	}
	if err := tx.pager.ensureFreeBitmapLoaded(ctx); err != nil {
		return WritablePage{}, err
	}

	prevTrunk := page.ID(0)
	curTrunk := tx.meta.FreeListHead
	steps := uint32(0)

	for {
		if err := checkContext(ctx); err != nil {
			return WritablePage{}, err
		}
		if curTrunk == page.SuperblockPageID ||
			uint32(curTrunk) >= tx.meta.TotalPages ||
			curTrunk == tx.meta.SchemaRootPageID ||
			steps >= tx.meta.FreeListTotalPages {
			return WritablePage{}, ErrCorruptFreeList
		}

		v, err := tx.ReadPage(ctx, curTrunk)
		if err != nil {
			return WritablePage{}, wrapFreeListReadErr(err)
		}
		nextTrunk, entryCount, err := validateTrunkView(
			v,
			tx.pager.usableSize,
			tx.meta.TotalPages,
			tx.meta.SchemaRootPageID,
		)
		if err != nil {
			v.Release()
			return WritablePage{}, err
		}

		var lastEntry page.ID
		usable := v.RawUsable()
		for i := range entryCount {
			entry, err := page.ReadFreeListTrunkEntry(usable, i)
			if err != nil ||
				entry == page.SuperblockPageID ||
				uint32(entry) >= tx.meta.TotalPages ||
				entry == tx.meta.SchemaRootPageID {
				v.Release()
				return WritablePage{}, ErrCorruptFreeList
			}
			lastEntry = entry
		}

		leafIdx := -1
		var freeID page.ID
		var curPending bool
		tx.pager.stateMu.RLock()
		if entryCount > 0 && len(tx.pager.pendingSet) == 0 && len(tx.freedPreTx) == 0 {
			leafIdx = int(entryCount) - 1
			freeID = lastEntry
			curPending = false
		} else {
			for i := int(entryCount) - 1; i >= 0; i-- {
				entry, _ := page.ReadFreeListTrunkEntry(usable, uint32(i))
				if !tx.isPendingLocked(entry) {
					leafIdx = i
					freeID = entry
					break
				}
			}
			curPending = tx.isPendingLocked(curTrunk)
		}
		tx.pager.stateMu.RUnlock()

		if leafIdx >= 0 {
			v.Release()
			return tx.allocPopLeaf(ctx, kind, curTrunk, nextTrunk, entryCount, leafIdx, freeID, lastEntry)
		}
		if !curPending {
			if entryCount == 0 {
				v.Release()
				return tx.allocPopEmptyTrunk(ctx, kind, prevTrunk, curTrunk, nextTrunk)
			}
			need := int(entryCount)
			if cap(tx.pager.freelistScratch) < need {
				tx.pager.freelistScratch = make([]page.ID, need)
			}
			entries := tx.pager.freelistScratch[:need]
			for i := range entryCount {
				entries[i], _ = page.ReadFreeListTrunkEntry(usable, i)
			}
			v.Release()
			return tx.allocSwapTrunk(ctx, kind, prevTrunk, curTrunk, nextTrunk, entries)
		}
		v.Release()

		prevTrunk = curTrunk
		curTrunk = nextTrunk
		steps++
	}
}

func (tx *WriteTx) allocPopLeaf(
	ctx context.Context,
	kind page.Kind,
	curTrunk, nextTrunk page.ID,
	entryCount uint32,
	leafIdx int,
	freeID, lastEntry page.ID,
) (WritablePage, error) {
	if tx.pins.hasAnyPin(freeID) || tx.pins.hasAnyPin(curTrunk) {
		return WritablePage{}, ErrPinnedPages
	}
	if err := tx.ensureBeforeImage(ctx, freeID); err != nil {
		return WritablePage{}, err
	}
	dstSlotIdx, err := tx.pager.pool.reserveBlindSlot(ctx, tx.id, 2)
	if err != nil {
		return WritablePage{}, err
	}
	wTrunk, err := tx.WritePage(ctx, curTrunk)
	if err != nil {
		tx.pager.pool.releaseReservedBlindSlot(dstSlotIdx)
		return WritablePage{}, err
	}

	newCount := entryCount - 1
	usable := wTrunk.RawUsable()
	if err := page.WriteFreeListTrunkHeader(usable, nextTrunk, newCount); err != nil {
		wTrunk.Release()
		tx.pager.pool.releaseReservedBlindSlot(dstSlotIdx)
		return WritablePage{}, ErrCorruptFreeList
	}
	if uint32(leafIdx) < newCount {
		if err := page.WriteFreeListTrunkEntry(usable, uint32(leafIdx), lastEntry); err != nil {
			wTrunk.Release()
			tx.pager.pool.releaseReservedBlindSlot(dstSlotIdx)
			return WritablePage{}, ErrCorruptFreeList
		}
	}
	wTrunk.Release()

	wPage, err := tx.pager.pool.installBlindOverwriteSlot(
		tx.id,
		freeID,
		dstSlotIdx,
		kind,
		true,
		&tx.pins,
		nil,
	)
	if err != nil {
		return WritablePage{}, err
	}
	tx.recordFirstDirty(freeID)
	tx.meta.FreeListTotalPages--
	tx.recordAlloc(freeID)
	return wPage, nil
}

func (tx *WriteTx) allocPopEmptyTrunk(
	ctx context.Context,
	kind page.Kind,
	prevTrunk, curTrunk, nextTrunk page.ID,
) (WritablePage, error) {
	if tx.pins.hasAnyPin(curTrunk) || (prevTrunk != 0 && tx.pins.hasAnyPin(prevTrunk)) {
		return WritablePage{}, ErrPinnedPages
	}
	if err := tx.ensureBeforeImage(ctx, curTrunk); err != nil {
		return WritablePage{}, err
	}
	neededDirty := 1
	if prevTrunk != 0 {
		neededDirty = 2
	}
	curSlotIdx, err := tx.pager.pool.reserveBlindSlot(ctx, tx.id, neededDirty)
	if err != nil {
		return WritablePage{}, err
	}
	if prevTrunk != 0 {
		if err := tx.relinkPrevTrunk(ctx, prevTrunk, nextTrunk); err != nil {
			tx.pager.pool.releaseReservedBlindSlot(curSlotIdx)
			return WritablePage{}, err
		}
	} else {
		tx.meta.FreeListHead = nextTrunk
	}

	wPage, err := tx.pager.pool.installBlindOverwriteSlot(
		tx.id,
		curTrunk,
		curSlotIdx,
		kind,
		true,
		&tx.pins,
		nil,
	)
	if err != nil {
		return WritablePage{}, err
	}
	tx.recordFirstDirty(curTrunk)
	tx.meta.FreeListTotalPages--
	tx.recordAlloc(curTrunk)
	return wPage, nil
}

func (tx *WriteTx) allocSwapTrunk(
	ctx context.Context,
	kind page.Kind,
	prevTrunk, curTrunk, nextTrunk page.ID,
	entries []page.ID,
) (WritablePage, error) {
	rep := entries[len(entries)-1]
	if rep == curTrunk || rep == prevTrunk {
		return WritablePage{}, ErrCorruptFreeList
	}
	if tx.pins.hasAnyPin(curTrunk) ||
		tx.pins.hasAnyPin(rep) ||
		(prevTrunk != 0 && tx.pins.hasAnyPin(prevTrunk)) {
		return WritablePage{}, ErrPinnedPages
	}
	if err := tx.ensureBeforeImage(ctx, rep); err != nil {
		return WritablePage{}, err
	}
	if err := tx.ensureBeforeImage(ctx, curTrunk); err != nil {
		return WritablePage{}, err
	}

	neededDirty := 2
	if prevTrunk != 0 {
		neededDirty = 3
	}
	repSlotIdx, curSlotIdx, err := tx.pager.pool.reserveTwoBlindSlots(ctx, tx.id, neededDirty)
	if err != nil {
		return WritablePage{}, err
	}
	if prevTrunk != 0 {
		if err := tx.relinkPrevTrunk(ctx, prevTrunk, rep); err != nil {
			tx.pager.pool.releaseReservedBlindSlot(curSlotIdx)
			tx.pager.pool.releaseReservedBlindSlot(repSlotIdx)
			return WritablePage{}, err
		}
	}

	remaining := entries[:len(entries)-1]
	if _, err := tx.pager.pool.installBlindOverwriteSlot(
		tx.id,
		rep,
		repSlotIdx,
		page.KindFreeListTrunk,
		false,
		&tx.pins,
		func(usable []byte) {
			_ = page.WriteFreeListTrunkHeader(usable, nextTrunk, uint32(len(remaining)))
			for i, e := range remaining {
				_ = page.WriteFreeListTrunkEntry(usable, uint32(i), e)
			}
		},
	); err != nil {
		tx.pager.pool.releaseReservedBlindSlot(curSlotIdx)
		return WritablePage{}, err
	}
	tx.recordFirstDirty(rep)
	if prevTrunk == 0 {
		tx.meta.FreeListHead = rep
	}

	wPage, err := tx.pager.pool.installBlindOverwriteSlot(
		tx.id,
		curTrunk,
		curSlotIdx,
		kind,
		true,
		&tx.pins,
		nil,
	)
	if err != nil {
		return WritablePage{}, err
	}
	tx.recordFirstDirty(curTrunk)
	tx.meta.FreeListTotalPages--
	tx.recordAlloc(curTrunk)
	return wPage, nil
}

func (tx *WriteTx) relinkPrevTrunk(ctx context.Context, prevTrunk, newNext page.ID) error {
	wPrev, err := tx.WritePage(ctx, prevTrunk)
	if err != nil {
		return err
	}
	usable := wPrev.RawUsable()
	if wPrev.Kind() != page.KindFreeListTrunk || wPrev.Flags() != 0 {
		wPrev.Release()
		return ErrCorruptFreeList
	}
	_, prevCount, err := page.ReadFreeListTrunkHeader(usable)
	if err != nil {
		wPrev.Release()
		return ErrCorruptFreeList
	}
	if err := page.WriteFreeListTrunkHeader(usable, newNext, prevCount); err != nil {
		wPrev.Release()
		return ErrCorruptFreeList
	}
	wPrev.Release()
	return nil
}

// VerifyFreeList walks and validates the freelist chain visible to tx, returning all visited page IDs.
func (p *Pager) VerifyFreeList(ctx context.Context, tx PageReader) ([]page.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, fmt.Errorf("%w: nil PageReader", vfs.ErrInvalidOptions)
	}

	p.stateMu.RLock()
	closed := p.closed || p.closing
	broken := p.brokenErr
	activeWTx := p.activeWriteTx
	p.stateMu.RUnlock()

	if closed {
		return nil, ErrClosed
	}
	if broken != nil {
		return nil, broken
	}

	switch t := tx.(type) {
	case *ReadTx:
		if t == nil || t.pager != p || t.closed {
			return nil, ErrTxClosed
		}
	case *WriteTx:
		if t == nil || t.pager != p || t.state != txActive || activeWTx != t {
			return nil, ErrTxClosed
		}
	default:
		return nil, ErrTxClosed
	}

	meta := tx.Superblock()
	totalPages := tx.TotalPages()
	if (meta.FreeListHead == 0) != (meta.FreeListTotalPages == 0) ||
		meta.FreeListTotalPages >= totalPages {
		return nil, ErrCorruptFreeList
	}
	if meta.FreeListHead == 0 {
		return nil, nil
	}

	visited := make([]page.ID, 0, min(int(meta.FreeListTotalPages), 1024))
	var seen freeBitmap
	cur := meta.FreeListHead

	for cur != 0 {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if cur == page.SuperblockPageID ||
			uint32(cur) >= totalPages ||
			cur == meta.SchemaRootPageID ||
			seen.Has(cur) ||
			uint32(len(visited)) >= meta.FreeListTotalPages {
			return nil, ErrCorruptFreeList
		}
		seen.Set(cur)
		visited = append(visited, cur)

		view, err := tx.ReadPage(ctx, cur)
		if err != nil {
			return nil, wrapFreeListReadErr(err)
		}
		nextTrunk, entryCount, err := validateTrunkView(view, p.usableSize, totalPages, meta.SchemaRootPageID)
		if err != nil {
			view.Release()
			return nil, err
		}
		if uint64(len(visited))+uint64(entryCount) > uint64(meta.FreeListTotalPages) {
			view.Release()
			return nil, ErrCorruptFreeList
		}

		usable := view.RawUsable()
		for i := range entryCount {
			entry, err := page.ReadFreeListTrunkEntry(usable, i)
			if err != nil ||
				entry == page.SuperblockPageID ||
				uint32(entry) >= totalPages ||
				entry == meta.SchemaRootPageID ||
				seen.Has(entry) {
				view.Release()
				return nil, ErrCorruptFreeList
			}
			seen.Set(entry)
			visited = append(visited, entry)
		}
		view.Release()
		cur = nextTrunk
	}

	if uint32(len(visited)) != meta.FreeListTotalPages {
		return nil, ErrCorruptFreeList
	}
	return visited, nil
}
