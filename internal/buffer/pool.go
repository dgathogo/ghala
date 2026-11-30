package buffer

import (
	"errors"
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

var (
	// ErrPageNotInPool indicates an operation referenced a page that is not
	// currently resident in the pool.
	ErrPageNotInPool = errors.New("buffer: page is not resident in the pool")

	// ErrWALNotDurable indicates a dirty frame's log sequence number exceeds
	// the durable WAL LSN, so writing it to storage would violate the
	// write-ahead logging invariant.
	ErrWALNotDurable = errors.New("buffer: page lsn exceeds durable wal lsn")

	// ErrNilIO indicates a pool was constructed without a storage backend.
	ErrNilIO = errors.New("buffer: storage backend must not be nil")

	// ErrPageResident indicates a page ID is already cached in the pool.
	ErrPageResident = errors.New("buffer: page is already resident in the pool")

	// ErrPagePinned indicates an operation cannot proceed because the frame
	// currently has active pins.
	ErrPagePinned = errors.New("buffer: page is currently pinned")
)

const maxReadAheadPages = 16

var errReadAheadSkipped = errors.New("buffer: read-ahead page skipped")

var readAheadBufPool = sync.Pool{
	New: func() any {
		return new([maxReadAheadPages * page.PageSize]byte)
	},
}

// Observer receives buffer pool lifecycle events. It is the pool's entire
// observable surface: hit/miss accounting, eviction, write-back, and
// durability refusals. Implementations must be safe for concurrent use; the
// pool invokes the observer while holding its own lock, so implementations
// must not call back into the pool.
type Observer interface {
	// OnPoolHit reports a page fetch served from a resident frame.
	OnPoolHit()
	// OnPoolMiss reports a page fetch that required storage I/O.
	OnPoolMiss()
	// OnPageEvict reports a resident frame evicted from the pool.
	OnPageEvict()
	// OnPageFlush reports a dirty frame successfully written to storage.
	OnPageFlush()
	// OnFlushRefusal reports a dirty frame the durability tripwire held back.
	OnFlushRefusal()
}

// Pool is a buffer pool caching page-sized frames over a storage.IO backend. It
// is the single owner of frame pin counts and dirty state; all operations are
// serialized by an internal mutex.
//
// Eviction follows the clock-sweep policy implemented by Replacer: only
// unpinned frames are candidates, and a dirty victim is written back to storage
// before its frame is reused. A dirty frame is never written while its LSN
// exceeds the durable WAL LSN (see SetDurableLSNProvider).
//
// The pool starts at a fixed capacity but may grow up to a configured maximum
// (see SetMaxFrames). Growth is what lets a single transaction whose working set
// exceeds the initial capacity complete: the pool is the only home for a
// transaction's modified pages until a checkpoint writes them to the base file,
// so a working set larger than the pool cannot be evicted and would otherwise
// abort the apply. The memory a grown pool holds is bounded by the transaction's
// working set, which the staged-row limit already bounds.
type Pool struct {
	mu         sync.Mutex
	frames     []*Frame
	pageTable  map[page.ID]FrameID
	replacer   *Replacer
	io         storage.IO
	freeFrames []FrameID
	nextPage   page.ID
	baseFrames int
	peakFrames int
	maxFrames  int
	durableLSN func() uint64
	obs        Observer
}

// NewPool creates a buffer pool with the given number of frames over io. The
// page allocator is seeded from the backend's current page count so newly
// allocated pages never collide with existing ones. A non-positive capacity is
// clamped to one frame.
func NewPool(io storage.IO, capacity int) (*Pool, error) {
	if io == nil {
		return nil, ErrNilIO
	}
	if capacity < 1 {
		capacity = 1
	}
	count, err := io.PageCount()
	if err != nil {
		return nil, err
	}

	p := &Pool{
		frames:     make([]*Frame, capacity),
		pageTable:  make(map[page.ID]FrameID, capacity),
		replacer:   NewReplacer(capacity),
		io:         io,
		freeFrames: make([]FrameID, 0, capacity),
		nextPage:   count,
		baseFrames: capacity,
		peakFrames: capacity,
	}
	for i := range p.frames {
		p.frames[i] = NewFrame()
		p.freeFrames = append(p.freeFrames, FrameID(i))
	}
	return p, nil
}

// SetObserver installs the pool's event observer. It must be called before
// the pool is used; passing nil disables reporting.
func (p *Pool) SetObserver(obs Observer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.obs = obs
}

// SetDurableLSNProvider installs a callback returning the highest log sequence
// number known to be durable in the WAL. While it is set, a dirty frame whose
// LSN exceeds the reported value is not written to storage. Passing nil
// disables the check.
func (p *Pool) SetDurableLSNProvider(fn func() uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.durableLSN = fn
}

// SetMaxFrames sets the maximum number of frames the pool may grow to. When the
// pool cannot evict a frame and its size is below the maximum, acquireFrame
// allocates a fresh frame instead of failing. A maximum at or below the current
// size (the default zero) disables growth: the pool stays at its initial
// capacity and reports ErrNoVictim/ErrWALNotDurable when it cannot evict.
func (p *Pool) SetMaxFrames(max int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.maxFrames = max
}

// Capacity returns the number of frames the pool currently holds. It starts at
// the capacity passed to NewPool, grows toward the maximum set by SetMaxFrames
// under pressure, and shrinks back toward base capacity once dirty frames are
// checkpointed clean.
func (p *Pool) Capacity() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.frames)
}

// PeakCapacity returns the highest frame capacity the pool has reached.
func (p *Pool) PeakCapacity() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peakFrames
}

// DirtyPageIDs returns the IDs of every dirty resident frame, in ascending
// order. It is the set a checkpoint must persist to the base file: a page that
// is not dirty already matches storage, so rewriting it would be wasted I/O.
func (p *Pool) DirtyPageIDs() []page.ID {
	p.mu.Lock()
	defer p.mu.Unlock()

	ids := make([]page.ID, 0, len(p.pageTable))
	for id, fid := range p.pageTable {
		if p.frames[fid].IsDirty() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// MarkClean clears the dirty flag on the named resident frames. A checkpoint
// calls it after writing their images to the base file, so the pool no longer
// needs to write them back and its dirty set shrinks to the pages changed since
// the checkpoint. IDs that are not resident are ignored.
func (p *Pool) MarkClean(ids []page.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, id := range ids {
		if fid, ok := p.pageTable[id]; ok {
			p.frames[fid].SetDirty(false)
		}
	}
	p.shrinkLocked()
}

// MarkCleanUpTo clears the dirty flag on the named resident frames whose LSN
// is at most maxLSN. Frames re-dirtied after the checkpoint snapshot (with a
// higher LSN or unstamped LSN 0) stay dirty so they are never silently evicted.
func (p *Pool) MarkCleanUpTo(ids []page.ID, maxLSN uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, id := range ids {
		if fid, ok := p.pageTable[id]; ok {
			f := p.frames[fid]
			if f.LSN() != 0 && f.LSN() <= maxLSN {
				f.SetDirty(false)
			}
		}
	}
	p.shrinkLocked()
}

// Shrink releases excess clean, unpinned frames beyond the pool's base capacity
// and returns the number of frames reclaimed.
func (p *Pool) Shrink() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.shrinkLocked()
}

func (p *Pool) shrinkLocked() int {
	if len(p.frames) <= p.baseFrames {
		return 0
	}
	reclaimed := 0
	for len(p.frames) > p.baseFrames {
		last := FrameID(len(p.frames) - 1)
		f := p.frames[last]
		if f.loading || f.IsPinned() || f.IsDirty() {
			break
		}
		if fid, ok := p.pageTable[f.PageID()]; ok && fid == last {
			if err := p.replacer.Remove(last); err != nil {
				break
			}
			delete(p.pageTable, f.PageID())
			f.Reset()
		} else {
			// Frame is on the freeFrames list; remove it.
			for i, ff := range p.freeFrames {
				if ff == last {
					p.freeFrames[i] = p.freeFrames[len(p.freeFrames)-1]
					p.freeFrames = p.freeFrames[:len(p.freeFrames)-1]
					break
				}
			}
		}
		p.frames[last] = nil
		p.frames = p.frames[:last]
		p.replacer.Shrink(len(p.frames))
		reclaimed++
	}
	return reclaimed
}

// ResidentCount returns the number of pages currently cached in the pool.
func (p *Pool) ResidentCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pageTable)
}

// PinCount returns the number of outstanding pins on the frame caching id.
// It returns ErrPageNotInPool if id is not resident.
func (p *Pool) PinCount(id page.ID) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.pageTable[id]
	if !ok {
		return 0, ErrPageNotInPool
	}
	return p.frames[fid].PinCount(), nil
}

// FetchPage returns the frame caching id, reading it from storage if it is not
// already resident. Disk I/O runs without holding Pool.mu so concurrent pool
// hits and fetches of other pages proceed without blocking on storage latency.
// The returned frame is pinned; the caller must release it with UnpinPage.
func (p *Pool) FetchPage(id page.ID) (*Frame, error) {
	for {
		p.mu.Lock()
		if fid, ok := p.pageTable[id]; ok {
			f := p.frames[fid]
			if f.loading {
				if f.loadDone == nil {
					f.loadDone = make(chan struct{})
				}
				done := f.loadDone
				p.mu.Unlock()
				<-done
				continue
			}
			f.Pin()
			p.replacer.Pin(fid)
			if p.obs != nil {
				p.obs.OnPoolHit()
			}
			p.mu.Unlock()
			return f, nil
		}
		if p.obs != nil {
			p.obs.OnPoolMiss()
		}

		fid, err := p.acquireFrame()
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		f := p.frames[fid]
		f.SetPageID(id)
		f.loading = true
		f.loadDone = nil
		f.Pin()
		p.pageTable[id] = fid
		p.mu.Unlock()

		// Perform storage read and CRC32 verification outside Pool.mu.
		readErr := p.io.ReadPage(id, f.Data())
		if readErr == nil {
			if sp, wrapErr := page.WrapSlottedPageValue(f.Data()); wrapErr == nil {
				readErr = sp.VerifyChecksum()
			}
		}

		p.mu.Lock()
		err = p.finishFrameLoadLocked(id, fid, readErr, true)
		p.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return f, nil
	}
}

// FetchPageWithReadAhead behaves like FetchPage for id while speculatively
// loading up to maxReadAhead contiguous non-resident pages in a single batched
// storage read when the backend implements storage.BatchReader.
func (p *Pool) FetchPageWithReadAhead(id page.ID, maxReadAhead int) (*Frame, error) {
	if maxReadAhead <= 1 {
		return p.FetchPage(id)
	}
	br, hasBatch := p.io.(storage.BatchReader)
	if !hasBatch {
		return p.FetchPage(id)
	}
	wantTotal := min(maxReadAhead, maxReadAheadPages)

	for {
		p.mu.Lock()
		if fid, ok := p.pageTable[id]; ok {
			f := p.frames[fid]
			if f.loading {
				if f.loadDone == nil {
					f.loadDone = make(chan struct{})
				}
				done := f.loadDone
				p.mu.Unlock()
				<-done
				continue
			}
			f.Pin()
			p.replacer.Pin(fid)
			if p.obs != nil {
				p.obs.OnPoolHit()
			}
			p.mu.Unlock()
			return f, nil
		}
		if p.obs != nil {
			p.obs.OnPoolMiss()
		}

		fid0, err := p.acquireFrame()
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		f0 := p.frames[fid0]
		f0.SetPageID(id)
		f0.loading = true
		f0.loadDone = nil
		f0.Pin()
		p.pageTable[id] = fid0

		var fids [maxReadAheadPages]FrameID
		fids[0] = fid0
		count := 1

		maxExtra := min(wantTotal-1, len(p.frames)/2)
		for k := 1; k <= maxExtra; k++ {
			nextID := id + page.ID(k)
			if nextID <= id {
				break
			}
			if _, exists := p.pageTable[nextID]; exists {
				break
			}
			rfid, ok := p.acquireCleanFrameLocked()
			if !ok {
				break
			}
			rf := p.frames[rfid]
			rf.SetPageID(nextID)
			rf.loading = true
			rf.loadDone = nil
			p.pageTable[nextID] = rfid
			fids[count] = rfid
			count++
		}
		p.mu.Unlock()

		var pageErrs [maxReadAheadPages]error
		if count == 1 {
			readErr := p.io.ReadPage(id, f0.Data())
			if readErr == nil {
				if sp, wrapErr := page.WrapSlottedPageValue(f0.Data()); wrapErr == nil {
					readErr = sp.VerifyChecksum()
				}
			}
			pageErrs[0] = readErr
		} else {
			slab := readAheadBufPool.Get().(*[maxReadAheadPages * page.PageSize]byte)
			pagesRead, readErr := br.ReadPages(id, slab[:count*page.PageSize])
			if pagesRead == 0 {
				if readErr == nil {
					readErr = storage.ErrShortRead
				}
				pageErrs[0] = readErr
				for i := 1; i < count; i++ {
					pageErrs[i] = errReadAheadSkipped
				}
			} else {
				for i := range pagesRead {
					rf := p.frames[fids[i]]
					off := i * page.PageSize
					copy(rf.Data(), slab[off:off+page.PageSize])
					if sp, wrapErr := page.WrapSlottedPageValue(rf.Data()); wrapErr == nil {
						if i > 0 && sp.PageType() == page.PageTypeFree {
							pageErrs[i] = errReadAheadSkipped
						} else {
							pageErrs[i] = sp.VerifyChecksum()
						}
					}
				}
				for i := pagesRead; i < count; i++ {
					pageErrs[i] = errReadAheadSkipped
				}
			}
			readAheadBufPool.Put(slab)
		}

		p.mu.Lock()
		for i := 1; i < count; i++ {
			specErr := pageErrs[i]
			if specErr == nil && pageErrs[0] != nil {
				specErr = errReadAheadSkipped
			}
			_ = p.finishFrameLoadLocked(id+page.ID(i), fids[i], specErr, false)
		}
		primaryErr := p.finishFrameLoadLocked(id, fid0, pageErrs[0], true)
		p.mu.Unlock()
		if primaryErr != nil {
			return nil, primaryErr
		}
		return f0, nil
	}
}

func (p *Pool) finishFrameLoadLocked(id page.ID, fid FrameID, loadErr error, pin bool) error {
	f := p.frames[fid]
	f.loading = false
	if f.loadDone != nil {
		close(f.loadDone)
		f.loadDone = nil
	}
	if loadErr != nil {
		delete(p.pageTable, id)
		f.Reset()
		p.freeFrames = append(p.freeFrames, fid)
		return loadErr
	}
	if regErr := p.replacer.Register(fid); regErr != nil {
		delete(p.pageTable, id)
		f.Reset()
		p.freeFrames = append(p.freeFrames, fid)
		return regErr
	}
	if pin {
		p.replacer.Pin(fid)
	}
	return nil
}

// acquireCleanFrameLocked returns a free frame or evicts a clean, unpinned
// resident frame without growing the pool or flushing dirty frames. Caller holds p.mu.
func (p *Pool) acquireCleanFrameLocked() (FrameID, bool) {
	if n := len(p.freeFrames); n > 0 {
		fid := p.freeFrames[n-1]
		p.freeFrames = p.freeFrames[:n-1]
		p.frames[fid].Reset()
		return fid, true
	}
	victim, err := p.replacer.EvictWhere(func(fid FrameID) bool {
		return !p.frames[fid].IsDirty()
	})
	if err != nil {
		return 0, false
	}
	f := p.frames[victim]
	delete(p.pageTable, f.PageID())
	f.Reset()
	if p.obs != nil {
		p.obs.OnPageEvict()
	}
	return victim, true
}

// UnpinPage releases one pin on the frame caching id, marking it dirty if
// dirty is true. It returns ErrPageNotInPool if id is not resident.
func (p *Pool) UnpinPage(id page.ID, dirty bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.pageTable[id]
	if !ok {
		return ErrPageNotInPool
	}
	f := p.frames[fid]
	if err := f.Unpin(); err != nil {
		return err
	}
	if dirty {
		f.SetDirty(true)
	}
	return p.replacer.Unpin(fid)
}

// FlushPage writes the frame caching id to storage if it is dirty and clears
// its dirty flag. It returns ErrPageNotInPool if id is not resident, or
// ErrWALNotDurable if the frame's LSN exceeds the durable WAL LSN.
func (p *Pool) FlushPage(id page.ID) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.pageTable[id]
	if !ok {
		return ErrPageNotInPool
	}
	return p.flushFrame(p.frames[fid])
}

// FlushAll writes every resident dirty frame to storage, stopping at the first
// error.
func (p *Pool) FlushAll() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, fid := range p.pageTable {
		if err := p.flushFrame(p.frames[fid]); err != nil {
			return err
		}
	}
	return nil
}

// FlushAllDurable writes every resident dirty frame whose WAL record is
// durable, skipping frames the durability tripwire refuses instead of
// failing. It is the sweep an administrative flush wants: write everything
// safely writable, hold back the rest. Storage errors other than a tripwire
// refusal still abort the sweep.
func (p *Pool) FlushAllDurable() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, fid := range p.pageTable {
		if err := p.flushFrame(p.frames[fid]); err != nil && !errors.Is(err, ErrWALNotDurable) {
			return err
		}
	}
	return nil
}

// NewPage reserves a fresh page ID and returns a pinned, dirty, zeroed frame
// for it. The page is not written to storage until the frame is flushed or
// evicted.
func (p *Pool) NewPage() (page.ID, *Frame, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Skip IDs a caller pinned via NewPageWithID: issuing one would overwrite
	// the page table entry and orphan the old frame, which stays registered in
	// the replacer and writes its stale image over the new page on eviction.
	for _, ok := p.pageTable[p.nextPage]; ok; _, ok = p.pageTable[p.nextPage] {
		p.nextPage++
	}

	fid, err := p.acquireFrame()
	if err != nil {
		return 0, nil, err
	}

	id := p.nextPage
	p.nextPage++

	f := p.frames[fid]
	f.SetPageID(id)
	f.SetDirty(true)
	if err := p.replacer.Register(fid); err != nil {
		p.freeFrames = append(p.freeFrames, fid)
		return 0, nil, err
	}
	p.replacer.Pin(fid)
	f.Pin()
	p.pageTable[id] = fid
	return id, f, nil
}

// NewPageWithID creates a pinned, dirty, zeroed frame for a specific page ID.
// It is used when the caller owns page allocation (for example a durable
// watermark) and needs the pool to cache the page under that ID. It returns
// ErrPageResident if the ID is already cached.
//
// The allocator is advanced past id so a later NewPage cannot reissue it —
// reissuing would overwrite the page table entry and orphan the old frame.
func (p *Pool) NewPageWithID(id page.ID) (*Frame, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := p.pageTable[id]; ok {
		return nil, ErrPageResident
	}
	if id >= p.nextPage {
		p.nextPage = id + 1
	}
	fid, err := p.acquireFrame()
	if err != nil {
		return nil, err
	}
	f := p.frames[fid]
	f.SetPageID(id)
	f.SetDirty(true)
	if err := p.replacer.Register(fid); err != nil {
		p.freeFrames = append(p.freeFrames, fid)
		return nil, err
	}
	p.replacer.Pin(fid)
	f.Pin()
	p.pageTable[id] = fid
	return f, nil
}

// DeletePage drops the resident frame caching id so its slot can be reused.
// The caller must not hold pins on the page. It returns ErrPageNotInPool if id
// is not resident.
func (p *Pool) DeletePage(id page.ID) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	fid, ok := p.pageTable[id]
	if !ok {
		return ErrPageNotInPool
	}
	f := p.frames[fid]
	if f.IsPinned() {
		return ErrPagePinned
	}
	if err := p.replacer.Remove(fid); err != nil {
		return err
	}
	delete(p.pageTable, id)

	f.Reset()
	p.freeFrames = append(p.freeFrames, fid)
	return nil
}

// acquireFrame returns a frame that is untracked by the replacer and ready to
// be filled. It prefers never-used frames, then evicts an unpinned frame,
// writing a dirty victim back to storage first. The caller holds p.mu.
//
// Eviction skips frames it cannot write back — a dirty frame whose WAL record
// is not yet durable — so a pool full of undurable pages still yields a clean
// victim instead of failing. When no frame can be evicted and the pool is below
// its maximum size, it grows by one frame rather than failing: the pool is the
// only home for a transaction's modified pages, so a working set larger than
// the pool must be accommodated. Only when growth is disabled or exhausted does
// it fail, reporting ErrWALNotDurable when the tripwire was the reason and
// ErrNoVictim otherwise.
func (p *Pool) acquireFrame() (FrameID, error) {
	if n := len(p.freeFrames); n > 0 {
		fid := p.freeFrames[n-1]
		p.freeFrames = p.freeFrames[:n-1]
		// A frame returned to the free list may hold stale bytes from a
		// failed fetch; reset it so callers always see a clean frame.
		p.frames[fid].Reset()
		return fid, nil
	}

	durable, hasDurable := uint64(0), p.durableLSN != nil
	if hasDurable {
		durable = p.durableLSN()
	}
	// skipped records that the sweep passed over at least one dirty frame the
	// tripwire held back, so the refusal is observable even though the pool
	// found another victim.
	skipped := false
	victim, err := p.replacer.EvictWhere(func(fid FrameID) bool {
		if p.evictable(p.frames[fid], durable, hasDurable) {
			return true
		}
		skipped = true
		return false
	})
	if err != nil {
		// No reusable frame. Grow the pool if it is below its maximum, so a
		// transaction whose working set exceeds the initial capacity can still
		// complete.
		if fid, ok := p.grow(); ok {
			return fid, nil
		}
		// Growth is disabled or exhausted. When the tripwire held frames back,
		// report the refusal and surface it as the durability sentinel rather
		// than the generic "no victim".
		if errors.Is(err, ErrNoVictim) && skipped {
			if p.obs != nil {
				p.obs.OnFlushRefusal()
			}
			return 0, ErrWALNotDurable
		}
		return 0, err
	}
	if skipped && p.obs != nil {
		p.obs.OnFlushRefusal()
	}
	f := p.frames[victim]
	if err := p.flushFrame(f); err != nil {
		// The predicate admitted the frame, so a refusal here is a real I/O
		// error; restore its eviction eligibility and leave it resident.
		if regErr := p.replacer.Register(victim); regErr != nil {
			return 0, errors.Join(err, regErr)
		}
		return 0, err
	}
	delete(p.pageTable, f.PageID())
	f.Reset()
	if p.obs != nil {
		p.obs.OnPageEvict()
	}
	return victim, nil
}

// grow allocates a fresh frame when the pool is below its maximum size. It
// reports false when growth is disabled or the pool is already at its maximum,
// leaving the caller to report the eviction failure. The new frame is untracked
// by the replacer, matching acquireFrame's contract; the caller registers it.
// The caller holds p.mu.
func (p *Pool) grow() (FrameID, bool) {
	if p.maxFrames <= len(p.frames) {
		return 0, false
	}
	fid := FrameID(len(p.frames))
	p.frames = append(p.frames, NewFrame())
	p.replacer.Grow(1)
	if len(p.frames) > p.peakFrames {
		p.peakFrames = len(p.frames)
	}
	return fid, true
}

// evictable reports whether a frame may be reused: a clean frame always, a
// dirty frame only when its WAL record is durable. A dirty frame with LSN 0 was
// never framed, and one whose LSN exceeds the durable watermark has a frame the
// log has not yet flushed; writing either to the base file would violate the
// write-ahead invariant. With no durable-LSN provider the tripwire is disabled
// and every frame is evictable.
func (p *Pool) evictable(f *Frame, durable uint64, hasDurable bool) bool {
	if !f.IsDirty() || !hasDurable {
		return true
	}
	lsn := f.LSN()
	return lsn != 0 && lsn <= durable
}

// flushFrame writes a dirty frame to storage and clears its dirty flag. The
// caller holds p.mu.
func (p *Pool) flushFrame(f *Frame) error {
	if !f.IsDirty() {
		return nil
	}
	f.Lock()
	defer f.Unlock()
	if p.durableLSN != nil {
		// Two refusals guard the write-ahead invariant. First, a dirty frame
		// whose LSN was never stamped (LSN 0) is a mutation whose WAL frame
		// does not exist yet: persisting it would put uncommitted rows on the
		// base file. Second, a stamped LSN beyond the durable WAL LSN means
		// the frame's WAL record is not fsynced. Both must stay in the pool
		// until the WAL covers them.
		if lsn := f.LSN(); lsn == 0 || lsn > p.durableLSN() {
			if p.obs != nil {
				p.obs.OnFlushRefusal()
			}
			return ErrWALNotDurable
		}
	}
	if sp, wrapErr := page.WrapSlottedPageValue(f.Data()); wrapErr == nil {
		sp.StampChecksum()
	}
	if err := p.io.WritePage(f.PageID(), f.Data()); err != nil {
		return err
	}
	f.SetDirty(false)
	if p.obs != nil {
		p.obs.OnPageFlush()
	}
	return nil
}
