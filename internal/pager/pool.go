package pager

import (
	"context"
	"runtime/trace"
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

const (
	pinCountMask   uint64 = 0xffffffff
	slotFlagBusy   uint64 = 1 << 32
	slotGenShift          = 33
	hitStripeCount        = 16
	hitStripeMask         = hitStripeCount - 1
)

type cleanDirEntry struct {
	pageID  page.ID
	slotIdx int32
}

type cleanDirBucket struct {
	entries []cleanDirEntry
}

type paddedHitCounter struct {
	v atomic.Uint64
	_ [56]byte
}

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
	pinState      atomic.Uint64
	data          page.Buffer
}

func (s *frameSlot) currentPinCount() int32 {
	return int32(s.pinState.Load() & pinCountMask)
}

func (s *frameSlot) publishCleanLocked() {
	for {
		st := s.pinState.Load()
		next := (((st >> slotGenShift) + 1) << slotGenShift) | (st & pinCountMask)
		if s.pinState.CompareAndSwap(st, next) {
			return
		}
	}
}

func (s *frameSlot) markBusyLocked() {
	for {
		st := s.pinState.Load()
		if (st & slotFlagBusy) != 0 {
			return
		}
		next := (((st >> slotGenShift) + 1) << slotGenShift) | slotFlagBusy | (st & pinCountMask)
		if s.pinState.CompareAndSwap(st, next) {
			return
		}
	}
}

func (s *frameSlot) tryClaimZeroPinBusy() bool {
	for {
		st := s.pinState.Load()
		if (st & pinCountMask) != 0 {
			return false
		}
		next := (((st >> slotGenShift) + 1) << slotGenShift) | slotFlagBusy | 1
		if s.pinState.CompareAndSwap(st, next) {
			return true
		}
	}
}

func (s *frameSlot) markBusyAndIncPinLocked(pinnedFrames *atomic.Int64) {
	for {
		st := s.pinState.Load()
		count := st & pinCountMask
		next := (((st >> slotGenShift) + 1) << slotGenShift) | slotFlagBusy | (count + 1)
		if s.pinState.CompareAndSwap(st, next) {
			if count == 0 {
				pinnedFrames.Add(1)
			}
			return
		}
	}
}

type bufferPool struct {
	mu                  sync.Mutex
	slots               []frameSlot
	pageMap             map[page.ID]int32
	dirtySlots          []int32
	dirtySlotPos        []int32
	cleanDir            []atomic.Pointer[cleanDirBucket]
	cleanDirMask        uint32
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
	hitStripes   [hitStripeCount]paddedHitCounter
	misses       atomic.Uint64
	evictions    atomic.Uint64
	dirtySpills  atomic.Uint64
	pinnedFrames atomic.Int64
}

func newBufferPool(
	cacheSizeBytes int64,
	usableSize int,
	loadPage loadPageFn,
	walLoad walLoadFn,
	spill spillFn,
) (*bufferPool, error) {
	if !page.ValidUsableSize(usableSize) {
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
	cleanBuckets := 16
	for cleanBuckets < numFrames*2 {
		cleanBuckets *= 2
	}

	slots := make([]frameSlot, numFrames)
	dirtySlotPos := make([]int32, numFrames)
	for i := range slots {
		slots[i].pinState.Store(slotFlagBusy)
		dirtySlotPos[i] = -1
	}

	return &bufferPool{
		slots:          slots,
		pageMap:        make(map[page.ID]int32, numFrames),
		dirtySlotPos:   dirtySlotPos,
		cleanDir:       make([]atomic.Pointer[cleanDirBucket], cleanBuckets),
		cleanDirMask:   uint32(cleanBuckets - 1),
		usableSize:     usableSize,
		maxDirtyFrames: maxDirty,
		loadPage:       loadPage,
		walLoad:        walLoad,
		spill:          spill,
	}, nil
}

func (p *bufferPool) recordHit(slotIdx int32) {
	p.hitStripes[uint32(slotIdx)&hitStripeMask].v.Add(1)
}

func (p *bufferPool) totalHits() uint64 {
	total := p.hits.Load()
	for i := range p.hitStripes {
		total += p.hitStripes[i].v.Load()
	}
	return total
}

func (p *bufferPool) trackDirtySlotLocked(idx int32) {
	if p.dirtySlotPos[idx] >= 0 {
		return
	}
	p.dirtySlotPos[idx] = int32(len(p.dirtySlots))
	p.dirtySlots = append(p.dirtySlots, idx)
}

func (p *bufferPool) untrackDirtySlotLocked(idx int32) {
	pos := p.dirtySlotPos[idx]
	if pos < 0 {
		return
	}
	lastPos := len(p.dirtySlots) - 1
	if int(pos) != lastPos {
		movedIdx := p.dirtySlots[lastPos]
		p.dirtySlots[pos] = movedIdx
		p.dirtySlotPos[movedIdx] = pos
	}
	p.dirtySlots = p.dirtySlots[:lastPos]
	p.dirtySlotPos[idx] = -1
}

func (p *bufferPool) lookupCleanDir(id page.ID) (int32, bool) {
	b := p.cleanDir[uint32(id)&p.cleanDirMask].Load()
	if b == nil {
		return -1, false
	}
	for _, ent := range b.entries {
		if ent.pageID == id {
			return ent.slotIdx, true
		}
	}
	return -1, false
}

func (p *bufferPool) putCleanDirLocked(id page.ID, slotIdx int32) {
	bi := uint32(id) & p.cleanDirMask
	old := p.cleanDir[bi].Load()
	if old == nil {
		p.cleanDir[bi].Store(&cleanDirBucket{
			entries: []cleanDirEntry{{pageID: id, slotIdx: slotIdx}},
		})
		return
	}
	for _, ent := range old.entries {
		if ent.pageID == id {
			if ent.slotIdx == slotIdx {
				return
			}
			newEntries := make([]cleanDirEntry, len(old.entries))
			copy(newEntries, old.entries)
			for i := range newEntries {
				if newEntries[i].pageID == id {
					newEntries[i].slotIdx = slotIdx
					break
				}
			}
			p.cleanDir[bi].Store(&cleanDirBucket{entries: newEntries})
			return
		}
	}
	newEntries := make([]cleanDirEntry, len(old.entries)+1)
	copy(newEntries, old.entries)
	newEntries[len(old.entries)] = cleanDirEntry{pageID: id, slotIdx: slotIdx}
	p.cleanDir[bi].Store(&cleanDirBucket{entries: newEntries})
}

func (p *bufferPool) removeCleanDirLocked(id page.ID, slotIdx int32) {
	bi := uint32(id) & p.cleanDirMask
	old := p.cleanDir[bi].Load()
	if old == nil {
		return
	}
	pos := -1
	for i, ent := range old.entries {
		if ent.pageID == id {
			if slotIdx >= 0 && ent.slotIdx != slotIdx {
				return
			}
			pos = i
			break
		}
	}
	if pos < 0 {
		return
	}
	if len(old.entries) == 1 {
		p.cleanDir[bi].Store(nil)
		return
	}
	newEntries := make([]cleanDirEntry, 0, len(old.entries)-1)
	newEntries = append(newEntries, old.entries[:pos]...)
	newEntries = append(newEntries, old.entries[pos+1:]...)
	p.cleanDir[bi].Store(&cleanDirBucket{entries: newEntries})
}

func (p *bufferPool) clearCleanDirLocked() {
	for i := range p.cleanDir {
		if p.cleanDir[i].Load() != nil {
			p.cleanDir[i].Store(nil)
		}
	}
}

func (p *bufferPool) tryPinCleanSlot(s *frameSlot) bool {
	for {
		st := s.pinState.Load()
		if (st & slotFlagBusy) != 0 {
			return false
		}
		next := st + 1
		if (next & pinCountMask) == 0 {
			return false
		}
		if s.pinState.CompareAndSwap(st, next) {
			if (st & pinCountMask) == 0 {
				p.pinnedFrames.Add(1)
			}
			return true
		}
	}
}

func (p *bufferPool) incPinLocked(s *frameSlot) {
	after := s.pinState.Add(1)
	if (after & pinCountMask) == 1 {
		p.pinnedFrames.Add(1)
	}
}

func (p *bufferPool) decPinLocked(s *frameSlot) {
	for {
		st := s.pinState.Load()
		count := st & pinCountMask
		if count == 0 {
			return
		}
		if s.pinState.CompareAndSwap(st, st-1) {
			if count == 1 {
				p.pinnedFrames.Add(-1)
			}
			return
		}
	}
}

func (p *bufferPool) unpinSlot(slotIdx int32) {
	p.decPinLocked(&p.slots[slotIdx])
}

func (p *bufferPool) unpinWritableSlot(slotIdx int32, pendingVerified uint64) {
	p.mu.Lock()
	s := &p.slots[slotIdx]
	if pendingVerified != 0 && s.currentPinCount() == 1 && !s.loading && !s.flushing {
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
	if s.currentPinCount() != 1 {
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
	for step := range 2 * n {
		idx := p.clockHand
		p.clockHand = (idx + 1) % n
		s := &p.slots[idx]
		if s.currentPinCount() != 0 || s.loading || s.flushing || s.needsWALFlush {
			continue
		}
		if step < n && s.refBit.Swap(false) {
			continue
		}
		if !s.tryClaimZeroPinBusy() {
			continue
		}
		p.pinnedFrames.Add(1)
		if s.pageID != 0 {
			p.removeCleanDirLocked(s.pageID, int32(idx))
			if !s.detached {
				if cur, ok := p.pageMap[s.pageID]; ok && cur == int32(idx) {
					delete(p.pageMap, s.pageID)
				}
			}
			p.evictions.Add(1)
		}
		if s.dirtyTxID != 0 {
			p.untrackDirtySlotLocked(int32(idx))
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
		return int32(idx), true
	}
	return -1, false
}

func (p *bufferPool) findDirtyVictimLocked(txID uint64) (int32, bool) {
	n := len(p.dirtySlots)
	if n == 0 {
		return -1, false
	}
	start := p.dirtyHand % n
	for step := range n {
		pos := (start + step) % n
		idx := p.dirtySlots[pos]
		s := &p.slots[idx]
		if s.dirtyTxID == txID && s.needsWALFlush && s.currentPinCount() == 0 && !s.loading && !s.flushing {
			p.dirtyHand = (pos + 1) % n
			return idx, true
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

	var slotLSN uint64
	var err error
	if trace.IsEnabled() {
		reg := trace.StartRegion(traceCtx(ctx), "ghala.pool_spill")
		slotLSN, err = p.spill(ctx, txID, targetID, &s.data)
		reg.End()
	} else {
		slotLSN, err = p.spill(ctx, txID, targetID, &s.data)
	}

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
	if s.dirtyTxID != 0 {
		p.untrackDirtySlotLocked(vIdx)
	}
	s.dirtyTxID = 0
	s.slotLSN = 0
	s.verified.Store(0)
	s.needsWALFlush = false
	s.detached = false
	s.markBusyLocked()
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
			old.markBusyLocked()
			p.removeCleanDirLocked(targetID, existingIdx)
		} else {
			if old.currentPinCount() != 0 || old.loading || old.flushing {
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
			p.untrackDirtySlotLocked(existingIdx)
			old.pageID = 0
			old.versionLSN = 0
			old.dirtyTxID = 0
			old.slotLSN = 0
			old.detached = false
			old.refBit.Store(false)
			old.markBusyLocked()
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
	dstSlot.markBusyLocked()
	p.dirtyUnflushedCount++
	p.trackDirtySlotLocked(dstSlotIdx)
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
	p.releaseLoadingSlotLocked(vIdx)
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
	s.refBit.Store(true)

	latestLSN := walIdx.LatestLSN(id)
	isLatest := (inWAL && walLSN == latestLSN) || (!inWAL && latestLSN == 0)
	if isLatest {
		if existingIdx, ok := p.pageMap[id]; !ok {
			s.detached = false
			p.pageMap[id] = vIdx
			s.publishCleanLocked()
			p.putCleanDirLocked(id, vIdx)
		} else if existing := &p.slots[existingIdx]; existing.dirtyTxID == 0 && existing.versionLSN < s.versionLSN {
			existing.detached = true
			existing.markBusyLocked()
			p.removeCleanDirLocked(id, existingIdx)
			s.detached = false
			p.pageMap[id] = vIdx
			s.publishCleanLocked()
			p.putCleanDirLocked(id, vIdx)
		} else {
			s.detached = true
			s.markBusyLocked()
		}
	} else {
		s.detached = true
		s.markBusyLocked()
	}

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

	walLSN, inWAL, baseCkpt := walIdx.lookupReadFast(id, snapshotLSN)
	if slotIdx, ok := p.lookupCleanDir(id); ok {
		s := &p.slots[slotIdx]
		if p.tryPinCleanSlot(s) {
			match := s.pageID == id
			if match {
				if inWAL {
					match = s.versionLSN == walLSN
				} else {
					match = s.versionLSN <= baseCkpt
				}
			}
			if match {
				if !s.refBit.Load() {
					s.refBit.Store(true)
				}
				p.recordHit(slotIdx)
				return p.makePageViewLocked(pins, slotIdx, id), nil
			}
			p.unpinSlot(slotIdx)
		}
	}

	stateMu.RLock()
	walLSN, walOff, inWAL := walIdx.Lookup(id, snapshotLSN)
	baseCkpt = walIdx.BaseCheckpointLSN()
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
