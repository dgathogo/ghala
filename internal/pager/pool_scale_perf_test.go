package pager

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

type ioCountingFS struct {
	inner       vfs.FS
	dbReads     atomic.Int64
	dbWrites    atomic.Int64
	walReads    atomic.Int64
	walWrites   atomic.Int64
	countActive atomic.Bool
}

func (f *ioCountingFS) Open(name string, opts vfs.OpenOptions) (vfs.File, error) {
	inner, err := f.inner.Open(name, opts)
	if err != nil {
		return nil, err
	}
	return &ioCountingFile{fs: f, inner: inner, isWAL: strings.HasSuffix(name, ".wal")}, nil
}

func (f *ioCountingFS) Stat(name string) (vfs.FileInfo, error) { return f.inner.Stat(name) }
func (f *ioCountingFS) Remove(name string) error               { return f.inner.Remove(name) }
func (f *ioCountingFS) Rename(o, n string) error               { return f.inner.Rename(o, n) }
func (f *ioCountingFS) SyncDir(dir string) error               { return f.inner.SyncDir(dir) }
func (f *ioCountingFS) MkdirAll(dir string) error              { return f.inner.MkdirAll(dir) }

type ioCountingFile struct {
	fs    *ioCountingFS
	inner vfs.File
	isWAL bool
}

func (cf *ioCountingFile) ReadAt(p []byte, off int64) (int, error) {
	if cf.fs.countActive.Load() {
		if cf.isWAL {
			cf.fs.walReads.Add(1)
		} else {
			cf.fs.dbReads.Add(1)
		}
	}
	return cf.inner.ReadAt(p, off)
}

func (cf *ioCountingFile) WriteAt(p []byte, off int64) (int, error) {
	if cf.fs.countActive.Load() {
		if cf.isWAL {
			cf.fs.walWrites.Add(1)
		} else {
			cf.fs.dbWrites.Add(1)
		}
	}
	return cf.inner.WriteAt(p, off)
}

func (cf *ioCountingFile) Size() (int64, error)      { return cf.inner.Size() }
func (cf *ioCountingFile) Close() error              { return cf.inner.Close() }
func (cf *ioCountingFile) Truncate(size int64) error { return cf.inner.Truncate(size) }
func (cf *ioCountingFile) Sync(m vfs.SyncMode) error { return cf.inner.Sync(m) }
func (cf *ioCountingFile) Lock(m vfs.LockMode) error { return cf.inner.Lock(m) }
func (cf *ioCountingFile) Unlock() error             { return cf.inner.Unlock() }
func (cf *ioCountingFile) ReadOnly() bool            { return cf.inner.ReadOnly() }

func TestFrameSlot_PointerFreeGCNoScan(t *testing.T) {
	var checkType func(rt reflect.Type, path string)
	checkType = func(rt reflect.Type, path string) {
		switch rt.Kind() {
		case reflect.Pointer, reflect.UnsafePointer, reflect.Slice, reflect.Map,
			reflect.Chan, reflect.Func, reflect.Interface, reflect.String:
			t.Fatalf("frameSlot field %s has pointer-bearing kind %s (%s)", path, rt.Kind(), rt)
		case reflect.Array:
			checkType(rt.Elem(), path+"[]")
		case reflect.Struct:
			for sf := range rt.Fields() {
				checkType(sf.Type, path+"."+sf.Name)
			}
		}
	}
	checkType(reflect.TypeFor[frameSlot](), "frameSlot")
}

func assertDirtySlotsInvariant(t *testing.T, p *bufferPool, contextLabel string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.dirtySlotPos) != len(p.slots) {
		t.Fatalf("%s: dirtySlotPos len=%d, want %d", contextLabel, len(p.dirtySlotPos), len(p.slots))
	}
	seen := make(map[int32]bool, len(p.dirtySlots))
	for pos, slotIdx := range p.dirtySlots {
		if slotIdx < 0 || int(slotIdx) >= len(p.slots) {
			t.Fatalf("%s: dirtySlots[%d] out of bounds: %d", contextLabel, pos, slotIdx)
		}
		if seen[slotIdx] {
			t.Fatalf("%s: duplicate dirtySlots entry %d", contextLabel, slotIdx)
		}
		seen[slotIdx] = true
		if p.dirtySlotPos[slotIdx] != int32(pos) {
			t.Fatalf("%s: dirtySlotPos[%d]=%d, want %d", contextLabel, slotIdx, p.dirtySlotPos[slotIdx], pos)
		}
		if p.slots[slotIdx].dirtyTxID == 0 {
			t.Fatalf("%s: slot %d in dirtySlots has dirtyTxID==0", contextLabel, slotIdx)
		}
	}
	for i := range p.slots {
		inSet := seen[int32(i)]
		wantPos := p.dirtySlotPos[i]
		if p.slots[i].dirtyTxID != 0 {
			if !inSet || wantPos < 0 {
				t.Fatalf("%s: dirty slot %d missing from dirtySlots (pos=%d)", contextLabel, i, wantPos)
			}
		} else if inSet || wantPos != -1 {
			t.Fatalf("%s: clean slot %d present in dirtySlots=%v pos=%d", contextLabel, i, inSet, wantPos)
		}
	}
}

func TestDirtySlots_TrackingInvariants(t *testing.T) {
	ctx := t.Context()
	backend := newMemPageBackend(page.PageSize, 32)
	pool, err := newBufferPool(
		MinCacheFrames*page.PageSize,
		page.PageSize,
		backend.loadPage,
		backend.walLoad,
		backend.makeSpillFn(nil),
	)
	if err != nil {
		t.Fatalf("newBufferPool: %v", err)
	}
	var stateMu sync.RWMutex
	walIdx := NewWALIndex(0, page.SuperblockMeta{TotalPages: 32})
	var pins pinTable
	pins.init(pool)
	defer pins.releaseAll()
	assertDirtySlotsInvariant(t, pool, "init")

	totalPages := uint32(32)
	// Write + Alloc + BlindOverwrite.
	w1, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		1,
		0,
		totalPages,
		&pins,
		nil,
		pool.walLoad,
		nil,
		nil,
		1,
	)
	if err != nil {
		t.Fatal(err)
	}
	w1.Release()
	assertDirtySlotsInvariant(t, pool, "after writerWritePageTracked(1)")

	wAlloc, err := pool.writerAllocPageTracked(ctx, 1, &totalPages, &pins, nil, page.KindTableLeaf)
	if err != nil {
		t.Fatal(err)
	}
	allocID := wAlloc.ID()
	wAlloc.Release()
	assertDirtySlotsInvariant(t, pool, "after writerAllocPageTracked")

	blindIdx, err := pool.reserveBlindSlot(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	wBlind, err := pool.installBlindOverwriteSlot(1, 2, blindIdx, page.KindFreeListTrunk, true, &pins, nil)
	if err != nil {
		t.Fatal(err)
	}
	wBlind.Release()
	assertDirtySlotsInvariant(t, pool, "after installBlindOverwriteSlot")

	// Spill + restoreDirtySlot + rollbackDirtySlots (bornAfter + slotLSN).
	if err := pool.flushAllDirty(ctx, 1); err != nil {
		t.Fatal(err)
	}
	assertDirtySlotsInvariant(t, pool, "after flushAllDirty")

	var buf page.Buffer
	_ = page.InitEnvelope(&buf, page.PageSize, page.KindTableLeaf, 0)
	if err := pool.restoreDirtySlot(ctx, 1, 1, &buf, 1); err != nil {
		t.Fatal(err)
	}
	assertDirtySlotsInvariant(t, pool, "after restoreDirtySlot")

	pool.rollbackDirtySlots(
		1,
		0,
		func(id page.ID) bool { return id == allocID },
		func(page.ID) uint64 { return 0 },
	)
	assertDirtySlotsInvariant(t, pool, "after rollbackDirtySlots")

	// Commit remaining slots for tx 1.
	committed := map[page.ID]uint64{1: 10, 2: 11}
	pool.commitSlots(1, committed)
	assertDirtySlotsInvariant(t, pool, "after commitSlots")

	// Dirty multiple slots under tx 2, discard them, fill clean reads to force eviction, then resetAllForReplace.
	for id := page.ID(3); id <= page.ID(8); id++ {
		w, err := pool.writerWritePageTracked(
			ctx,
			&stateMu,
			walIdx,
			2,
			0,
			totalPages,
			&pins,
			nil,
			pool.walLoad,
			nil,
			nil,
			id,
		)
		if err != nil {
			t.Fatal(err)
		}
		w.Release()
	}
	assertDirtySlotsInvariant(t, pool, "after tx2 dirty writes")
	pool.discardDirtySlots(2)
	assertDirtySlotsInvariant(t, pool, "after discardDirtySlots")

	// Spilled dirty slot + clean loads.
	w2, err := pool.writerWritePageTracked(
		ctx,
		&stateMu,
		walIdx,
		2,
		0,
		totalPages,
		&pins,
		nil,
		pool.walLoad,
		nil,
		nil,
		page.ID(3),
	)
	if err != nil {
		t.Fatal(err)
	}
	w2.Release()
	if err := pool.flushAllDirty(ctx, 2); err != nil {
		t.Fatal(err)
	}
	for id := page.ID(1); id <= page.ID(20); id++ {
		v, err := pool.readPage(ctx, &stateMu, walIdx, 0, totalPages, &pins, id)
		if err != nil {
			t.Fatal(err)
		}
		v.Release()
	}
	assertDirtySlotsInvariant(t, pool, "after eviction pressure")

	pool.discardDirtySlots(2)
	pool.resetAllForReplace()
	assertDirtySlotsInvariant(t, pool, "after resetAllForReplace")
}

func TestBufferPool_LockFreeReadHitAndConcurrentSWMR(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "swmr_fastpath.db", Options{
		FS:                    fs,
		CacheSizeBytes:        64 * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// Seed 24 pages.
	pageIDs := make([]page.ID, 0, 24)
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 24 {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatal(err)
		}
		binary.LittleEndian.PutUint64(w.Payload()[:8], 1)
		pageIDs = append(pageIDs, w.ID())
		w.Release()
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Warm clean cache with all 24 pages.
	rWarm, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range pageIDs {
		v, err := rWarm.ReadPage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		v.Release()
	}
	_ = rWarm.Close()
	hitsBefore := p.pool.totalHits()

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	stop := make(chan struct{})

	// 8 concurrent readers exercising lock-free committed hit path & MVCC monotonic values.
	for rIdx := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 200 {
				select {
				case <-stop:
					return
				default:
				}
				r, err := p.BeginRead()
				if err != nil {
					errCh <- err
					return
				}
				id := pageIDs[(worker*7+i)%len(pageIDs)]
				v, err := r.ReadPage(ctx, id)
				if err != nil {
					_ = r.Close()
					errCh <- err
					return
				}
				val := binary.LittleEndian.Uint64(v.Payload()[:8])
				if val == 0 {
					v.Release()
					_ = r.Close()
					errCh <- errors.New("observed zeroed payload in MVCC snapshot")
					return
				}
				v.Release()
				_ = r.Close()
			}
		}(rIdx)
	}

	// Concurrent writer + Stage 1/2 checkpointer.
	wg.Go(func() {
		for step := uint64(2); step <= 25; step++ {
			wt, err := p.BeginWrite(ctx)
			if err != nil {
				errCh <- err
				return
			}
			target := pageIDs[int(step)%len(pageIDs)]
			w, err := wt.WritePage(ctx, target)
			if err != nil {
				_ = wt.Rollback()
				errCh <- err
				return
			}
			binary.LittleEndian.PutUint64(w.Payload()[:8], step)
			w.Release()
			if step%5 == 0 {
				if err := wt.Rollback(); err != nil {
					errCh <- err
					return
				}
			} else {
				if err := wt.Commit(ctx); err != nil {
					errCh <- err
					return
				}
			}
			if step%7 == 0 {
				if _, err := p.Checkpoint(ctx, CheckpointPassive); err != nil {
					errCh <- err
					return
				}
			}
		}
	})

	wg.Wait()
	close(stop)
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent SWMR error: %v", e)
	}
	if p.pool.pinnedFrames.Load() != 0 {
		t.Fatalf("pinnedFrames = %d after concurrent SWMR, want 0", p.pool.pinnedFrames.Load())
	}
	if p.pool.totalHits() <= hitsBefore {
		t.Fatalf("expected pool hits to increase: before=%d after=%d", hitsBefore, p.pool.totalHits())
	}
}

func TestWALIndex_LockFreeLookupAndAdvanceRace(t *testing.T) {
	idx := NewWALIndex(0, page.SuperblockMeta{TotalPages: 256})
	var stateMu sync.RWMutex
	var wg sync.WaitGroup
	done := make(chan struct{})

	for g := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 500 {
				select {
				case <-done:
					return
				default:
				}
				id := page.ID(1 + (worker*13+i)%128)
				snap := uint64(1 + (i % 100))
				lsn, ok, base := idx.lookupReadFast(id, snap)
				if ok && lsn == 0 && base > snap {
					t.Errorf("unexpected zero LSN in lookupReadFast")
				}
				_ = idx.LatestLSN(id)
			}
		}(g)
	}

	wg.Go(func() {
		defer close(done)
		lsn := uint64(1)
		for commit := range 60 {
			vers := make([]WALPageVersion, 0, 8)
			for j := range 8 {
				id := page.ID(1 + ((commit*7 + j) % 128))
				vers = append(vers, WALPageVersion{
					PageID:    id,
					LSN:       lsn,
					WALOffset: int64(WALHeaderSize) + int64(lsn)*4096,
				})
				lsn++
			}
			stateMu.Lock()
			if err := idx.AppendCommittedTx(lsn, page.SuperblockMeta{TotalPages: 256}, vers); err != nil {
				stateMu.Unlock()
				t.Errorf("AppendCommittedTx: %v", err)
				return
			}
			if commit%15 == 10 {
				safeLSN, safeMeta := idx.SelectSafeCheckpoint(lsn - 3)
				if safeLSN > idx.BaseCheckpointLSN() {
					idx.AdvanceCheckpoint(safeLSN, safeMeta)
				}
			}
			stateMu.Unlock()
			lsn++
		}
		stateMu.Lock()
		idx.Reset(lsn, page.SuperblockMeta{TotalPages: 256})
		stateMu.Unlock()
	})

	wg.Wait()
}

func TestCheckpoint_BatchedIOAndCorruptionFencing(t *testing.T) {
	ctx := t.Context()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	for _, encKey := range [][]byte{nil, key} {
		label := "plain"
		if encKey != nil {
			label = "encrypted"
		}
		t.Run(label, func(t *testing.T) {
			rawFS := newTestSimFS(t, 4096, simvfs.FaultConfig{})
			cfs := &ioCountingFS{inner: rawFS}
			dbPath := "ckpt_batch_" + label + ".db"
			p, err := Open(ctx, dbPath, Options{
				FS:                    cfs,
				EncryptionKey:         encKey,
				CacheSizeBytes:        64 * page.PageSize,
				Durability:            DurabilityProcessCrash,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			// Allocate 36 contiguous pages, plus skip 2 (by writing page 2 then later gaps via free/realloc or direct gap).
			tx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]page.ID, 0, 40)
			for range 38 {
				w, err := tx.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					t.Fatal(err)
				}
				binary.LittleEndian.PutUint64(w.Payload()[:8], uint64(w.ID())*101+7)
				ids = append(ids, w.ID())
				w.Release()
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			// Second commit re-writes non-contiguous subset (skipping ids[1] to create PageID + WALOffset gap)
			// plus contiguous run of >= 20 pages so batched checkpoint handles multi-batch runs + gaps.
			tx2, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var ckptIDs []page.ID
			ckptIDs = append(ckptIDs, ids[0])
			ckptIDs = append(ckptIDs, ids[2:34]...)
			for _, id := range ckptIDs {
				w, err := tx2.WritePage(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				binary.LittleEndian.PutUint64(w.Payload()[:8], uint64(id)*999+3)
				w.Release()
			}
			if err := tx2.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			cfs.dbWrites.Store(0)
			cfs.walReads.Store(0)
			cfs.countActive.Store(true)
			res, err := p.Checkpoint(ctx, CheckpointPassive)
			cfs.countActive.Store(false)
			if err != nil {
				t.Fatalf("Checkpoint(Passive): %v", err)
			}
			if res.PagesCheckpointed != 38 {
				t.Fatalf("PagesCheckpointed = %d, want 38", res.PagesCheckpointed)
			}
			// 38 contiguous pages batched at 16 pages => at most ~5 db writes (vs 39 unbatched) and far fewer wal reads!
			dbW := cfs.dbWrites.Load()
			walR := cfs.walReads.Load()
			if dbW >= 20 {
				t.Fatalf("expected batched db writes < 20 for 38 contiguous pages, got %d", dbW)
			}
			if walR >= 20 {
				t.Fatalf("expected batched wal reads < 20 for contiguous WAL runs, got %d", walR)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}

			// Reopen & verify all 38 pages match latest committed values.
			p2, err := Open(ctx, dbPath, Options{
				FS:                    rawFS,
				EncryptionKey:         encKey,
				CacheSizeBytes:        64 * page.PageSize,
				Durability:            DurabilityProcessCrash,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			r, err := p2.BeginRead()
			if err != nil {
				t.Fatal(err)
			}
			wantMap := make(map[page.ID]uint64, len(ids))
			for _, id := range ids {
				wantMap[id] = uint64(id)*101 + 7
			}
			for _, id := range ckptIDs {
				wantMap[id] = uint64(id)*999 + 3
			}
			for _, id := range ids {
				v, err := r.ReadPage(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				got := binary.LittleEndian.Uint64(v.Payload()[:8])
				v.Release()
				if got != wantMap[id] {
					t.Fatalf("page %d value=%d, want %d", id, got, wantMap[id])
				}
			}
			_ = r.Close()

			// Corrupt a mid-batch WAL frame and assert Checkpoint fails closed without advancing superblock.
			tx3, err := p2.BeginWrite(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids[:10] {
				w, err := tx3.WritePage(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				binary.LittleEndian.PutUint64(w.Payload()[:8], uint64(id)+50000)
				w.Release()
			}
			if err := tx3.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			p2.stateMu.RLock()
			prevCkptLSN := p2.diskMeta.CheckpointLSN
			// Find a mid-batch committed WAL offset.
			dirty3 := p2.walIndex.CollectDirtyPages(p2.diskMeta.CheckpointLSN + 1000)
			if len(dirty3) < 5 {
				dirty3 = p2.walIndex.CollectDirtyPages(^uint64(0))
			}
			targetOff := dirty3[len(dirty3)/2].WALOffset
			p2.stateMu.RUnlock()

			wf, err := rawFS.Open(dbPath+"-wal", vfs.OpenOptions{Lock: vfs.LockNone})
			if err != nil {
				t.Fatal(err)
			}
			var corruptByte [1]byte
			if _, err := wf.ReadAt(corruptByte[:], targetOff+WALFrameHeaderSize+8); err != nil {
				t.Fatal(err)
			}
			corruptByte[0] ^= 0xff
			if _, err := wf.WriteAt(corruptByte[:], targetOff+WALFrameHeaderSize+8); err != nil {
				t.Fatal(err)
			}
			_ = wf.Close()

			if _, err := p2.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrCorruptWAL) {
				t.Fatalf("corrupt WAL Checkpoint err = %v, want ErrCorruptWAL", err)
			}
			p2.stateMu.RLock()
			gotCkptLSN := p2.diskMeta.CheckpointLSN
			p2.stateMu.RUnlock()
			if gotCkptLSN != prevCkptLSN {
				t.Fatalf("superblock CheckpointLSN advanced from %d to %d despite ErrCorruptWAL",
					prevCkptLSN, gotCkptLSN)
			}
			_ = p2.Close()
		})
	}
}

func TestFreelist_ZeroAllocPopAndSwap(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "freelist_zeroalloc.db", Options{
		CacheSizeBytes:        64 * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})

	ids := allocPages(t, p, 40)

	// Populate trunk by freeing all 40 pages in one committed tx with no active readers.
	txFree, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := txFree.FreePage(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := txFree.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Steady-state allocPageFromFreelist must allocate 0 heap objects per pop.
	txAlloc, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txAlloc.allocatedFromBase = make(map[page.ID]struct{}, 64)
	txAlloc.firstDirtyGen = make(map[page.ID]uint64, 64)
	txAlloc.freelistOps = make([]freelistUndoOp, 0, 64)
	// Warm up freeBitmap and trunk page in pool.
	warmW, err := txAlloc.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatal(err)
	}
	warmW.Release()

	// Verify allocPageFromFreelist directly allocates 0 objects across repeated pops.
	popAllocs := testing.AllocsPerRun(10, func() {
		w, err := txAlloc.allocPageFromFreelist(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("allocPageFromFreelist: %v", err)
		}
		w.Release()
	})
	if popAllocs > 0 {
		t.Fatalf("steady-state freelist pop allocs = %.1f, want 0", popAllocs)
	}
	if err := txAlloc.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// allocSwapTrunk coverage: freeze all leaf entries under pending-free with an open ReadTx,
	// leaving trunk page itself non-pending (or swap across trunks).
	ids2 := allocPages(t, p, 8)
	txSetup, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids2[1:] {
		if err := txSetup.FreePage(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := txSetup.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Make trunk old enough (free remaining leaf entries while reader pins only leaf commits).
	rPin, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	txPendingLeaves, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := txPendingLeaves.FreePage(ctx, ids2[0]); err != nil {
		t.Fatal(err)
	}
	// Release old trunk or swap.
	_ = txPendingLeaves.Commit(ctx)
	_ = rPin.Close()

	// Actually force allocSwapTrunk deterministically: free batch A (creates trunk T + entries),
	// commit with no readers so trunk T & entries are non-pending, then alloc leaves until 1 leaf remains,
	// wait — easier: set trunk pending vs leaf pending via ReadTx:
	// Commit trunk T with 0 entries? Alloc 1 page pops T. Put 3 pages on trunk:
	// First free page P1 (becomes non-pending trunk T1 with count=0 when committed with NO reader).
	// Next with reader R open, free P2, P3 (T1 gets entries P2, P3 marked pending; T1 itself is NOT pending!).
	// Next commit -> AllocPage hits allocSwapTrunk (leafIdx=-1, !curPending, len(entries)==2 -> swaps T1 for P3)!
	pSwap := openFreelistTestPager(t, fs, "freelist_swap.db", Options{
		CacheSizeBytes:        32 * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	swapIDs := allocPages(t, pSwap, 4)
	txSwap1, err := pSwap.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := txSwap1.FreePage(ctx, swapIDs[0]); err != nil {
		t.Fatal(err)
	}
	if err := txSwap1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	rSwap, err := pSwap.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	txSwap2, err := pSwap.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := txSwap2.FreePage(ctx, swapIDs[1]); err != nil {
		t.Fatal(err)
	}
	if err := txSwap2.FreePage(ctx, swapIDs[2]); err != nil {
		t.Fatal(err)
	}
	if err := txSwap2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Now swapIDs[0] is non-pending trunk with pending leaves swapIDs[1], swapIDs[2].
	txSwap3, err := pSwap.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wSwapped, err := txSwap3.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatal(err)
	}
	if wSwapped.ID() != swapIDs[0] {
		t.Fatalf("allocSwapTrunk returned %d, want non-pending trunk %d", wSwapped.ID(), swapIDs[0])
	}
	wSwapped.Release()
	if err := txSwap3.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_ = rSwap.Close()
	rVerify, err := pSwap.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pSwap.VerifyFreeList(ctx, rVerify); err != nil {
		t.Fatalf("VerifyFreeList after allocSwapTrunk: %v", err)
	}
	_ = rVerify.Close()

	// Corrupt trunk entry must fail closed with ErrCorruptFreeList.
	txCorrupt, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wTrunk, err := txCorrupt.WritePage(ctx, txCorrupt.meta.FreeListHead)
	if err != nil {
		t.Fatal(err)
	}
	if err := page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, page.ID(txCorrupt.meta.TotalPages+10)); err != nil {
		t.Fatal(err)
	}
	wTrunk.Release()
	if _, err := txCorrupt.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("corrupt trunk entry AllocPage err = %v, want ErrCorruptFreeList", err)
	}
	_ = txCorrupt.Rollback()
	_ = slices.Clone(ids[:0])
}
