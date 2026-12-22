package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
)

// Compile-time check of exported contracts and sentinel errors.
var (
	_ PageReader     = PageReader(nil)
	_ PageReadWriter = PageReadWriter(nil)
)

var (
	_ = Options{}
	_ = Stats{}
	_ = DurabilityMode(0)
	_ = DefaultCacheSizeBytes
	_ = MinCacheFrames
	_ = []error{
		ErrClosed,
		ErrReadOnly,
		ErrPagerBroken,
		ErrCorruptWAL,
		ErrWALMismatch,
		ErrDatabaseFull,
		ErrCounterExhausted,
		ErrBufferPoolExhausted,
		ErrInvalidPageID,
		ErrPinnedPages,
		ErrTxClosed,
		ErrTxActive,
		ErrNoSuchSavepoint,
		ErrDoubleFree,
		ErrCorruptFreeList,
		ErrWALSizeLimitExceeded,
	}
)

type memPageBackend struct {
	mu           sync.Mutex
	usableSize   int
	diskPages    map[page.ID]page.Buffer
	walFrames    map[int64]page.Buffer
	nextWALOff   int64
	nextLSN      uint64
	loadErr      error
	walLoadErr   error
	spillErr     error
	loadCount    atomic.Int64
	spillCount   atomic.Int64
	walLoadCount atomic.Int64
	onLoadHook   func(id page.ID)
}

func newMemPageBackend(usableSize, numDiskPages int) *memPageBackend {
	b := &memPageBackend{
		usableSize: usableSize,
		diskPages:  make(map[page.ID]page.Buffer, numDiskPages),
		walFrames:  make(map[int64]page.Buffer),
		nextWALOff: WALHeaderSize,
		nextLSN:    1,
	}
	for id := page.ID(1); int(id) < numDiskPages; id++ {
		var buf page.Buffer
		_ = page.InitEnvelope(&buf, usableSize, page.KindTableLeaf, 0)
		binary.LittleEndian.PutUint32(buf[page.EnvelopeSize:page.EnvelopeSize+4], uint32(id))
		b.diskPages[id] = buf
	}
	return b
}

func (b *memPageBackend) loadPage(
	ctx context.Context,
	id page.ID,
	inWAL bool,
	walLSN uint64,
	walOffset int64,
	dst *page.Buffer,
) (uint64, error) {
	b.loadCount.Add(1)
	if b.onLoadHook != nil {
		b.onLoadHook(id)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loadErr != nil {
		return 0, b.loadErr
	}
	if inWAL {
		buf, ok := b.walFrames[walOffset]
		if !ok {
			return 0, ErrCorruptWAL
		}
		*dst = buf
		return walLSN, nil
	}
	buf, ok := b.diskPages[id]
	if !ok {
		return 0, ErrInvalidPageID
	}
	*dst = buf
	return binary.LittleEndian.Uint64(buf[8:16]), nil
}

func (b *memPageBackend) walLoad(ctx context.Context, id page.ID, lsn uint64, walOffset int64, dst *page.Buffer) error {
	b.walLoadCount.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.walLoadErr != nil {
		return b.walLoadErr
	}
	buf, ok := b.walFrames[walOffset]
	if !ok {
		return ErrCorruptWAL
	}
	*dst = buf
	return nil
}

func (b *memPageBackend) makeSpillFn(txSlotsPtr *map[page.ID][]WALPageVersion) spillFn {
	return func(ctx context.Context, txID uint64, id page.ID, buf *page.Buffer) (uint64, error) {
		b.spillCount.Add(1)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.spillErr != nil {
			return 0, b.spillErr
		}
		lsn := b.nextLSN
		b.nextLSN++
		off := b.nextWALOff
		b.nextWALOff += WALFrameHeaderSize + page.PageSize

		stamped := *buf
		binary.LittleEndian.PutUint64(stamped[8:16], lsn)
		*buf = stamped
		b.walFrames[off] = stamped
		if txSlotsPtr != nil && *txSlotsPtr != nil {
			(*txSlotsPtr)[id] = append((*txSlotsPtr)[id], WALPageVersion{PageID: id, LSN: lsn, WALOffset: off})
		}
		return lsn, nil
	}
}

func makeSpillLookup(txSlots map[page.ID][]WALPageVersion) txSpillLookupFn {
	return func(id page.ID) (uint64, int64, bool) {
		recs := txSlots[id]
		if len(recs) == 0 {
			return 0, 0, false
		}
		top := recs[len(recs)-1]
		return top.LSN, top.WALOffset, true
	}
}

func TestPoolSizingAndValidationGuards(t *testing.T) {
	if _, err := newBufferPool(0, 7000, nil, nil, nil); !errors.Is(err, page.ErrInvalidReserve) {
		t.Fatalf("invalid usableSize err = %v, want ErrInvalidReserve", err)
	}

	defPool, err := newBufferPool(0, page.PageSize, nil, nil, nil)
	if err != nil {
		t.Fatalf("default newBufferPool failed: %v", err)
	}
	if len(defPool.slots) != 4096 || defPool.maxDirtyFrames != 3072 {
		t.Fatalf("default slots/maxDirty = %d/%d, want 4096/3072", len(defPool.slots), defPool.maxDirtyFrames)
	}

	clampedPool, err := newBufferPool(4*page.PageSize, page.PageSize, nil, nil, nil)
	if err != nil {
		t.Fatalf("clamped newBufferPool failed: %v", err)
	}
	if len(clampedPool.slots) != MinCacheFrames || clampedPool.maxDirtyFrames != 12 {
		t.Fatalf(
			"clamped slots/maxDirty = %d/%d, want %d/12",
			len(clampedPool.slots), clampedPool.maxDirtyFrames, MinCacheFrames,
		)
	}

	// Page 0, out-of-range PageID, canceled ctx, AllocPage invalid kind / full DB.
	be := newMemPageBackend(page.PageSize, 10)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 10})
	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(nil),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}
	var pins pinTable
	pins.init(pool)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pool.readPage(canceledCtx, &stateMu, walIdx, 0, 10, &pins, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled readPage err = %v, want context.Canceled", err)
	}

	ctx := context.Background()
	for _, badID := range []page.ID{page.SuperblockPageID, 10, 999} {
		if _, err := pool.readPage(ctx, &stateMu, walIdx, 0, 10, &pins, badID); !errors.Is(err, ErrInvalidPageID) {
			t.Fatalf("readPage(%d) err = %v, want ErrInvalidPageID", badID, err)
		}
		if _, err := pool.writerReadPageTracked(
			ctx,
			&stateMu,
			walIdx,
			1,
			0,
			10,
			&pins,
			nil,
			pool.walLoad,
			badID,
		); !errors.Is(
			err,
			ErrInvalidPageID,
		) {
			t.Fatalf("writerReadPageTracked(%d) err = %v, want ErrInvalidPageID", badID, err)
		}
		if _, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			1,
			0,
			10,
			&pins,
			nil,
			pool.walLoad,
			nil,
			nil,
			badID,
		); !errors.Is(
			err,
			ErrInvalidPageID,
		) {
			t.Fatalf("writerWritePageTracked(%d) err = %v, want ErrInvalidPageID", badID, err)
		}
	}

	totalPages := uint32(10)
	if _, err := pool.writerAllocPageTracked(ctx, 1, &totalPages, &pins, nil, page.KindInvalid); !errors.Is(
		err,
		page.ErrInvalidPageKind,
	) {
		t.Fatalf("writerAllocPageTracked(KindInvalid) err = %v, want ErrInvalidPageKind", err)
	}
	fullPages := page.MaxTotalPages
	if _, err := pool.writerAllocPageTracked(
		ctx,
		1,
		&fullPages,
		&pins,
		nil,
		page.KindTableLeaf,
	); !errors.Is(
		err,
		ErrDatabaseFull,
	) {
		t.Fatalf("writerAllocPageTracked(MaxTotalPages) err = %v, want ErrDatabaseFull", err)
	}
}

func TestPoolMaxDirtyReserveUnderReadTxPressure(t *testing.T) {
	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 64)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 64})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	var wPins, rPins pinTable
	wPins.init(pool)
	rPins.init(pool)

	// Writer dirties 16 distinct pages (exceeding maxDirtyFrames=12) while releasing each pin.
	for id := page.ID(1); id <= 16; id++ {
		w, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			1,
			0,
			64,
			&wPins,
			makeSpillLookup(txSlots),
			pool.walLoad,
			nil,
			nil,
			id,
		)
		if err != nil {
			t.Fatalf("writerWritePageTracked(%d) failed: %v", id, err)
		}
		w.Payload()[0] = byte(id)
		w.Release()
	}

	if pool.dirtyCount() > pool.maxDirtyFrames {
		t.Fatalf("dirtyUnflushedCount = %d > maxDirtyFrames = %d", pool.dirtyCount(), pool.maxDirtyFrames)
	}
	if be.spillCount.Load() < 4 {
		t.Fatalf("spillCount = %d, expected >= 4 pre-drains", be.spillCount.Load())
	}

	// Concurrent ReadTx cycles through 30 cold pages; at least 4 clean slots must remain evictable.
	for id := page.ID(20); id < 50; id++ {
		v, err := pool.readPage(ctx, &stateMu, walIdx, 0, 64, &rPins, id)
		if err != nil {
			t.Fatalf("readPage(%d) failed under dirty reserve: %v", id, err)
		}
		if got := binary.LittleEndian.Uint32(v.Payload()[:4]); got != uint32(id) {
			v.Release()
			t.Fatalf("page %d payload marker = %d, want %d", id, got, id)
		}
		v.Release()
	}

	// If all maxDirtyFrames dirty frames are pinned simultaneously, writing a 13th new page returns ErrBufferPoolExhausted.
	pool.discardDirtySlots(1)
	clear(txSlots)
	var pinnedW []WritablePage
	for id := page.ID(1); id <= page.ID(pool.maxDirtyFrames); id++ {
		w, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			2,
			0,
			64,
			&wPins,
			makeSpillLookup(txSlots),
			pool.walLoad,
			nil,
			nil,
			id,
		)
		if err != nil {
			t.Fatalf("writerWritePageTracked(%d) failed: %v", id, err)
		}
		pinnedW = append(pinnedW, w)
	}
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		13,
	); !errors.Is(
		err,
		ErrBufferPoolExhausted,
	) {
		t.Fatalf("13th dirty page with all 12 dirty frames pinned err = %v, want ErrBufferPoolExhausted", err)
	}
	totalPages := uint32(64)
	if _, err := pool.writerAllocPageTracked(ctx, 2, &totalPages, &wPins, nil, page.KindTableLeaf); !errors.Is(
		err,
		ErrBufferPoolExhausted,
	) {
		t.Fatalf("AllocPage with all 12 dirty frames pinned err = %v, want ErrBufferPoolExhausted", err)
	}
	if totalPages != 64 {
		t.Fatalf("totalPages = %d after failed AllocPage, want 64", totalPages)
	}

	// Unpinning one dirty frame lets spillFn run; inject spillErr and check pin/dirty non-leak.
	pinnedW[0].Release()
	be.mu.Lock()
	be.spillErr = errors.New("injected wal write error")
	be.mu.Unlock()
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		13,
	); err == nil {
		t.Fatalf("expected spill error, got nil")
	}
	for i := 1; i < len(pinnedW); i++ {
		pinnedW[i].Release()
	}
	pool.discardDirtySlots(2)
	if pool.dirtyCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("after cleanup: dirty=%d pinnedFrames=%d, want 0/0", pool.dirtyCount(), pool.pinnedFrames.Load())
	}
}

func TestPoolWriteTxDirtySpillVictimFallbackAndExhaustion(t *testing.T) {
	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 64)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 64})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	var wPins, rPins pinTable
	wPins.init(pool)
	rPins.init(pool)

	// Reader pins 14 clean frames (pages 1..14).
	var readerViews []PageView
	for id := page.ID(1); id <= 14; id++ {
		v, err := pool.readPage(ctx, &stateMu, walIdx, 0, 64, &rPins, id)
		if err != nil {
			t.Fatalf("readPage(%d) failed: %v", id, err)
		}
		readerViews = append(readerViews, v)
	}

	// Writer dirties 2 pages (15 and 16), leaving dirtyUnflushedCount = 2 (< maxDirtyFrames = 12) and releases them.
	for _, id := range []page.ID{15, 16} {
		w, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			1,
			0,
			64,
			&wPins,
			makeSpillLookup(txSlots),
			pool.walLoad,
			nil,
			nil,
			id,
		)
		if err != nil {
			t.Fatalf("writerWritePageTracked(%d) failed: %v", id, err)
		}
		w.Payload()[10] = 0xAA
		w.Release()
	}

	// Now ALL 14 clean slots are pinned by readers and 2 unpinned dirty slots belong to tx 1.
	// Writer needs a cold page (17) via writerReadPage: must fall back to spilling one dirty slot, not fail.
	spillsBefore := be.spillCount.Load()
	v17, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		17,
	)
	if err != nil {
		t.Fatalf("writerReadPageTracked(17) with dirty-spill fallback failed: %v", err)
	}
	if be.spillCount.Load() <= spillsBefore {
		t.Fatalf("expected dirty-spill victim fallback to spill a dirty frame")
	}
	v17.Release()

	// Writer also reloads evicted spilled page (via Tier 2 walLoadFn) when readers still pin 14 clean frames.
	// Dirty another page (18) so all remaining 2 slots are dirty, then pin 1 clean + keep 1 dirty unpinned,
	// or simply write page 15 or 16 whichever was evicted.
	for _, id := range []page.ID{15, 16} {
		w, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			1,
			0,
			64,
			&wPins,
			makeSpillLookup(txSlots),
			pool.walLoad,
			nil,
			nil,
			id,
		)
		if err != nil {
			t.Fatalf("writerWritePageTracked(%d) after spill fallback failed: %v", id, err)
		}
		if w.Payload()[10] != 0xAA {
			t.Fatalf("page %d lost dirty payload across spill/reload: got 0x%x, want 0xAA", id, w.Payload()[10])
		}
		w.Release()
	}

	// Now pin the remaining 2 slots by writer as well -> all 16 slots have pinCount > 0 -> ErrBufferPoolExhausted.
	w15, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		15,
	)
	if err != nil {
		t.Fatalf("pin 15 failed: %v", err)
	}
	w16, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		16,
	)
	if err != nil {
		t.Fatalf("pin 16 failed: %v", err)
	}
	if _, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		19,
	); !errors.Is(
		err,
		ErrBufferPoolExhausted,
	) {
		t.Fatalf("writerReadPage when all 16 frames pinned err = %v, want ErrBufferPoolExhausted", err)
	}

	w15.Release()
	w16.Release()
	for _, v := range readerViews {
		v.Release()
	}
	pool.discardDirtySlots(1)
	if pool.dirtyCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("pin/dirty leak: dirty=%d pinned=%d", pool.dirtyCount(), pool.pinnedFrames.Load())
	}
}

func TestPoolCOWShadowingPinConflictsAndNeedsWALFlush(t *testing.T) {
	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 32)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	var rPins, wPins pinTable
	rPins.init(pool)
	wPins.init(pool)

	// Reader pins page 1 clean.
	rv, err := pool.readPage(ctx, &stateMu, walIdx, 0, 32, &rPins, 1)
	if err != nil {
		t.Fatalf("readPage(1) failed: %v", err)
	}
	if rv.Payload()[20] != 0 {
		t.Fatalf("unexpected initial byte")
	}

	// Writer calls writerWritePageTracked(1) while clean slot has pinCount > 0 -> must COW copy & detach reader slot.
	wv, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) COW failed: %v", err)
	}
	wv.Payload()[20] = 0x55
	if rv.Payload()[20] != 0 {
		t.Fatalf("COW failure: reader view saw writer mutation 0x%x", rv.Payload()[20])
	}

	// Conflicting pin checks on WriteTx:
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	); !errors.Is(
		err,
		ErrPinnedPages,
	) {
		t.Fatalf("duplicate writerWritePageTracked(1) err = %v, want ErrPinnedPages", err)
	}
	if _, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		1,
	); !errors.Is(
		err,
		ErrPinnedPages,
	) {
		t.Fatalf("writerReadPageTracked(1) under WritablePage err = %v, want ErrPinnedPages", err)
	}

	wv.Release()
	rv.Release()

	// Multiple writerReadPage pins on same page succeed, then writerWritePage rejects until both release.
	wr1, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		2,
	)
	if err != nil {
		t.Fatalf("writerReadPageTracked(2) #1 failed: %v", err)
	}
	wr2, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		2,
	)
	if err != nil {
		t.Fatalf("writerReadPageTracked(2) #2 failed: %v", err)
	}
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		2,
	); !errors.Is(
		err,
		ErrPinnedPages,
	) {
		t.Fatalf("writerWritePageTracked(2) under PageView err = %v, want ErrPinnedPages", err)
	}
	// Verify writerReadPage on clean page 2 did NOT mark it needsWALFlush.
	if pool.dirtyCount() != 1 { // only page 1 is dirty
		t.Fatalf("dirtyCount = %d, want 1 (writerReadPage must not mark clean page dirty)", pool.dirtyCount())
	}
	wr1.Release()
	wr2.Release()

	// Flush all dirty (page 1), then verify writerReadPage keeps needsWALFlush=false while writerWritePage sets it true.
	if err := pool.flushAllDirty(ctx, 1); err != nil {
		t.Fatalf("flushAllDirty failed: %v", err)
	}
	if pool.dirtyCount() != 0 {
		t.Fatalf("dirtyCount after flushAllDirty = %d, want 0", pool.dirtyCount())
	}
	wr3, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		1,
	)
	if err != nil {
		t.Fatalf("writerReadPageTracked(1) after flush failed: %v", err)
	}
	if pool.dirtyCount() != 0 {
		t.Fatalf("writerReadPageTracked(1) turned dirtyCount to %d, want 0", pool.dirtyCount())
	}
	wr3.Release()

	wv2, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) after flush failed: %v", err)
	}
	if pool.dirtyCount() != 1 {
		t.Fatalf("writerWritePageTracked(1) dirtyCount = %d, want 1", pool.dirtyCount())
	}
	wv2.Release()
	pool.discardDirtySlots(1)
}

func TestPoolCommitSlotsInvalidatesStaleCleanAndDiscardDirtySlots(t *testing.T) {
	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 64)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 64})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	var wPins, rPins pinTable
	wPins.init(pool)
	rPins.init(pool)

	// Writer dirties page 1 (marker 0xCC) and flushes it to WAL (so page 1 can be evicted).
	w1, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) failed: %v", err)
	}
	w1.Payload()[30] = 0xCC
	w1.Release()
	if err := pool.flushAllDirty(ctx, 1); err != nil {
		t.Fatalf("flushAllDirty failed: %v", err)
	}

	// Concurrent ReadTx loads enough cold pages (2..30) to evict page 1's flushed dirty slot,
	// and then reloads old committed page 1 into pageMap[1] as a stale clean slot.
	for id := page.ID(2); id <= 30; id++ {
		rv, err := pool.readPage(ctx, &stateMu, walIdx, 0, 64, &rPins, id)
		if err != nil {
			t.Fatalf("readPage(%d) failed: %v", id, err)
		}
		rv.Release()
	}
	staleView, err := pool.readPage(ctx, &stateMu, walIdx, 0, 64, &rPins, 1)
	if err != nil {
		t.Fatalf("readPage(1) stale load failed: %v", err)
	}
	if staleView.Payload()[30] != 0 {
		t.Fatalf("stale reader saw uncommitted 0x%x", staleView.Payload()[30])
	}
	staleView.Release()

	// Now commit tx 1: commitSlots MUST delete stale clean pageMap[1] and mark it detached.
	top1 := txSlots[1][len(txSlots[1])-1]
	commitMeta := page.SuperblockMeta{MetaSeq: 1, CheckpointLSN: 0, WALGeneration: 1, TotalPages: 64}
	stateMu.Lock()
	if err := walIdx.AppendCommittedTx(top1.LSN+1, commitMeta, []WALPageVersion{top1}); err != nil {
		t.Fatalf("AppendCommittedTx failed: %v", err)
	}
	pool.commitSlots(1, map[page.ID]uint64{1: top1.LSN})
	stateMu.Unlock()

	// New ReadTx at latest snapshot MUST NOT hit the stale clean slot; must read committed 0xCC.
	freshView, err := pool.readPage(ctx, &stateMu, walIdx, top1.LSN+1, 64, &rPins, 1)
	if err != nil {
		t.Fatalf("post-commit readPage(1) failed: %v", err)
	}
	if freshView.Payload()[30] != 0xCC {
		t.Fatalf("post-commit reader got stale byte 0x%x, want 0xCC", freshView.Payload()[30])
	}
	freshView.Release()

	// Test discardDirtySlots rollback non-leak of dirtyUnflushedCount.
	clear(txSlots)
	w2, _ := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		top1.LSN+1,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		2,
	)
	w2.Release()
	if err := pool.flushAllDirty(ctx, 2); err != nil {
		t.Fatalf("flushAllDirty(2) failed: %v", err)
	}
	w3, _ := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		top1.LSN+1,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		3,
	)
	w3.Release()
	w4, _ := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		top1.LSN+1,
		64,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		4,
	)
	w4.Release()
	if pool.dirtyCount() != 2 {
		t.Fatalf("dirtyCount = %d, want 2", pool.dirtyCount())
	}

	pool.discardDirtySlots(2)
	if pool.dirtyCount() != 0 {
		t.Fatalf("after discardDirtySlots dirtyCount = %d, want 0", pool.dirtyCount())
	}
	pool.mu.Lock()
	_, has2 := pool.pageMap[2]
	_, has3 := pool.pageMap[3]
	_, has4 := pool.pageMap[4]
	pool.mu.Unlock()
	if has2 || has3 || has4 {
		t.Fatalf("pageMap still has discarded pages: has2=%v has3=%v has4=%v", has2, has3, has4)
	}
}

func TestPoolLoadingCompletionDetachesStaleLoadAndConcurrentRace(t *testing.T) {
	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 32)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	// Inject a synchronization hook on loadPage(1) so a cold ReadTx pauses mid-load while WriteTx dirties & commits page 1.
	enteredLoad := make(chan struct{})
	releaseLoad := make(chan struct{})
	var hooked atomic.Bool
	be.onLoadHook = func(id page.ID) {
		if id == 1 && hooked.CompareAndSwap(false, true) {
			close(enteredLoad)
			<-releaseLoad
		}
	}

	var readerErr error
	var readerDone sync.WaitGroup
	readerDone.Go(func() {
		var rPins pinTable
		rPins.init(pool)
		v, err := pool.readPage(ctx, &stateMu, walIdx, 0, 32, &rPins, 1)
		if err != nil {
			readerErr = err
			return
		}
		if v.Payload()[40] != 0 {
			readerErr = errors.New("stale reader saw mutated payload")
		}
		v.Release()
	})

	<-enteredLoad

	var wPins pinTable
	wPins.init(pool)
	w, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) failed: %v", err)
	}
	w.Payload()[40] = 0x77
	w.Release()
	if err := pool.flushAllDirty(ctx, 1); err != nil {
		t.Fatalf("flushAllDirty failed: %v", err)
	}
	top := txSlots[1][0]
	stateMu.Lock()
	_ = walIdx.AppendCommittedTx(
		top.LSN+1,
		page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32},
		[]WALPageVersion{top},
	)
	pool.commitSlots(1, map[page.ID]uint64{1: top.LSN})
	stateMu.Unlock()

	close(releaseLoad)
	readerDone.Wait()
	if readerErr != nil {
		t.Fatalf("concurrent reader failed: %v", readerErr)
	}

	// A new reader at latest snapshot must see 0x77 (the paused old load must NOT have overwritten pageMap[1]).
	var rPins pinTable
	rPins.init(pool)
	vNew, err := pool.readPage(ctx, &stateMu, walIdx, top.LSN+1, 32, &rPins, 1)
	if err != nil {
		t.Fatalf("readPage(1) new snapshot failed: %v", err)
	}
	if vNew.Payload()[40] != 0x77 {
		t.Fatalf("stale load overwrote pageMap[1]: got 0x%x, want 0x77", vNew.Payload()[40])
	}
	vNew.Release()
	be.onLoadHook = nil

	// Multi-goroutine SWMR stress under -race on a 16-frame pool.
	const totalStartPages = 32
	var totalPages uint32 = totalStartPages
	var wg sync.WaitGroup
	stopReaders := atomic.Bool{}

	defer func() {
		stopReaders.Store(true)
		wg.Wait()
	}()

	for r := range 8 {
		rid := r
		wg.Go(func() {
			var rp pinTable
			rp.init(pool)
			for iter := 0; !stopReaders.Load() && iter < 200; iter++ {
				stateMu.RLock()
				snapLSN, snapMeta := walIdx.LatestSnapshot()
				stateMu.RUnlock()
				pid := page.ID((iter+rid)%int(snapMeta.TotalPages-1) + 1)
				v, err := pool.readPage(ctx, &stateMu, walIdx, snapLSN, snapMeta.TotalPages, &rp, pid)
				if err != nil {
					if errors.Is(err, ErrBufferPoolExhausted) {
						continue
					}
					t.Errorf("reader %d readPage(%d) failed: %v", rid, pid, err)
					return
				}
				_ = v.Payload()[0]
				v.Release()
			}
		})
	}

	for txID := uint64(2); txID <= 25; txID++ {
		txs := make(map[page.ID][]WALPageVersion)
		be.mu.Lock()
		txSlots = txs
		be.mu.Unlock()
		stateMu.RLock()
		baseSnap, baseMeta := walIdx.LatestSnapshot()
		stateMu.RUnlock()
		totalPages = baseMeta.TotalPages
		lookup := makeSpillLookup(txs)

		for mut := range 18 {
			pid := page.ID(((int(txID)*7 + mut) % int(totalPages-1)) + 1)
			w, err := pool.writerWritePageTracked(
				ctx,
				&stateMu,
				walIdx,
				txID,
				baseSnap,
				totalPages,
				&wPins,
				lookup,
				pool.walLoad,
				nil,
				nil,
				pid,
			)
			if err != nil {
				t.Fatalf("tx %d writePage(%d) failed: %v", txID, pid, err)
			}
			binary.LittleEndian.PutUint64(w.Payload()[8:16], txID)
			w.Release()
		}
		if txID%5 == 0 {
			w, err := pool.writerAllocPageTracked(ctx, txID, &totalPages, &wPins, nil, page.KindTableLeaf)
			if err != nil {
				t.Fatalf("tx %d allocPage failed: %v", txID, err)
			}
			w.Release()
		}
		if txID%7 == 0 {
			pool.discardDirtySlots(txID)
			continue
		}
		if err := pool.flushAllDirty(ctx, txID); err != nil {
			t.Fatalf("tx %d flushAllDirty failed: %v", txID, err)
		}
		var versions []WALPageVersion
		committed := make(map[page.ID]uint64, len(txs))
		var maxLSN uint64
		for pid, recs := range txs {
			topRec := recs[len(recs)-1]
			versions = append(versions, topRec)
			committed[pid] = topRec.LSN
			if topRec.LSN > maxLSN {
				maxLSN = topRec.LSN
			}
		}
		commitLSN := maxLSN + 1
		if commitLSN <= baseSnap {
			commitLSN = baseSnap + 1
		}
		be.mu.Lock()
		if be.nextLSN <= commitLSN {
			be.nextLSN = commitLSN + 1
		}
		be.mu.Unlock()
		postMeta := baseMeta
		postMeta.TotalPages = totalPages
		stateMu.Lock()
		if err := walIdx.AppendCommittedTx(commitLSN, postMeta, versions); err != nil {
			stateMu.Unlock()
			t.Fatalf("tx %d AppendCommittedTx failed: %v", txID, err)
		}
		pool.commitSlots(txID, committed)
		stateMu.Unlock()
	}

	stopReaders.Store(true)
	wg.Wait()

	if pool.dirtyCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf(
			"after SWMR race test: dirty=%d pinnedFrames=%d, want 0/0",
			pool.dirtyCount(),
			pool.pinnedFrames.Load(),
		)
	}
}

func TestPoolMVCCVersionMatchingAndErrorCleanup(t *testing.T) {
	if !DurabilityProcessCrash.Valid() || !DurabilityPowerLoss.Valid() || DurabilityMode(99).Valid() {
		t.Fatalf("DurabilityMode.Valid() check failed")
	}

	ctx := context.Background()
	be := newMemPageBackend(page.PageSize, 32)
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32})
	txSlots := make(map[page.ID][]WALPageVersion)

	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		be.loadPage,
		be.walLoad,
		be.makeSpillFn(&txSlots),
	)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	var rPins, wPins pinTable
	rPins.init(pool)
	wPins.init(pool)

	// Write & commit page 1 at LSN 1 (commit 2), then write & commit page 1 again at LSN 3 (commit 4).
	w, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) #1 failed: %v", err)
	}
	w.Payload()[0] = 0x11
	w.Release()
	if err := pool.flushAllDirty(ctx, 1); err != nil {
		t.Fatalf("flushAllDirty(1) failed: %v", err)
	}
	v1 := txSlots[1][0]
	stateMu.Lock()
	_ = walIdx.AppendCommittedTx(
		v1.LSN+1,
		page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32},
		[]WALPageVersion{v1},
	)
	pool.commitSlots(1, map[page.ID]uint64{1: v1.LSN})
	stateMu.Unlock()

	clear(txSlots)
	w, err = pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		v1.LSN+1,
		32,
		&wPins,
		makeSpillLookup(txSlots),
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(1) #2 failed: %v", err)
	}
	w.Payload()[0] = 0x22
	w.Release()
	if err := pool.flushAllDirty(ctx, 2); err != nil {
		t.Fatalf("flushAllDirty(2) failed: %v", err)
	}
	v2 := txSlots[1][0]
	stateMu.Lock()
	_ = walIdx.AppendCommittedTx(
		v2.LSN+1,
		page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 32},
		[]WALPageVersion{v2},
	)
	pool.commitSlots(2, map[page.ID]uint64{1: v2.LSN})
	stateMu.Unlock()

	// Latest snapshot hits pageMap[1] (versionLSN == v2.LSN).
	hitsBefore := pool.totalHits()
	latestView, err := pool.readPage(ctx, &stateMu, walIdx, v2.LSN+1, 32, &rPins, 1)
	if err != nil {
		t.Fatalf("latest readPage(1) failed: %v", err)
	}
	if pool.totalHits() != hitsBefore+1 || latestView.Payload()[0] != 0x22 {
		t.Fatalf(
			"expected cache hit with 0x22, got hits=%d byte=0x%x",
			pool.totalHits()-hitsBefore,
			latestView.Payload()[0],
		)
	}
	latestView.Release()

	// Older snapshot (v1.LSN+1) misses pageMap[1] (versionLSN != v1.LSN), loads v1 from WAL, and detaches it.
	oldView, err := pool.readPage(ctx, &stateMu, walIdx, v1.LSN+1, 32, &rPins, 1)
	if err != nil {
		t.Fatalf("old WAL snapshot readPage(1) failed: %v", err)
	}
	if oldView.Payload()[0] != 0x11 {
		t.Fatalf("old snapshot got 0x%x, want 0x11", oldView.Payload()[0])
	}
	oldView.Release()

	// Pre-WAL snapshot (0 <= baseCheckpointLSN) misses pageMap[1] (versionLSN > 0) and loads disk page.
	baseView, err := pool.readPage(ctx, &stateMu, walIdx, 0, 32, &rPins, 1)
	if err != nil {
		t.Fatalf("base snapshot readPage(1) failed: %v", err)
	}
	if baseView.Payload()[0] != 0x01 {
		t.Fatalf("base snapshot got 0x%x, want 0x01", baseView.Payload()[0])
	}
	baseView.Release()

	// Error paths: loadPage failure, walLoad failure, flushAllDirty with pinned dirty page, ReadTx exhaustion.
	be.mu.Lock()
	be.loadErr = errors.New("injected load error")
	be.mu.Unlock()
	if _, err := pool.readPage(ctx, &stateMu, walIdx, 0, 32, &rPins, 9); err == nil {
		t.Fatalf("expected readPage load error")
	}
	if _, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		3,
		v2.LSN+1,
		32,
		&wPins,
		nil,
		pool.walLoad,
		9,
	); err == nil {
		t.Fatalf("expected writerReadPage load error")
	}
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		3,
		v2.LSN+1,
		32,
		&wPins,
		nil,
		pool.walLoad,
		nil,
		nil,
		9,
	); err == nil {
		t.Fatalf("expected writerWritePage load error")
	}
	be.mu.Lock()
	be.loadErr = nil
	be.mu.Unlock()

	// writerReadPage & writerWritePage Tier 2 walLoad error cleanup.
	be.mu.Lock()
	be.walLoadErr = errors.New("injected walLoad error")
	be.mu.Unlock()
	fakeSpill := func(id page.ID) (uint64, int64, bool) {
		if id == 10 {
			return 99, 999999, true
		}
		return 0, 0, false
	}
	if _, err := pool.writerReadPageTracked(
		ctx,
		&stateMu,
		walIdx,
		3,
		v2.LSN+1,
		32,
		&wPins,
		fakeSpill,
		pool.walLoad,
		10,
	); err == nil {
		t.Fatalf("expected writerReadPage walLoad error")
	}
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		3,
		v2.LSN+1,
		32,
		&wPins,
		fakeSpill,
		pool.walLoad,
		nil,
		nil,
		10,
	); err == nil {
		t.Fatalf("expected writerWritePage walLoad error")
	}
	be.mu.Lock()
	be.walLoadErr = nil
	be.mu.Unlock()

	// flushAllDirty returns ErrPinnedPages when dirty page is pinned; ReadTx returns ErrBufferPoolExhausted when all clean pinned.
	pinnedDirty, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		3,
		v2.LSN+1,
		32,
		&wPins,
		nil,
		pool.walLoad,
		nil,
		nil,
		11,
	)
	if err != nil {
		t.Fatalf("writerWritePageTracked(11) failed: %v", err)
	}
	if err := pool.flushAllDirty(ctx, 3); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("flushAllDirty with pinned dirty page err = %v, want ErrPinnedPages", err)
	}
	pinnedDirty.Release()
	pool.discardDirtySlots(3)

	// Pin all 16 clean frames via ReadTx and confirm 17th ReadPage returns ErrBufferPoolExhausted,
	// and COW on a pinned clean frame returns ErrBufferPoolExhausted without leaking pins.
	var views []PageView
	for id := page.ID(1); id <= 16; id++ {
		v, err := pool.readPage(ctx, &stateMu, walIdx, v2.LSN+1, 32, &rPins, id)
		if err != nil {
			t.Fatalf("pin clean %d failed: %v", id, err)
		}
		views = append(views, v)
	}
	if _, err := pool.readPage(
		ctx,
		&stateMu,
		walIdx,
		v2.LSN+1,
		32,
		&rPins,
		17,
	); !errors.Is(
		err,
		ErrBufferPoolExhausted,
	) {
		t.Fatalf("readPage(17) when all 16 clean frames pinned err = %v, want ErrBufferPoolExhausted", err)
	}
	if _, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		4,
		v2.LSN+1,
		32,
		&wPins,
		nil,
		pool.walLoad,
		nil,
		nil,
		1,
	); !errors.Is(
		err,
		ErrBufferPoolExhausted,
	) {
		t.Fatalf("COW writerWritePageTracked(1) when all 16 frames pinned err = %v, want ErrBufferPoolExhausted", err)
	}
	for _, v := range views {
		v.Release()
	}
	if pool.dirtyCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("after cleanup: dirty=%d pinned=%d, want 0/0", pool.dirtyCount(), pool.pinnedFrames.Load())
	}
}

func TestClaimCleanVictimRefBitNoStarvationAndRestoreDirtyBound(t *testing.T) {
	ctx := t.Context()

	t.Run("claim_clean_victim_does_not_starve_on_hot_refbit", func(t *testing.T) {
		be := newMemPageBackend(page.PageSize, 64)
		pool, err := newBufferPool(
			MinCacheFrames*page.PageSize,
			page.PageSize,
			be.loadPage,
			be.walLoad,
			nil,
		)
		if err != nil {
			t.Fatalf("newBufferPool: %v", err)
		}
		// Fill all 16 frames with clean unpinned pages.
		for id := page.ID(1); id <= MinCacheFrames; id++ {
			var pins pinTable
			pins.init(pool)
			v, rErr := pool.readPage(
				ctx,
				&sync.RWMutex{},
				NewWALIndex(0, page.SuperblockMeta{TotalPages: 64}),
				0,
				64,
				&pins,
				id,
			)
			if rErr != nil {
				t.Fatalf("seed readPage(%d): %v", id, rErr)
			}
			v.Release()
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						for i := range pool.slots {
							pool.slots[i].refBit.Store(true)
						}
					}
				}
			})
		}

		for iter := range 200 {
			pool.mu.Lock()
			idx, ok := pool.claimCleanVictimLocked()
			if ok {
				s := &pool.slots[idx]
				s.loading = false
				s.pageID = page.ID((iter % 16) + 1)
				s.refBit.Store(true)
				pool.pageMap[s.pageID] = idx
				pool.decPinLocked(s)
			}
			pool.mu.Unlock()
			if !ok {
				close(stop)
				wg.Wait()
				t.Fatalf("claimCleanVictimLocked starved on iter %d despite all frames unpinned", iter)
			}
		}
		close(stop)
		wg.Wait()
	})

	t.Run("restore_dirty_slot_fast_path_respects_max_dirty_frames", func(t *testing.T) {
		be := newMemPageBackend(page.PageSize, 64)
		var stateMu sync.RWMutex
		walIdx := NewWALIndex(0, page.SuperblockMeta{MetaSeq: 1, WALGeneration: 1, TotalPages: 64})
		txSlots := make(map[page.ID][]WALPageVersion)
		pool, err := newBufferPool(
			MinCacheFrames*page.PageSize,
			page.PageSize,
			be.loadPage,
			be.walLoad,
			be.makeSpillFn(&txSlots),
		)
		if err != nil {
			t.Fatalf("newBufferPool: %v", err)
		}
		var wPins pinTable
		wPins.init(pool)

		// Fill maxDirtyFrames (12) slots with unflushed dirty pages 1..12,
		// and also keep page 13 as a flushed dirty slot (needsWALFlush=false).
		w13, err := pool.writerWritePageTracked(
			ctx, &stateMu, walIdx, 1, 0, 64, &wPins,
			makeSpillLookup(txSlots), pool.walLoad, nil, nil, 13,
		)
		if err != nil {
			t.Fatalf("write page 13: %v", err)
		}
		w13.Release()
		if err := pool.flushAllDirty(ctx, 1); err != nil {
			t.Fatalf("flushAllDirty: %v", err)
		}
		for id := page.ID(1); id <= page.ID(pool.maxDirtyFrames); id++ {
			w, wErr := pool.writerWritePageTracked(
				ctx, &stateMu, walIdx, 1, 0, 64, &wPins,
				makeSpillLookup(txSlots), pool.walLoad, nil, nil, id,
			)
			if wErr != nil {
				t.Fatalf("write page %d: %v", id, wErr)
			}
			w.Release()
		}
		if got := pool.dirtyCount(); got != pool.maxDirtyFrames {
			t.Fatalf("setup dirtyCount = %d, want %d", got, pool.maxDirtyFrames)
		}

		var buf page.Buffer
		if err := pool.restoreDirtySlot(ctx, 1, 13, &buf, 0); err != nil {
			t.Fatalf("restoreDirtySlot(13): %v", err)
		}
		if got := pool.dirtyCount(); got > pool.maxDirtyFrames {
			t.Fatalf("restoreDirtySlot fast path exceeded maxDirtyFrames: dirty=%d > %d", got, pool.maxDirtyFrames)
		}
	})
}
