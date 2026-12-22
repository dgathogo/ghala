package pager

import (
	"context"
	"slices"
	"sync"

	"ghala.dev/internal/page"
)

func (p *bufferPool) writerReadPageTracked(
	ctx context.Context,
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	txID uint64,
	baseSnapshotLSN uint64,
	totalPages uint32,
	pins *pinTable,
	spillLookup txSpillLookupFn,
	spillLoad walLoadFn,
	id page.ID,
) (PageView, error) {
	if err := ctx.Err(); err != nil {
		return PageView{}, err
	}
	if id == page.SuperblockPageID || uint32(id) >= totalPages {
		return PageView{}, ErrInvalidPageID
	}
	if pins.hasWritablePin(id) {
		return PageView{}, ErrPinnedPages
	}

	p.mu.Lock()
	if idx, ok := p.pageMap[id]; ok {
		s := &p.slots[idx]
		if s.dirtyTxID == txID && !s.loading && !s.flushing {
			p.incPinLocked(s)
			s.refBit.Store(true)
			p.hits.Add(1)
			view := p.makePageViewLocked(pins, idx, id)
			p.mu.Unlock()
			return view, nil
		}
	}

	if spillLookup != nil {
		if walLSN, walOff, ok := spillLookup(id); ok {
			p.misses.Add(1)
			vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
			p.mu.Unlock()
			if err != nil {
				return PageView{}, err
			}
			if spillLoad == nil {
				p.abortLoadingSlot(vIdx)
				return PageView{}, ErrCorruptWAL
			}
			if err := spillLoad(ctx, id, walLSN, walOff, &p.slots[vIdx].data); err != nil {
				p.abortLoadingSlot(vIdx)
				return PageView{}, err
			}
			p.mu.Lock()
			if existingIdx, ok := p.pageMap[id]; ok {
				p.slots[existingIdx].detached = true
				p.slots[existingIdx].markBusyLocked()
				p.removeCleanDirLocked(id, existingIdx)
			}
			vSlot := &p.slots[vIdx]
			vSlot.loading = false
			vSlot.pageID = id
			vSlot.dirtyTxID = txID
			vSlot.slotLSN = walLSN
			vSlot.versionLSN = 0
			vSlot.needsWALFlush = false
			vSlot.detached = false
			vSlot.refBit.Store(true)
			vSlot.markBusyLocked()
			p.trackDirtySlotLocked(vIdx)
			p.pageMap[id] = vIdx
			view := p.makePageViewLocked(pins, vIdx, id)
			p.mu.Unlock()
			return view, nil
		}
	}
	p.mu.Unlock()

	stateMu.RLock()
	walLSN, walOff, inWAL := walIdx.Lookup(id, baseSnapshotLSN)
	baseCkpt := walIdx.BaseCheckpointLSN()
	p.mu.Lock()
	stateMu.RUnlock()

	if idx, hit := p.hitCommittedSlotLocked(id, inWAL, walLSN, baseCkpt); hit {
		s := &p.slots[idx]
		p.incPinLocked(s)
		s.refBit.Store(true)
		p.hits.Add(1)
		view := p.makePageViewLocked(pins, idx, id)
		p.mu.Unlock()
		return view, nil
	}

	p.misses.Add(1)
	vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
	p.mu.Unlock()
	if err != nil {
		return PageView{}, err
	}
	if p.loadPage == nil {
		p.abortLoadingSlot(vIdx)
		return PageView{}, ErrInvalidPageID
	}
	loadedLSN, err := p.loadPage(ctx, id, inWAL, walLSN, walOff, &p.slots[vIdx].data)
	if err != nil {
		p.abortLoadingSlot(vIdx)
		return PageView{}, err
	}
	return p.finishColdLoad(stateMu, walIdx, vIdx, id, inWAL, walLSN, loadedLSN, pins), nil
}

func (p *bufferPool) writerWritePageTracked(
	ctx context.Context,
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	txID uint64,
	baseSnapshotLSN uint64,
	totalPages uint32,
	pins *pinTable,
	spillLookup txSpillLookupFn,
	spillLoad walLoadFn,
	onBeforeDirtyTouch func(*page.Buffer),
	onFirstDirty func(page.ID),
	id page.ID,
) (WritablePage, error) {
	if err := ctx.Err(); err != nil {
		return WritablePage{}, err
	}
	if id == page.SuperblockPageID || uint32(id) >= totalPages {
		return WritablePage{}, ErrInvalidPageID
	}
	if pins.hasAnyPin(id) {
		return WritablePage{}, ErrPinnedPages
	}

	p.mu.Lock()
	if idx, ok := p.pageMap[id]; ok {
		s := &p.slots[idx]
		if s.dirtyTxID == txID && s.needsWALFlush && !s.loading && !s.flushing {
			if onBeforeDirtyTouch != nil {
				onBeforeDirtyTouch(&s.data)
			}
			p.incPinLocked(s)
			s.refBit.Store(true)
			p.hits.Add(1)
			w := p.makeWritablePageLocked(pins, idx, id)
			p.mu.Unlock()
			return w, nil
		}
	}

	if p.dirtyUnflushedCount+p.reservedBlindSlots >= p.maxDirtyFrames {
		if err := p.preDrainDirtyForLocked(ctx, txID, 1); err != nil {
			p.mu.Unlock()
			return WritablePage{}, err
		}
	}

	if idx, ok := p.pageMap[id]; ok {
		s := &p.slots[idx]
		if s.dirtyTxID == txID && !s.loading && !s.flushing {
			if onBeforeDirtyTouch != nil {
				onBeforeDirtyTouch(&s.data)
			}
			if !s.needsWALFlush {
				s.needsWALFlush = true
				p.dirtyUnflushedCount++
			}
			p.incPinLocked(s)
			s.refBit.Store(true)
			p.hits.Add(1)
			w := p.makeWritablePageLocked(pins, idx, id)
			p.mu.Unlock()
			return w, nil
		}
	}

	if spillLookup != nil {
		if walLSN, walOff, ok := spillLookup(id); ok {
			p.misses.Add(1)
			vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
			p.mu.Unlock()
			if err != nil {
				return WritablePage{}, err
			}
			if spillLoad == nil {
				p.abortLoadingSlot(vIdx)
				return WritablePage{}, ErrCorruptWAL
			}
			if err := spillLoad(ctx, id, walLSN, walOff, &p.slots[vIdx].data); err != nil {
				p.abortLoadingSlot(vIdx)
				return WritablePage{}, err
			}
			p.mu.Lock()
			if existingIdx, ok := p.pageMap[id]; ok {
				p.slots[existingIdx].detached = true
				p.slots[existingIdx].markBusyLocked()
				p.removeCleanDirLocked(id, existingIdx)
			}
			vSlot := &p.slots[vIdx]
			if onBeforeDirtyTouch != nil {
				onBeforeDirtyTouch(&vSlot.data)
			}
			vSlot.loading = false
			vSlot.pageID = id
			vSlot.dirtyTxID = txID
			vSlot.slotLSN = walLSN
			vSlot.versionLSN = 0
			vSlot.needsWALFlush = true
			vSlot.detached = false
			vSlot.refBit.Store(true)
			vSlot.markBusyLocked()
			p.dirtyUnflushedCount++
			p.trackDirtySlotLocked(vIdx)
			p.pageMap[id] = vIdx
			w := p.makeWritablePageLocked(pins, vIdx, id)
			p.mu.Unlock()
			return w, nil
		}
	}
	p.mu.Unlock()

	stateMu.RLock()
	walLSN, walOff, inWAL := walIdx.Lookup(id, baseSnapshotLSN)
	baseCkpt := walIdx.BaseCheckpointLSN()
	p.mu.Lock()
	stateMu.RUnlock()

	if idx, hit := p.hitCommittedSlotLocked(id, inWAL, walLSN, baseCkpt); hit {
		s := &p.slots[idx]
		if s.tryClaimZeroPinBusy() {
			p.hits.Add(1)
			p.pinnedFrames.Add(1)
			p.removeCleanDirLocked(id, idx)
			s.dirtyTxID = txID
			s.versionLSN = 0
			s.slotLSN = 0
			s.needsWALFlush = true
			p.dirtyUnflushedCount++
			p.trackDirtySlotLocked(idx)
			s.refBit.Store(true)
			if onFirstDirty != nil {
				onFirstDirty(id)
			}
			w := p.makeWritablePageLocked(pins, idx, id)
			p.mu.Unlock()
			return w, nil
		}

		p.hits.Add(1)
		p.removeCleanDirLocked(id, idx)
		s.markBusyAndIncPinLocked(&p.pinnedFrames)
		vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
		if err != nil {
			p.decPinLocked(&p.slots[idx])
			p.mu.Unlock()
			return WritablePage{}, err
		}
		vSlot := &p.slots[vIdx]
		vSlot.data = p.slots[idx].data
		vSlot.verified.Store(p.slots[idx].verified.Load())
		p.decPinLocked(&p.slots[idx])
		p.slots[idx].detached = true
		vSlot.loading = false
		vSlot.pageID = id
		vSlot.dirtyTxID = txID
		vSlot.versionLSN = 0
		vSlot.slotLSN = 0
		vSlot.needsWALFlush = true
		vSlot.detached = false
		vSlot.refBit.Store(true)
		vSlot.markBusyLocked()
		p.dirtyUnflushedCount++
		p.trackDirtySlotLocked(vIdx)
		p.pageMap[id] = vIdx
		if onFirstDirty != nil {
			onFirstDirty(id)
		}
		w := p.makeWritablePageLocked(pins, vIdx, id)
		p.mu.Unlock()
		return w, nil
	}

	p.misses.Add(1)
	vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
	p.mu.Unlock()
	if err != nil {
		return WritablePage{}, err
	}
	if p.loadPage == nil {
		p.abortLoadingSlot(vIdx)
		return WritablePage{}, ErrInvalidPageID
	}
	if _, err := p.loadPage(ctx, id, inWAL, walLSN, walOff, &p.slots[vIdx].data); err != nil {
		p.abortLoadingSlot(vIdx)
		return WritablePage{}, err
	}

	p.mu.Lock()
	if existingIdx, ok := p.pageMap[id]; ok {
		p.slots[existingIdx].detached = true
		p.slots[existingIdx].markBusyLocked()
		p.removeCleanDirLocked(id, existingIdx)
	}
	vSlot := &p.slots[vIdx]
	vSlot.loading = false
	vSlot.pageID = id
	vSlot.dirtyTxID = txID
	vSlot.versionLSN = 0
	vSlot.slotLSN = 0
	vSlot.needsWALFlush = true
	vSlot.detached = false
	vSlot.refBit.Store(true)
	vSlot.markBusyLocked()
	p.dirtyUnflushedCount++
	p.trackDirtySlotLocked(vIdx)
	p.pageMap[id] = vIdx
	if onFirstDirty != nil {
		onFirstDirty(id)
	}
	w := p.makeWritablePageLocked(pins, vIdx, id)
	p.mu.Unlock()
	return w, nil
}

func (p *bufferPool) writerAllocPageTracked(
	ctx context.Context,
	txID uint64,
	totalPages *uint32,
	pins *pinTable,
	onFirstDirty func(page.ID),
	kind page.Kind,
) (WritablePage, error) {
	if err := ctx.Err(); err != nil {
		return WritablePage{}, err
	}
	if !kind.ValidEnvelopeKind() {
		return WritablePage{}, page.ErrInvalidPageKind
	}
	if *totalPages >= page.MaxTotalPages {
		return WritablePage{}, ErrDatabaseFull
	}

	p.mu.Lock()
	if p.dirtyUnflushedCount+p.reservedBlindSlots >= p.maxDirtyFrames {
		if err := p.preDrainDirtyForLocked(ctx, txID, 1); err != nil {
			p.mu.Unlock()
			return WritablePage{}, err
		}
	}
	vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
	if err != nil {
		p.mu.Unlock()
		return WritablePage{}, err
	}

	id := page.ID(*totalPages)
	*totalPages++

	vSlot := &p.slots[vIdx]
	_ = page.InitEnvelope(&vSlot.data, p.usableSize, kind, 0)
	vSlot.loading = false
	vSlot.pageID = id
	vSlot.dirtyTxID = txID
	vSlot.versionLSN = 0
	vSlot.slotLSN = 0
	vSlot.needsWALFlush = true
	vSlot.detached = false
	vSlot.refBit.Store(true)
	vSlot.markBusyLocked()
	p.dirtyUnflushedCount++
	p.trackDirtySlotLocked(vIdx)
	if existingIdx, ok := p.pageMap[id]; ok {
		p.slots[existingIdx].detached = true
		p.slots[existingIdx].markBusyLocked()
		p.removeCleanDirLocked(id, existingIdx)
	}
	p.pageMap[id] = vIdx
	if onFirstDirty != nil {
		onFirstDirty(id)
	}
	w := p.makeWritablePageLocked(pins, vIdx, id)
	p.mu.Unlock()
	return w, nil
}

func (p *bufferPool) flushAllDirty(ctx context.Context, txID uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		idx, ok := p.findDirtyVictimLocked(txID)
		if !ok {
			for _, slotIdx := range p.dirtySlots {
				s := &p.slots[slotIdx]
				if s.dirtyTxID == txID && s.needsWALFlush {
					return ErrPinnedPages
				}
			}
			return nil
		}
		if err := p.spillSlotLocked(ctx, txID, idx); err != nil {
			return err
		}
	}
}

func (p *bufferPool) hasDirtyForTx(txID uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dirtyUnflushedCount == 0 {
		return false
	}
	for _, slotIdx := range p.dirtySlots {
		s := &p.slots[slotIdx]
		if s.dirtyTxID == txID && s.needsWALFlush {
			return true
		}
	}
	return false
}

// commitSlots transitions committed dirty frames to clean and detaches stale clean entries.
// Caller must hold stateMu.Lock().
func (p *bufferPool) commitSlots(txID uint64, committed map[page.ID]uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, topLSN := range committed {
		idx, ok := p.pageMap[id]
		if !ok {
			continue
		}
		s := &p.slots[idx]
		switch s.dirtyTxID {
		case txID:
			if s.needsWALFlush {
				s.needsWALFlush = false
				p.dirtyUnflushedCount--
			}
			p.untrackDirtySlotLocked(idx)
			s.dirtyTxID = 0
			s.slotLSN = 0
			s.versionLSN = topLSN
			s.publishCleanLocked()
			p.putCleanDirLocked(id, idx)
		case 0:
			s.detached = true
			s.markBusyLocked()
			p.removeCleanDirLocked(id, idx)
			delete(p.pageMap, id)
		}
	}
}

func (p *bufferPool) hasDirtySlot(txID uint64, id page.ID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx, ok := p.pageMap[id]
	if !ok {
		return false
	}
	s := &p.slots[idx]
	return s.dirtyTxID == txID && !s.loading && !s.flushing
}

func (p *bufferPool) restoreDirtySlot(
	ctx context.Context,
	txID uint64,
	id page.ID,
	buf *page.Buffer,
	prevSlotLSN uint64,
) error {
	p.mu.Lock()
	if idx, ok := p.pageMap[id]; ok {
		s := &p.slots[idx]
		if s.dirtyTxID == txID && !s.loading && !s.flushing {
			if !s.needsWALFlush && p.dirtyUnflushedCount+p.reservedBlindSlots >= p.maxDirtyFrames {
				if err := p.preDrainDirtyForLocked(ctx, txID, 1); err != nil {
					p.mu.Unlock()
					return err
				}
				if idx2, ok2 := p.pageMap[id]; ok2 {
					s2 := &p.slots[idx2]
					if s2.dirtyTxID == txID && !s2.loading && !s2.flushing {
						s2.data = *buf
						s2.verified.Store(0)
						if !s2.needsWALFlush {
							s2.needsWALFlush = true
							p.dirtyUnflushedCount++
						}
						s2.slotLSN = prevSlotLSN
						s2.refBit.Store(true)
						p.mu.Unlock()
						return nil
					}
				}
			} else {
				s.data = *buf
				s.verified.Store(0)
				if !s.needsWALFlush {
					s.needsWALFlush = true
					p.dirtyUnflushedCount++
				}
				s.slotLSN = prevSlotLSN
				s.refBit.Store(true)
				p.mu.Unlock()
				return nil
			}
		}
	}
	if p.dirtyUnflushedCount+p.reservedBlindSlots >= p.maxDirtyFrames {
		if err := p.preDrainDirtyForLocked(ctx, txID, 1); err != nil {
			p.mu.Unlock()
			return err
		}
	}
	vIdx, err := p.acquireVictimForWriterLocked(ctx, txID)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	if existingIdx, ok := p.pageMap[id]; ok {
		p.slots[existingIdx].detached = true
		p.slots[existingIdx].markBusyLocked()
		p.removeCleanDirLocked(id, existingIdx)
	}
	vSlot := &p.slots[vIdx]
	vSlot.data = *buf
	vSlot.loading = false
	vSlot.pageID = id
	vSlot.dirtyTxID = txID
	vSlot.versionLSN = 0
	vSlot.slotLSN = prevSlotLSN
	vSlot.verified.Store(0)
	vSlot.needsWALFlush = true
	vSlot.detached = false
	vSlot.refBit.Store(true)
	vSlot.markBusyLocked()
	p.dirtyUnflushedCount++
	p.trackDirtySlotLocked(vIdx)
	p.pageMap[id] = vIdx
	p.decPinLocked(vSlot)
	p.mu.Unlock()
	return nil
}

func (p *bufferPool) drainDirtyExcess(ctx context.Context, txID uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dirtyUnflushedCount+p.reservedBlindSlots <= p.maxDirtyFrames {
		return nil
	}
	return p.preDrainDirtyForLocked(ctx, txID, 0)
}

func (p *bufferPool) rollbackDirtySlots(
	txID uint64,
	spTargetLSN uint64,
	isBornAfter func(page.ID) bool,
	prevSlotLSN func(page.ID) uint64,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, idx := range slices.Backward(p.dirtySlots) {
		s := &p.slots[idx]
		if s.dirtyTxID != txID {
			continue
		}
		if isBornAfter(s.pageID) {
			if s.needsWALFlush {
				s.needsWALFlush = false
				p.dirtyUnflushedCount--
			}
			if !s.detached {
				if cur, ok := p.pageMap[s.pageID]; ok && cur == idx {
					delete(p.pageMap, s.pageID)
				}
			}
			p.untrackDirtySlotLocked(idx)
			s.pageID = 0
			s.dirtyTxID = 0
			s.slotLSN = 0
			s.versionLSN = 0
			s.verified.Store(0)
			s.detached = false
			s.refBit.Store(false)
			s.markBusyLocked()
			continue
		}
		if s.slotLSN > spTargetLSN {
			s.verified.Store(0)
			if !s.needsWALFlush {
				s.needsWALFlush = true
				p.dirtyUnflushedCount++
			}
			s.slotLSN = prevSlotLSN(s.pageID)
		}
	}
}

func (p *bufferPool) discardDirtySlots(txID uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, idx := range slices.Backward(p.dirtySlots) {
		s := &p.slots[idx]
		if s.dirtyTxID != txID {
			continue
		}
		if s.needsWALFlush {
			s.needsWALFlush = false
			p.dirtyUnflushedCount--
		}
		if !s.detached {
			if cur, ok := p.pageMap[s.pageID]; ok && cur == idx {
				delete(p.pageMap, s.pageID)
			}
		}
		p.untrackDirtySlotLocked(idx)
		s.pageID = 0
		s.dirtyTxID = 0
		s.slotLSN = 0
		s.versionLSN = 0
		s.verified.Store(0)
		s.detached = false
		s.refBit.Store(false)
		s.markBusyLocked()
	}
}

// resetForCheckpoint clamps clean committed versionLSNs after a WAL generation reset.
// Caller must hold stateMu.Lock() with activeReaders == 0.
func (p *bufferPool) resetForCheckpoint(resetLSN uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.slots {
		s := &p.slots[i]
		if s.dirtyTxID == 0 {
			s.slotLSN = 0
			if !s.loading && s.pageID != 0 && s.versionLSN > resetLSN {
				wasClean := !s.detached && (s.pinState.Load()&slotFlagBusy) == 0
				if wasClean {
					s.markBusyLocked()
				}
				s.versionLSN = resetLSN
				if wasClean {
					s.publishCleanLocked()
				}
			}
		}
	}
}

func (p *bufferPool) resetAllForReplace() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.pageMap)
	p.clearCleanDirLocked()
	p.dirtySlots = p.dirtySlots[:0]
	for i := range p.dirtySlotPos {
		p.dirtySlotPos[i] = -1
	}
	p.clockHand = 0
	p.dirtyHand = 0
	p.dirtyUnflushedCount = 0
	p.reservedBlindSlots = 0
	for i := range p.slots {
		s := &p.slots[i]
		s.pageID = 0
		s.versionLSN = 0
		s.dirtyTxID = 0
		s.slotLSN = 0
		s.verified.Store(0)
		s.needsWALFlush = false
		s.loading = false
		s.flushing = false
		s.detached = false
		s.refBit.Store(false)
		s.pinState.Store(slotFlagBusy)
		clear(s.data[:])
	}
}
