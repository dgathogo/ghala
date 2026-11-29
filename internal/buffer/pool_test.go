// Package buffer tests: the buffer pool manager.
//
// Semantics under test:
//   - The pool caches a fixed number of page-sized frames over a storage.IO
//     backend. Fetching a page reads it from storage into a frame and pins it;
//     fetching a resident page returns the same frame and increments its pin
//     count without touching storage again.
//   - A frame is only reused for a different page when it is unpinned. When a
//     dirty frame is reused, its contents are written back to storage first.
//   - NewPage reserves a fresh, monotonically increasing page ID, returns a
//     pinned, dirty, zeroed frame, and does not write to storage until the
//     frame is flushed or evicted.
//   - FlushPage writes a dirty frame to storage and clears its dirty flag;
//     flushing a clean frame performs no write.
//   - A dirty frame is never written to storage while its log sequence number
//     exceeds the durable WAL LSN; the flush is refused with a sentinel and the
//     frame stays dirty until the durable LSN catches up.
//   - Fetching when every frame is pinned reports a sentinel "no victim" error.
//   - DeletePage drops a resident frame so its slot can be reused.
package buffer

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// countingIO wraps an in-memory storage.IO and counts page reads and writes.
type countingIO struct {
	*iotest.FaultIO
	reads  atomic.Int64
	writes atomic.Int64
}

func (c *countingIO) ReadPage(id page.ID, buf []byte) error {
	c.reads.Add(1)
	return c.FaultIO.ReadPage(id, buf)
}

func (c *countingIO) WritePage(id page.ID, buf []byte) error {
	c.writes.Add(1)
	return c.FaultIO.WritePage(id, buf)
}

// seedPage writes a page filled with fill into the backend, bypassing the
// read/write counters so seeding does not perturb the assertions.
func seedPage(t *testing.T, io storage.IO, id page.ID, fill byte) {
	t.Helper()
	buf := make([]byte, page.PageSize)
	for i := range buf {
		buf[i] = fill
	}
	backend := io
	if c, ok := io.(*countingIO); ok {
		backend = c.FaultIO
	}
	if err := backend.WritePage(id, buf); err != nil {
		t.Fatalf("seed page %d: %v", id, err)
	}
}

func newTestPool(t *testing.T, capacity int) (*Pool, *countingIO) {
	t.Helper()
	io := &countingIO{FaultIO: iotest.NewFaultIO()}
	p, err := NewPool(io, capacity)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	return p, io
}

func TestPool_FetchPageReadsFromStorage(t *testing.T) {
	p, _ := newTestPool(t, 4)
	seedPage(t, p.io, 3, 0x11)

	f, err := p.FetchPage(3)
	if err != nil {
		t.Fatalf("fetch page 3: %v", err)
	}
	if f.PageID() != 3 {
		t.Fatalf("frame page id = %d, want 3", f.PageID())
	}
	if f.PinCount() != 1 {
		t.Fatalf("pin count = %d, want 1", f.PinCount())
	}
	if f.Data()[0] != 0x11 || f.Data()[page.PageSize-1] != 0x11 {
		t.Fatal("frame data does not match stored page")
	}
}

func TestPool_FetchPageCachesAndPins(t *testing.T) {
	p, io := newTestPool(t, 4)
	seedPage(t, p.io, 1, 0x22)

	first, err := p.FetchPage(1)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	second, err := p.FetchPage(1)
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if first != second {
		t.Fatal("resident page must return the same frame")
	}
	if first.PinCount() != 2 {
		t.Fatalf("pin count = %d, want 2", first.PinCount())
	}
	if got := io.reads.Load(); got != 1 {
		t.Fatalf("storage reads = %d, want 1", got)
	}
}

func TestPool_FetchMissingPageReturnsError(t *testing.T) {
	p, _ := newTestPool(t, 4)
	if _, err := p.FetchPage(9); !errors.Is(err, storage.ErrShortRead) {
		t.Fatalf("fetch missing page: got %v, want ErrShortRead", err)
	}
}

// TestPool_NewPageWithIDAdvancesAllocator pins the allocator-collision
// invariant: NewPageWithID must advance the allocator past its ID, and NewPage
// must skip resident IDs. Before the fix, NewPageWithID(0) followed by NewPage
// reissued ID 0, overwriting the page table entry and orphaning the old frame —
// which stayed registered in the replacer and wrote its stale image over the
// new page on eviction. Found by FuzzPoolOpSequence.
func TestPool_NewPageWithIDAdvancesAllocator(t *testing.T) {
	p, _ := newTestPool(t, 4)

	if _, err := p.NewPageWithID(0); err != nil {
		t.Fatalf("NewPageWithID(0): %v", err)
	}
	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage after NewPageWithID(0): %v", err)
	}
	if id == 0 {
		t.Fatal("NewPage reissued page 0 already claimed by NewPageWithID")
	}
	if f.PageID() != id {
		t.Fatalf("frame page id = %d, want %d", f.PageID(), id)
	}

	// The allocator must also skip a resident ID claimed out of order.
	if _, err := p.NewPageWithID(id + 5); err != nil {
		t.Fatalf("NewPageWithID(%d): %v", id+5, err)
	}
	for range 10 {
		next, _, err := p.NewPage()
		if err != nil {
			t.Fatalf("NewPage: %v", err)
		}
		if next == id+5 {
			t.Fatalf("NewPage reissued resident page %d", id+5)
		}
		// Release each page so the fixed-capacity pool never runs out of
		// victims; the allocator invariant is independent of residency.
		if err := p.UnpinPage(next, false); err != nil {
			t.Fatalf("UnpinPage(%d): %v", next, err)
		}
	}
}

func TestPool_NewPageAllocatesMonotonicIDs(t *testing.T) {
	p, io := newTestPool(t, 4)

	id0, f0, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	id1, f1, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	if id1 != id0+1 {
		t.Fatalf("page ids not monotonic: %d then %d", id0, id1)
	}
	if f0.PinCount() != 1 || f1.PinCount() != 1 {
		t.Fatal("new pages must be pinned")
	}
	if !f0.IsDirty() || !f1.IsDirty() {
		t.Fatal("new pages must be dirty")
	}
	for i, b := range f0.Data() {
		if b != 0 {
			t.Fatalf("new page data[%d] = %d, want 0", i, b)
		}
	}
	if got := io.writes.Load(); got != 0 {
		t.Fatalf("NewPage wrote to storage %d times, want 0", got)
	}
}

func TestPool_UnpinUnknownPageRejected(t *testing.T) {
	p, _ := newTestPool(t, 4)
	if err := p.UnpinPage(7, false); !errors.Is(err, ErrPageNotInPool) {
		t.Fatalf("unpin unknown page: got %v, want ErrPageNotInPool", err)
	}
}

func TestPool_FlushPageWritesDirtyFrame(t *testing.T) {
	p, io := newTestPool(t, 4)
	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	f.Data()[0] = 0xAB

	if err := p.FlushPage(id); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if f.IsDirty() {
		t.Fatal("frame must be clean after flush")
	}
	if got := io.writes.Load(); got != 1 {
		t.Fatalf("storage writes = %d, want 1", got)
	}

	// The bytes must be readable back from storage.
	buf := make([]byte, page.PageSize)
	if err := p.io.ReadPage(id, buf); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if buf[0] != 0xAB {
		t.Fatalf("stored byte = %#x, want 0xAB", buf[0])
	}
}

func TestPool_FlushPageSkipsCleanFrame(t *testing.T) {
	p, io := newTestPool(t, 4)
	seedPage(t, p.io, 2, 0x33)

	if _, err := p.FetchPage(2); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := p.FlushPage(2); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := io.writes.Load(); got != 0 {
		t.Fatalf("flushing a clean frame wrote %d times, want 0", got)
	}
}

func TestPool_EvictionWritesDirtyFrameBack(t *testing.T) {
	p, io := newTestPool(t, 2)

	id0, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	if err := p.UnpinPage(id0, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	id1, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	if err := p.UnpinPage(id1, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	// A third page forces eviction of one of the two dirty frames.
	seedPage(t, p.io, 5, 0x44)
	if _, err := p.FetchPage(5); err != nil {
		t.Fatalf("fetch page 5: %v", err)
	}

	written := io.WrittenPages()
	if written[uint32(id0)] == 0 && written[uint32(id1)] == 0 {
		t.Fatal("eviction did not write back any dirty frame")
	}
}

func TestPool_PinnedFramesAreNotEvicted(t *testing.T) {
	p, _ := newTestPool(t, 2)

	id0, f0, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	// Leave id0 pinned; unpin the second page so it is the only candidate.
	id1, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	if err := p.UnpinPage(id1, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	seedPage(t, p.io, 8, 0x55)
	if _, err := p.FetchPage(8); err != nil {
		t.Fatalf("fetch page 8: %v", err)
	}

	// The pinned frame must still hold its original page.
	if f0.PageID() != id0 {
		t.Fatalf("pinned frame page id = %d, want %d", f0.PageID(), id0)
	}
	if f0.PinCount() != 1 {
		t.Fatalf("pinned frame pin count = %d, want 1", f0.PinCount())
	}
}

func TestPool_AllPinnedReturnsNoVictim(t *testing.T) {
	p, _ := newTestPool(t, 1)

	if _, _, err := p.NewPage(); err != nil {
		t.Fatalf("new page: %v", err)
	}
	// The only frame is pinned; fetching another page cannot evict it.
	seedPage(t, p.io, 4, 0x66)
	if _, err := p.FetchPage(4); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("fetch with all frames pinned: got %v, want ErrNoVictim", err)
	}
}

func TestPool_WALInvariantBlocksFlushUntilDurable(t *testing.T) {
	p, io := newTestPool(t, 2)
	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	f.SetLSN(10)

	var durable atomic.Uint64
	durable.Store(5)
	p.SetDurableLSNProvider(func() uint64 { return durable.Load() })

	if err := p.FlushPage(id); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("flush below durable LSN: got %v, want ErrWALNotDurable", err)
	}
	if !f.IsDirty() {
		t.Fatal("frame must stay dirty when flush is refused")
	}
	if got := io.writes.Load(); got != 0 {
		t.Fatalf("refused flush wrote %d times, want 0", got)
	}

	durable.Store(10)
	if err := p.FlushPage(id); err != nil {
		t.Fatalf("flush at durable LSN: %v", err)
	}
	if f.IsDirty() {
		t.Fatal("frame must be clean after a permitted flush")
	}
}

func TestPool_NewPoolRejectsNilIO(t *testing.T) {
	if _, err := NewPool(nil, 4); !errors.Is(err, ErrNilIO) {
		t.Fatalf("new pool with nil io: got %v, want ErrNilIO", err)
	}
}

func TestPool_Capacity(t *testing.T) {
	p, _ := newTestPool(t, 3)
	if got := p.Capacity(); got != 3 {
		t.Fatalf("capacity = %d, want 3", got)
	}
}

// TestPool_GrowsToMaxFrames covers a pool whose working set exceeds its initial
// capacity: with a growth cap set, acquireFrame allocates fresh frames instead
// of failing, and stops at the cap. Without a cap the pool stays fixed and
// reports the eviction failure, which the other tests cover.
func TestPool_GrowsToMaxFrames(t *testing.T) {
	p, _ := newTestPool(t, 2)
	// Every dirty frame is undurable, so no frame can be evicted.
	p.SetDurableLSNProvider(func() uint64 { return 0 })
	p.SetMaxFrames(4)

	fill := func() {
		t.Helper()
		id, f, err := p.NewPage()
		if err != nil {
			t.Fatalf("NewPage: %v", err)
		}
		f.SetLSN(1) // stamped, but beyond the durable LSN of 0
		if err := p.UnpinPage(id, true); err != nil {
			t.Fatalf("UnpinPage: %v", err)
		}
	}

	// Fill the initial capacity; the pool must not grow yet.
	fill()
	fill()
	if got := p.Capacity(); got != 2 {
		t.Fatalf("capacity after filling initial frames = %d, want 2", got)
	}

	// The next two allocations cannot evict and must grow the pool to the cap.
	fill()
	fill()
	if got := p.Capacity(); got != 4 {
		t.Fatalf("capacity after growth = %d, want 4", got)
	}

	// At the cap, a further allocation cannot evict and must fail with the
	// durability sentinel rather than growing past the maximum.
	if _, _, err := p.NewPage(); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("NewPage at growth cap = %v, want ErrWALNotDurable", err)
	}
	if got := p.Capacity(); got != 4 {
		t.Fatalf("capacity past the cap = %d, want 4", got)
	}
}

// TestPool_GrowthDisabledByDefault pins that a pool without a growth cap stays
// at its initial capacity and reports the eviction failure.
func TestPool_GrowthDisabledByDefault(t *testing.T) {
	p, _ := newTestPool(t, 1)
	p.SetDurableLSNProvider(func() uint64 { return 0 })

	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	f.SetLSN(1)
	if err := p.UnpinPage(id, true); err != nil {
		t.Fatalf("UnpinPage: %v", err)
	}

	if _, _, err := p.NewPage(); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("NewPage without growth = %v, want ErrWALNotDurable", err)
	}
	if got := p.Capacity(); got != 1 {
		t.Fatalf("capacity = %d, want 1", got)
	}
}

func TestPool_EvictionBlockedByWALInvariant(t *testing.T) {
	p, _ := newTestPool(t, 1)
	id0, f0, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	f0.SetLSN(10)
	if err := p.UnpinPage(id0, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	var durable atomic.Uint64
	durable.Store(5)
	p.SetDurableLSNProvider(func() uint64 { return durable.Load() })

	seedPage(t, p.io, 4, 0x88)
	if _, err := p.FetchPage(4); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("fetch forcing undurable eviction: got %v, want ErrWALNotDurable", err)
	}
	// The undurable frame must remain resident and dirty.
	if f0.PageID() != id0 || !f0.IsDirty() {
		t.Fatal("undurable frame was evicted or cleaned")
	}
}

// TestPool_EvictionSkipsUndurableDirtyFrame covers the pool-full case: when the
// clock hand reaches a dirty frame whose WAL record is not durable, the pool
// must pass over it and reuse a clean frame rather than fail the fetch. Without
// the skip, a pool that fills with committed-but-undurable pages (deferred
// durability between checkpoints) cannot serve a new page even though clean
// frames are available.
func TestPool_EvictionSkipsUndurableDirtyFrame(t *testing.T) {
	p, _ := newTestPool(t, 2)

	// Frame A: dirty and undurable (LSN 10 > durable 5).
	idA, fA, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page A: %v", err)
	}
	fA.SetLSN(10)
	if err := p.UnpinPage(idA, true); err != nil {
		t.Fatalf("unpin A: %v", err)
	}

	// Frame B: clean.
	seedPage(t, p.io, 4, 0x22)
	if _, err := p.FetchPage(4); err != nil {
		t.Fatalf("fetch B: %v", err)
	}
	if err := p.UnpinPage(4, false); err != nil {
		t.Fatalf("unpin B: %v", err)
	}

	p.SetDurableLSNProvider(func() uint64 { return 5 })

	// Fetching a third page must evict the clean frame B, leaving the
	// undurable dirty frame A resident.
	seedPage(t, p.io, 5, 0x33)
	if _, err := p.FetchPage(5); err != nil {
		t.Fatalf("fetch C: %v", err)
	}
	if err := p.UnpinPage(5, false); err != nil {
		t.Fatalf("unpin C: %v", err)
	}
	if fA.PageID() != idA || !fA.IsDirty() {
		t.Fatal("undurable dirty frame was evicted or cleaned")
	}
}

func TestPool_FlushAllPropagatesWALRefusal(t *testing.T) {
	p, _ := newTestPool(t, 2)
	_, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	f.SetLSN(10)
	p.SetDurableLSNProvider(func() uint64 { return 5 })

	if err := p.FlushAll(); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("flush all with undurable frame: got %v, want ErrWALNotDurable", err)
	}
}

func TestPool_DirtyPageIDsReportsOnlyDirtyFrames(t *testing.T) {
	p, _ := newTestPool(t, 4)

	// Page A: dirty. Page B: clean.
	idA, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page A: %v", err)
	}
	if err := p.UnpinPage(idA, true); err != nil {
		t.Fatalf("unpin A: %v", err)
	}
	seedPage(t, p.io, 4, 0x22)
	if _, err := p.FetchPage(4); err != nil {
		t.Fatalf("fetch B: %v", err)
	}
	if err := p.UnpinPage(4, false); err != nil {
		t.Fatalf("unpin B: %v", err)
	}

	ids := p.DirtyPageIDs()
	if len(ids) != 1 || ids[0] != idA {
		t.Fatalf("DirtyPageIDs = %v, want [%d]", ids, idA)
	}
}

func TestPool_MarkCleanClearsDirtyFlags(t *testing.T) {
	p, _ := newTestPool(t, 4)

	idA, fA, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page A: %v", err)
	}
	if err := p.UnpinPage(idA, true); err != nil {
		t.Fatalf("unpin A: %v", err)
	}

	// Marking an unknown ID clean is a no-op; the resident dirty frame stays
	// dirty.
	p.MarkClean([]page.ID{idA + 100})
	if !fA.IsDirty() {
		t.Fatal("MarkClean of an unknown id cleared a resident frame")
	}

	p.MarkClean([]page.ID{idA})
	if fA.IsDirty() {
		t.Fatal("MarkClean left the frame dirty")
	}
	if got := p.DirtyPageIDs(); len(got) != 0 {
		t.Fatalf("DirtyPageIDs after MarkClean = %v, want empty", got)
	}
}

func TestPool_DeletePageDropsResidentFrame(t *testing.T) {
	p, _ := newTestPool(t, 2)
	seedPage(t, p.io, 1, 0x77)

	if _, err := p.FetchPage(1); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := p.UnpinPage(1, false); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if got := p.ResidentCount(); got != 1 {
		t.Fatalf("resident count = %d, want 1", got)
	}

	if err := p.DeletePage(1); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := p.ResidentCount(); got != 0 {
		t.Fatalf("resident count after delete = %d, want 0", got)
	}
	if err := p.DeletePage(1); !errors.Is(err, ErrPageNotInPool) {
		t.Fatalf("delete unknown page: got %v, want ErrPageNotInPool", err)
	}
}

func TestPool_FlushAllWritesResidentDirtyFrames(t *testing.T) {
	p, io := newTestPool(t, 4)
	id0, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	id1, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}

	if err := p.FlushAll(); err != nil {
		t.Fatalf("flush all: %v", err)
	}
	written := io.WrittenPages()
	if written[uint32(id0)] == 0 || written[uint32(id1)] == 0 {
		t.Fatalf("flush all missed a dirty frame: %v", written)
	}
}

func TestPool_ConcurrentFetchUnpin(t *testing.T) {
	p, _ := newTestPool(t, 4)
	for id := range page.ID(4) {
		seedPage(t, p.io, id, byte(id+1))
	}

	const workers = 8
	const iters = 200

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := range iters {
				id := page.ID((seed + i) % 4)
				f, err := p.FetchPage(id)
				if err != nil {
					t.Errorf("fetch %d: %v", id, err)
					return
				}
				if f.PageID() != id {
					t.Errorf("frame page id = %d, want %d", f.PageID(), id)
					return
				}
				if err := p.UnpinPage(id, false); err != nil {
					t.Errorf("unpin %d: %v", id, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

type batchCountingIO struct {
	*storage.FileManager
	singleReads atomic.Int64
	batchReads  atomic.Int64
	corruptPage atomic.Int32 // -1 = disabled
}

func (b *batchCountingIO) ReadPage(id page.ID, buf []byte) error {
	b.singleReads.Add(1)
	err := b.FileManager.ReadPage(id, buf)
	if err == nil && b.corruptPage.Load() == int32(id) {
		buf[len(buf)-1] ^= 0xFF
	}
	return err
}

func (b *batchCountingIO) ReadPages(start page.ID, dst []byte) (int, error) {
	b.batchReads.Add(1)
	n, err := b.FileManager.ReadPages(start, dst)
	if target := b.corruptPage.Load(); target >= 0 {
		tID := page.ID(target)
		if tID >= start && tID < start+page.ID(n) {
			off := int(tID-start) * page.PageSize
			dst[off+page.PageSize-1] ^= 0xFF
		}
	}
	return n, err
}

func TestPool_FetchPageWithReadAhead(t *testing.T) {
	fm, err := storage.OpenFileManager(filepath.Join(t.TempDir(), "ra.db"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager: %v", err)
	}
	defer func() { _ = fm.Close() }()

	const totalPages = 10
	for pid := range page.ID(totalPages) {
		buf := make([]byte, page.PageSize)
		sp, werr := page.InitSlottedPage(buf, page.PageTypeHeap)
		if werr != nil {
			t.Fatalf("InitSlottedPage(%d): %v", pid, werr)
		}
		if _, ierr := sp.Insert([]byte{byte(pid + 1)}); ierr != nil {
			t.Fatalf("Insert(%d): %v", pid, ierr)
		}
		sp.StampChecksum()
		if werr := fm.WritePage(pid, buf); werr != nil {
			t.Fatalf("WritePage(%d): %v", pid, werr)
		}
	}

	bio := &batchCountingIO{FileManager: fm}
	bio.corruptPage.Store(-1)
	p, err := NewPool(bio, 16)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	// Enable SetMaxFrames above baseFrames to ensure speculative read-ahead does not grow the pool.
	p.SetMaxFrames(32)

	// Make page 2 resident & dirty beforehand so prefetch starting at 0 stops before 2.
	f2, err := p.FetchPage(2)
	if err != nil {
		t.Fatalf("FetchPage(2): %v", err)
	}
	if err := p.UnpinPage(2, true); err != nil {
		t.Fatalf("UnpinPage(2): %v", err)
	}
	_ = f2

	beforeBatch := bio.batchReads.Load()
	f0, err := p.FetchPageWithReadAhead(0, 8)
	if err != nil {
		t.Fatalf("FetchPageWithReadAhead(0): %v", err)
	}
	if f0.PageID() != 0 {
		t.Fatalf("page id = %d, want 0", f0.PageID())
	}
	if bio.batchReads.Load() != beforeBatch+1 {
		t.Fatalf("expected 1 ReadPages call, got %d", bio.batchReads.Load()-beforeBatch)
	}
	_ = p.UnpinPage(0, false)

	// Page 1 must already be resident from read-ahead (0 extra storage reads).
	beforeSingle := bio.singleReads.Load()
	beforeBatch = bio.batchReads.Load()
	if _, err := p.FetchPageWithReadAhead(1, 8); err != nil {
		t.Fatalf("FetchPageWithReadAhead(1): %v", err)
	}
	_ = p.UnpinPage(1, false)
	if bio.singleReads.Load() != beforeSingle || bio.batchReads.Load() != beforeBatch {
		t.Fatalf("expected cache hit for prefetched page 1")
	}
	if p.PeakCapacity() != 16 {
		t.Fatalf("pool unexpectedly grew to %d frames", p.PeakCapacity())
	}

	// Corrupt speculative lookahead page 4 while fetching primary page 3: primary succeeds, page 4 is not cached.
	bio.corruptPage.Store(4)
	if _, err := p.FetchPageWithReadAhead(3, 8); err != nil {
		t.Fatalf("FetchPageWithReadAhead(3) failed due to lookahead checksum error: %v", err)
	}
	_ = p.UnpinPage(3, false)
	if _, err := p.PinCount(4); !errors.Is(err, ErrPageNotInPool) {
		t.Fatalf("corrupted speculative page 4 should not be cached, got err=%v", err)
	}
	if _, err := p.FetchPage(4); err == nil {
		_ = p.UnpinPage(4, false)
		t.Fatalf("expected direct FetchPage(4) to surface checksum failure")
	}

	// EOF clamp & concurrent workers under -race.
	bio.corruptPage.Store(-1)
	if _, err := p.FetchPageWithReadAhead(8, 8); err != nil {
		t.Fatalf("FetchPageWithReadAhead(8) past EOF: %v", err)
	}
	_ = p.UnpinPage(8, false)

	var wg sync.WaitGroup
	for w := range 6 {
		wg.Add(1)
		go func(off int) {
			defer wg.Done()
			for i := range 50 {
				id := page.ID((off + i) % totalPages)
				fr, ferr := p.FetchPageWithReadAhead(id, 4)
				if ferr != nil {
					t.Errorf("concurrent fetch %d: %v", id, ferr)
					return
				}
				if fr.PageID() != id {
					t.Errorf("concurrent pageID=%d want %d", fr.PageID(), id)
					return
				}
				if uerr := p.UnpinPage(id, false); uerr != nil {
					t.Errorf("concurrent unpin %d: %v", id, uerr)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}
