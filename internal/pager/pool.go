package pager

import (
	"context"
	"sync"
	"sync/atomic"

	"ghala.dev/internal/page"
)

type (
	loadPageFn func(ctx context.Context, id page.ID, inWAL bool, walLSN uint64, walOffset int64, dst *page.Buffer) (pageLSN uint64, err error)
	walLoadFn  func(ctx context.Context, id page.ID, lsn uint64, walOffset int64, dst *page.Buffer) error
	spillFn    func(ctx context.Context, txID uint64, id page.ID, buf *page.Buffer) (slotLSN uint64, err error)
	// txSpillLookupFn must be a pure in-memory lookup owned by the active WriteTx:
	// it is called under pool.mu and must never block, acquire stateMu/pool.mu, or do VFS I/O.
	txSpillLookupFn func(id page.ID) (lsn uint64, walOffset int64, ok bool)
)

type frameSlot struct {
	pageID        page.ID
	versionLSN    uint64
	dirtyTxID     uint64
	slotLSN       uint64
	verified      atomic.Uint64
	writeSeq      atomic.Uint64
	needsWALFlush bool
	loading       bool
	flushing      bool
	detached      bool
	refBit        atomic.Bool
	pinCount      int32
	data          page.Buffer
}

type bufferPool struct {
	mu                  sync.Mutex
	slots               []frameSlot
	pageMap             map[page.ID]int32
	clockHand           int
	dirtyHand           int
	usableSize          int
	maxDirtyFrames      int
	dirtyUnflushedCount int
	reservedBlindSlots  int

	loadPage loadPageFn
	walLoad  walLoadFn
	spill    spillFn

	hits         atomic.Uint64
	misses       atomic.Uint64
	evictions    atomic.Uint64
	dirtySpills  atomic.Uint64
	pinnedFrames atomic.Int64
}

func validUsableSize(usableSize int) bool {
	return usableSize == page.PageSize ||
		(page.PageSize-page.MaxEncryptedReserve <= usableSize && usableSize <= page.PageSize-page.MinEncryptedReserve)
}

func newBufferPool(
	cacheSizeBytes int64,
	usableSize int,
	loadPage loadPageFn,
	walLoad walLoadFn,
	spill spillFn,
) (*bufferPool, error) {
	if !validUsableSize(usableSize) {
		return nil, page.ErrInvalidReserve
	}

	numFrames := DefaultCacheSizeBytes / page.PageSize
	if cacheSizeBytes > 0 {
		numFrames = int(cacheSizeBytes / page.PageSize)
	}
	if numFrames < MinCacheFrames {
		numFrames = MinCacheFrames
	}

	reserveClean := max(numFrames/4, 4)
	maxDirty := numFrames - reserveClean

	return &bufferPool{
		slots:          make([]frameSlot, numFrames),
		pageMap:        make(map[page.ID]int32, numFrames),
		usableSize:     usableSize,
		maxDirtyFrames: maxDirty,
		loadPage:       loadPage,
		walLoad:        walLoad,
		spill:          spill,
	}, nil
}

func (p *bufferPool) incPinLocked(s *frameSlot) {
	if s.pinCount == 0 {
		p.pinnedFrames.Add(1)
	}
	s.pinCount++
}

func (p *bufferPool) decPinLocked(s *frameSlot) {
	if s.pinCount <= 0 {
		return
	}
	s.pinCount--
	if s.pinCount == 0 {
		p.pinnedFrames.Add(-1)
	}
}

func (p *bufferPool) unpinSlot(slotIdx int32) {
	p.mu.Lock()
	p.decPinLocked(&p.slots[slotIdx])
	p.mu.Unlock()
}

func (p *bufferPool) unpinWritableSlot(slotIdx int32, pendingVerified uint64) {
	p.mu.Lock()
	s := &p.slots[slotIdx]
	if pendingVerified != 0 && s.pinCount == 1 && !s.loading && !s.flushing {
		s.verified.Store(pendingVerified)
	} else {
		s.verified.Store(0)
	}
	p.decPinLocked(s)
	p.mu.Unlock()
}

func (p *bufferPool) dirtyCount() int {
	p.mu.Lock()
	c := p.dirtyUnflushedCount
	p.mu.Unlock()
	return c
}

func (p *bufferPool) makePageViewLocked(pins *pinTable, slotIdx int32, id page.ID) PageView {
	idx, gen := pins.acquire(slotIdx, id, false)
	pins.entries[idx].snapWriteSeq = p.slots[slotIdx].writeSeq.Load()
	return PageView{
		h: pageHandle{
			pins:       pins,
			buf:        &p.slots[slotIdx].data,
			pageID:     id,
			ticketIdx:  idx,
			ticketGen:  gen,
			usableSize: p.usableSize,
		},
	}
}

func (p *bufferPool) makeWritablePageLocked(pins *pinTable, slotIdx int32, id page.ID) WritablePage {
	idx, gen := pins.acquire(slotIdx, id, true)
	s := &p.slots[slotIdx]
	s.writeSeq.Add(1)
	pre := s.verified.Swap(0)
	if s.pinCount != 1 {
		pre = 0
	}
	pins.entries[idx].preVerified = pre
	return WritablePage{
		h: pageHandle{
			pins:       pins,
			buf:        &s.data,
			pageID:     id,
			ticketIdx:  idx,
			ticketGen:  gen,
			usableSize: p.usableSize,
		},
	}
}

func (p *bufferPool) claimCleanVictimLocked() (int32, bool) {
	n := len(p.slots)
	for range 2 * n {
		idx := p.clockHand
		p.clockHand = (idx + 1) % n
		s := &p.slots[idx]
		if s.pinCount != 0 || s.loading || s.flushing || s.needsWALFlush {
			continue
		}
		if s.refBit.Swap(false) {
			continue
		}
		if s.pageID != 0 {
			if !s.detached {
				if cur, ok := p.pageMap[s.pageID]; ok && cur == int32(idx) {
					delete(p.pageMap, s.pageID)
				}
			}
			p.evictions.Add(1)
		}
		s.pageID = 0
		s.versionLSN = 0
		s.dirtyTxID = 0
		s.slotLSN = 0
		s.verified.Store(0)
		s.needsWALFlush = false
		s.detached = false
		s.refBit.Store(false)
		s.loading = true
		p.incPinLocked(s)
		return int32(idx), true
	}
	return -1, false
}

func (p *bufferPool) findDirtyVictimLocked(txID uint64) (int32, bool) {
	n := len(p.slots)
	for step := range n {
		idx := (p.dirtyHand + step) % n
		s := &p.slots[idx]
		if s.dirtyTxID == txID && s.needsWALFlush && s.pinCount == 0 && !s.loading && !s.flushing {
			p.dirtyHand = (idx + 1) % n
			return int32(idx), true
		}
	}
	return -1, false
}

// spillSlotLocked flushes slot idx outside p.mu. Must be called with p.mu held; returns with p.mu held.
func (p *bufferPool) spillSlotLocked(ctx context.Context, txID uint64, idx int32) error {
	if p.spill == nil {
		return ErrBufferPoolExhausted
	}
	s := &p.slots[idx]
	s.flushing = true
	p.incPinLocked(s)
	targetID := s.pageID
	p.mu.Unlock()

	slotLSN, err := p.spill(ctx, txID, targetID, &s.data)

	p.mu.Lock()
	s.flushing = false
	p.decPinLocked(s)
	if err != nil {
		return err
	}
	s.needsWALFlush = false
	s.slotLSN = slotLSN
	p.dirtyUnflushedCount--
	p.dirtySpills.Add(1)
	return nil
}

func (p *bufferPool) preDrainDirtyForLocked(ctx context.Context, txID uint64, neededDirty int) error {
	for p.dirtyUnflushedCount+p.reservedBlindSlots+neededDirty > p.maxDirtyFrames {
		if err := ctx.Err(); err != nil {
			return err
		}
		idx, ok := p.findDirtyVictimLocked(txID)
		if !ok {
			return ErrBufferPoolExhausted
		}
		if err := p.spillSlotLocked(ctx, txID, idx); err != nil {
			return err
		}
	}
	return nil
}

func (p *bufferPool) reserveBlindSlot(ctx context.Context, txID uint64, neededDirty int) (int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.preDrainDirtyForLocked(ctx, txID, neededDirty); err != nil {
		return -1, err
	}
	idx, err := p.acquireVictimForWriterLocked(ctx, txID)
	if err != nil {
		return -1, err
	}
	p.reservedBlindSlots++
	return idx, nil
}

func (p *bufferPool) reserveTwoBlindSlots(ctx context.Context, txID uint64, neededDirty int) (int32, int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.preDrainDirtyForLocked(ctx, txID, neededDirty); err != nil {
		return -1, -1, err
	}
	first, err := p.acquireVictimForWriterLocked(ctx, txID)
	if err != nil {
		return -1, -1, err
	}
	p.reservedBlindSlots++
	second, err := p.acquireVictimForWriterLocked(ctx, txID)
	if err != nil {
		p.reservedBlindSlots--
		p.releaseLoadingSlotLocked(first)
		return -1, -1, err
	}
	p.reservedBlindSlots++
	return first, second, nil
}

func (p *bufferPool) releaseLoadingSlotLocked(vIdx int32) {
	s := &p.slots[vIdx]
	s.loading = false
	s.pageID = 0
	s.versionLSN = 0
	s.dirtyTxID = 0
	s.slotLSN = 0
	s.verified.Store(0)
	s.needsWALFlush = false
	s.detached = false
	p.decPinLocked(s)
}

func (p *bufferPool) releaseReservedBlindSlot(vIdx int32) {
	p.mu.Lock()
	if p.reservedBlindSlots > 0 {
		p.reservedBlindSlots--
	}
	p.releaseLoadingSlotLocked(vIdx)
	p.mu.Unlock()
}

func (p *bufferPool) installBlindOverwriteSlot(
	txID uint64,
	targetID page.ID,
	dstSlotIdx int32,
	kind page.Kind,
	pinResult bool,
	pins *pinTable,
	initFn func(usable []byte),
) (WritablePage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if existingIdx, ok := p.pageMap[targetID]; ok {
		old := &p.slots[existingIdx]
		if old.dirtyTxID == 0 {
			old.detached = true
		} else {
			if old.pinCount != 0 || old.loading || old.flushing {
				if p.reservedBlindSlots > 0 {
					p.reservedBlindSlots--
				}
				p.releaseLoadingSlotLocked(dstSlotIdx)
				return WritablePage{}, ErrPinnedPages
			}
			if old.needsWALFlush {
				old.needsWALFlush = false
				p.dirtyUnflushedCount--
			}
			old.pageID = 0
			old.versionLSN = 0
			old.dirtyTxID = 0
			old.slotLSN = 0
			old.detached = false
			old.refBit.Store(false)
		}
	}

	if p.reservedBlindSlots > 0 {
		p.reservedBlindSlots--
	}
	dstSlot := &p.slots[dstSlotIdx]
	dstSlot.loading = false
	dstSlot.pageID = targetID
	dstSlot.dirtyTxID = txID
	dstSlot.versionLSN = 0
	dstSlot.slotLSN = 0
	dstSlot.verified.Store(0)
	dstSlot.needsWALFlush = true
	dstSlot.detached = false
	dstSlot.refBit.Store(true)
	p.dirtyUnflushedCount++
	p.pageMap[targetID] = dstSlotIdx

	_ = page.InitEnvelope(&dstSlot.data, p.usableSize, kind, 0)
	if initFn != nil {
		initFn(dstSlot.data[:p.usableSize])
	}
	if pinResult {
		return p.makeWritablePageLocked(pins, dstSlotIdx, targetID), nil
	}
	p.decPinLocked(dstSlot)
	return WritablePage{}, nil
}

func (p *bufferPool) scrubDirtySlotIfPresent(txID uint64, id page.ID, kind page.Kind) {
	p.mu.Lock()
	if idx, ok := p.pageMap[id]; ok {
		s := &p.slots[idx]
		if s.dirtyTxID == txID && s.needsWALFlush && !s.loading && !s.flushing {
			s.verified.Store(0)
			_ = page.InitEnvelope(&s.data, p.usableSize, kind, 0)
		}
	}
	p.mu.Unlock()
}

func (p *bufferPool) acquireVictimForWriterLocked(ctx context.Context, txID uint64) (int32, error) {
	for {
		if idx, ok := p.claimCleanVictimLocked(); ok {
			return idx, nil
		}
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		dirtyIdx, ok := p.findDirtyVictimLocked(txID)
		if !ok {
			return -1, ErrBufferPoolExhausted
		}
		if err := p.spillSlotLocked(ctx, txID, dirtyIdx); err != nil {
			return -1, err
		}
	}
}

func (p *bufferPool) abortLoadingSlot(vIdx int32) {
	p.mu.Lock()
	s := &p.slots[vIdx]
	s.loading = false
	s.pageID = 0
	s.versionLSN = 0
	s.dirtyTxID = 0
	s.slotLSN = 0
	s.verified.Store(0)
	s.needsWALFlush = false
	s.detached = false
	p.decPinLocked(s)
	p.mu.Unlock()
}

func (p *bufferPool) finishColdLoad(
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	vIdx int32,
	id page.ID,
	inWAL bool,
	walLSN uint64,
	loadedLSN uint64,
	pins *pinTable,
) PageView {
	stateMu.RLock()
	p.mu.Lock()
	s := &p.slots[vIdx]
	s.loading = false
	s.pageID = id
	if inWAL {
		s.versionLSN = walLSN
	} else {
		s.versionLSN = loadedLSN
	}

	latestLSN := walIdx.LatestLSN(id)
	isLatest := (inWAL && walLSN == latestLSN) || (!inWAL && latestLSN == 0)
	if isLatest {
		if existingIdx, ok := p.pageMap[id]; !ok {
			s.detached = false
			p.pageMap[id] = vIdx
		} else if existing := &p.slots[existingIdx]; existing.dirtyTxID == 0 && existing.versionLSN < s.versionLSN {
			existing.detached = true
			s.detached = false
			p.pageMap[id] = vIdx
		} else {
			s.detached = true
		}
	} else {
		s.detached = true
	}

	s.refBit.Store(true)
	view := p.makePageViewLocked(pins, vIdx, id)
	p.mu.Unlock()
	stateMu.RUnlock()
	return view
}

func (p *bufferPool) hitCommittedSlotLocked(id page.ID, inWAL bool, walLSN, baseCkpt uint64) (int32, bool) {
	idx, ok := p.pageMap[id]
	if !ok {
		return -1, false
	}
	s := &p.slots[idx]
	if s.loading || s.flushing || s.dirtyTxID != 0 {
		return -1, false
	}
	if inWAL {
		if s.versionLSN != walLSN {
			return -1, false
		}
	} else if s.versionLSN > baseCkpt {
		return -1, false
	}
	return idx, true
}

func (p *bufferPool) readPage(
	ctx context.Context,
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	snapshotLSN uint64,
	totalPages uint32,
	pins *pinTable,
	id page.ID,
) (PageView, error) {
	if err := ctx.Err(); err != nil {
		return PageView{}, err
	}
	if id == page.SuperblockPageID || uint32(id) >= totalPages {
		return PageView{}, ErrInvalidPageID
	}

	stateMu.RLock()
	walLSN, walOff, inWAL := walIdx.Lookup(id, snapshotLSN)
	baseCkpt := walIdx.BaseCheckpointLSN()
	p.mu.Lock()
	if idx, hit := p.hitCommittedSlotLocked(id, inWAL, walLSN, baseCkpt); hit {
		s := &p.slots[idx]
		p.incPinLocked(s)
		s.refBit.Store(true)
		p.hits.Add(1)
		view := p.makePageViewLocked(pins, idx, id)
		p.mu.Unlock()
		stateMu.RUnlock()
		return view, nil
	}
	stateMu.RUnlock()

	p.misses.Add(1)
	vIdx, ok := p.claimCleanVictimLocked()
	p.mu.Unlock()
	if !ok {
		return PageView{}, ErrBufferPoolExhausted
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

func (p *bufferPool) writerReadPage(
	ctx context.Context,
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	txID uint64,
	baseSnapshotLSN uint64,
	totalPages uint32,
	pins *pinTable,
	spillLookup txSpillLookupFn,
	id page.ID,
) (PageView, error) {
	return p.writerReadPageTracked(
		ctx, stateMu, walIdx, txID, baseSnapshotLSN, totalPages, pins, spillLookup, p.walLoad, id,
	)
}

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

func (p *bufferPool) writerWritePage(
	ctx context.Context,
	stateMu *sync.RWMutex,
	walIdx *WALIndex,
	txID uint64,
	baseSnapshotLSN uint64,
	totalPages uint32,
	pins *pinTable,
	spillLookup txSpillLookupFn,
	id page.ID,
) (WritablePage, error) {
	return p.writerWritePageTracked(
		ctx, stateMu, walIdx, txID, baseSnapshotLSN, totalPages, pins, spillLookup, p.walLoad, nil, nil, id,
	)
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
			p.dirtyUnflushedCount++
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
		p.hits.Add(1)
		if s.pinCount == 0 {
			s.dirtyTxID = txID
			s.versionLSN = 0
			s.slotLSN = 0
			s.needsWALFlush = true
			p.dirtyUnflushedCount++
			p.incPinLocked(s)
			s.refBit.Store(true)
			if onFirstDirty != nil {
				onFirstDirty(id)
			}
			w := p.makeWritablePageLocked(pins, idx, id)
			p.mu.Unlock()
			return w, nil
		}

		p.incPinLocked(s)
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
		p.dirtyUnflushedCount++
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
	p.dirtyUnflushedCount++
	p.pageMap[id] = vIdx
	if onFirstDirty != nil {
		onFirstDirty(id)
	}
	w := p.makeWritablePageLocked(pins, vIdx, id)
	p.mu.Unlock()
	return w, nil
}

func (p *bufferPool) writerAllocPage(
	ctx context.Context,
	txID uint64,
	totalPages *uint32,
	pins *pinTable,
	kind page.Kind,
) (WritablePage, error) {
	return p.writerAllocPageTracked(ctx, txID, totalPages, pins, nil, kind)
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
	p.dirtyUnflushedCount++
	if existingIdx, ok := p.pageMap[id]; ok {
		p.slots[existingIdx].detached = true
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
			for i := range p.slots {
				if p.slots[i].dirtyTxID == txID && p.slots[i].needsWALFlush {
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
	for i := range p.slots {
		if p.slots[i].dirtyTxID == txID && p.slots[i].needsWALFlush {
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
			s.dirtyTxID = 0
			s.slotLSN = 0
			s.versionLSN = topLSN
		case 0:
			s.detached = true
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
	p.dirtyUnflushedCount++
	p.pageMap[id] = vIdx
	p.decPinLocked(vSlot)
	p.mu.Unlock()
	return nil
}

func (p *bufferPool) rollbackDirtySlots(
	txID uint64,
	spTargetLSN uint64,
	isBornAfter func(page.ID) bool,
	prevSlotLSN func(page.ID) uint64,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx := range p.slots {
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
				if cur, ok := p.pageMap[s.pageID]; ok && cur == int32(idx) {
					delete(p.pageMap, s.pageID)
				}
			}
			s.pageID = 0
			s.dirtyTxID = 0
			s.slotLSN = 0
			s.versionLSN = 0
			s.verified.Store(0)
			s.detached = false
			s.refBit.Store(false)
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

func (p *bufferPool) discardDirtySlots(txID, minSlotLSN uint64, all bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx := range p.slots {
		s := &p.slots[idx]
		if s.dirtyTxID != txID {
			continue
		}
		if !all && !s.needsWALFlush && s.slotLSN <= minSlotLSN {
			continue
		}
		if s.needsWALFlush {
			s.needsWALFlush = false
			p.dirtyUnflushedCount--
		}
		if !s.detached {
			if cur, ok := p.pageMap[s.pageID]; ok && cur == int32(idx) {
				delete(p.pageMap, s.pageID)
			}
		}
		s.pageID = 0
		s.dirtyTxID = 0
		s.slotLSN = 0
		s.versionLSN = 0
		s.verified.Store(0)
		s.detached = false
		s.refBit.Store(false)
	}
}

func (p *bufferPool) resetForCheckpoint(resetLSN uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.slots {
		s := &p.slots[i]
		if s.dirtyTxID == 0 {
			s.slotLSN = 0
			if !s.loading && s.pageID != 0 && s.versionLSN > resetLSN {
				s.versionLSN = resetLSN
			}
		}
	}
}

func (p *bufferPool) resetAllForReplace() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.pageMap)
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
		s.pinCount = 0
		clear(s.data[:])
	}
}
