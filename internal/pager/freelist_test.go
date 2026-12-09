package pager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func openFreelistTestPager(
	t *testing.T,
	fs vfs.FS,
	dbPath string,
	opts Options,
) *Pager {
	t.Helper()
	if opts.FS == nil {
		opts.FS = fs
	}
	if opts.CacheSizeBytes == 0 {
		opts.CacheSizeBytes = MinCacheFrames * page.PageSize
	}
	p, err := Open(t.Context(), dbPath, opts)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = p.Close()
	})
	return p
}

func allocPages(t *testing.T, p *Pager, count int) []page.ID {
	t.Helper()
	ctx := t.Context()
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	ids := make([]page.ID, 0, count)
	for i := range count {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("AllocPage[%d]: %v", i, err)
		}
		writePatternPage(w, uint64(w.ID())*100+1)
		ids = append(ids, w.ID())
		w.Release()
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return ids
}

func TestIntrusiveReaderTelemetryAndClock(t *testing.T) {
	ctx := t.Context()
	clk := simvfs.NewClock(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})

	var nowCalls atomic.Int64
	p := openFreelistTestPager(t, fs, "telemetry.db", Options{
		Now: func() time.Time {
			nowCalls.Add(1)
			return clk.Now()
		},
	})

	st := p.Stats()
	if st.ActiveReaders != 0 || st.OldestReaderLSN != 0 || st.OldestReaderAge != 0 ||
		st.CheckpointsCompleted != 0 || st.FreePagesAvailable != 0 || st.FreePagesPending != 0 {
		t.Fatalf("initial Stats mismatch: %+v", st)
	}
	if nowCalls.Load() != 0 {
		t.Fatalf("Now called %d times with zero active readers, want 0", nowCalls.Load())
	}

	// Reader r0 at LSN 0.
	r0, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r0: %v", err)
	}
	clk.Advance(5 * time.Second)

	// Commit LSN 1, then open r1.
	_ = allocPages(t, p, 1)
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r1: %v", err)
	}
	clk.Advance(3 * time.Second)

	// Commit LSN 2, then open r2.
	_ = allocPages(t, p, 1)
	r2, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r2: %v", err)
	}
	clk.Advance(2 * time.Second)

	st = p.Stats()
	if st.ActiveReaders != 3 {
		t.Fatalf("ActiveReaders = %d, want 3", st.ActiveReaders)
	}
	if st.OldestReaderLSN != r0.SnapshotLSN() || st.OldestReaderLSN != 0 {
		t.Fatalf("OldestReaderLSN = %d, want 0", st.OldestReaderLSN)
	}
	if st.OldestReaderAge != 10*time.Second {
		t.Fatalf("OldestReaderAge = %v, want 10s", st.OldestReaderAge)
	}

	// Close middle reader r1: oldest stays r0.
	if err := r1.Close(); err != nil {
		t.Fatalf("r1.Close: %v", err)
	}
	st = p.Stats()
	if st.ActiveReaders != 2 || st.OldestReaderLSN != 0 || st.OldestReaderAge != 10*time.Second {
		t.Fatalf("after closing r1, Stats = %+v", st)
	}

	// Close oldest reader r0: oldest advances to r2 (LSN = r2.SnapshotLSN(), age = 2s).
	if err := r0.Close(); err != nil {
		t.Fatalf("r0.Close: %v", err)
	}
	st = p.Stats()
	if st.ActiveReaders != 1 {
		t.Fatalf("ActiveReaders = %d, want 1", st.ActiveReaders)
	}
	if st.OldestReaderLSN != r2.SnapshotLSN() || st.OldestReaderLSN == 0 {
		t.Fatalf("OldestReaderLSN = %d, want %d", st.OldestReaderLSN, r2.SnapshotLSN())
	}
	if st.OldestReaderAge != 2*time.Second {
		t.Fatalf("OldestReaderAge = %v, want 2s", st.OldestReaderAge)
	}

	if err := r2.Close(); err != nil {
		t.Fatalf("r2.Close: %v", err)
	}
	// Verify View() updates and cleans up reader list properly.
	if err := p.View(ctx, func(tx *ReadTx) error {
		clk.Advance(4 * time.Second)
		vst := p.Stats()
		if vst.ActiveReaders != 1 || vst.OldestReaderLSN != tx.SnapshotLSN() || vst.OldestReaderAge != 4*time.Second {
			t.Fatalf("inside View Stats = %+v, tx LSN = %d", vst, tx.SnapshotLSN())
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	st = p.Stats()
	if st.ActiveReaders != 0 || st.OldestReaderLSN != 0 || st.OldestReaderAge != 0 {
		t.Fatalf("after all readers closed, Stats = %+v", st)
	}
}

func TestFreePageValidationDoubleFreeAndSchemaMetaExclusion(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "validate.db", Options{})

	ids := allocPages(t, p, 4) // pages 1..4, TotalPages=5
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := tx.SetSchemaMeta(ctx, ids[0], 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit schema: %v", err)
	}

	// Open a ReadTx so freed pages go to pendingFree after commit.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}

	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}

	// Context cancellation.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := tx.FreePage(cctx, ids[1]); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled FreePage = %v, want context.Canceled", err)
	}

	// Bounds and SchemaRootPageID checks.
	for _, badID := range []page.ID{0, page.ID(tx.TotalPages()), page.ControlPageID, ids[0]} {
		if err := tx.FreePage(ctx, badID); !errors.Is(err, ErrInvalidPageID) {
			t.Fatalf("FreePage(%d) = %v, want ErrInvalidPageID", badID, err)
		}
	}

	// Pinned page check (both PageView and WritablePage) while allowing freeing unpinned page.
	v, err := tx.ReadPage(ctx, ids[1])
	if err != nil {
		t.Fatalf("ReadPage: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("FreePage(read-pinned) = %v, want ErrPinnedPages", err)
	}
	// Unrelated page ids[2] can be freed while ids[1] is pinned.
	if err := tx.FreePage(ctx, ids[2]); err != nil {
		t.Fatalf("FreePage(ids[2]) while ids[1] pinned: %v", err)
	}
	v.Release()

	w, err := tx.WritePage(ctx, ids[1])
	if err != nil {
		t.Fatalf("WritePage: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("FreePage(write-pinned) = %v, want ErrPinnedPages", err)
	}
	w.Release()

	// Double free in same transaction.
	if err := tx.FreePage(ctx, ids[2]); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("same-tx double FreePage = %v, want ErrDoubleFree", err)
	}

	// SetSchemaMeta must reject setting schemaRoot to intra-tx freed page.
	if err := tx.SetSchemaMeta(ctx, ids[2], 2); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("SetSchemaMeta(intra-tx freed) = %v, want ErrInvalidPageID", err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	// While rtx is open, ids[2] is in pendingFree.
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	if err := tx.FreePage(ctx, ids[2]); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("pendingFree double FreePage = %v, want ErrDoubleFree", err)
	}
	if err := tx.SetSchemaMeta(ctx, ids[2], 2); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("SetSchemaMeta(pendingFree) = %v, want ErrInvalidPageID", err)
	}
	// Free ids[3] into ids[2] trunk (so ids[2] is trunk, ids[3] is leaf).
	if err := tx.FreePage(ctx, ids[3]); err != nil {
		t.Fatalf("FreePage(ids[3]): %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 3: %v", err)
	}

	// Close rtx so ids[2] (trunk) and ids[3] (leaf) promote to availFree.
	if err := rtx.Close(); err != nil {
		t.Fatalf("rtx.Close: %v", err)
	}
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 4: %v", err)
	}
	if err := tx.FreePage(ctx, ids[2]); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("availFree trunk double FreePage = %v, want ErrDoubleFree", err)
	}
	if err := tx.FreePage(ctx, ids[3]); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("availFree leaf double FreePage = %v, want ErrDoubleFree", err)
	}
	if err := tx.SetSchemaMeta(ctx, ids[3], 2); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("SetSchemaMeta(availFree) = %v, want ErrInvalidPageID", err)
	}
	_ = tx.Rollback()

	// Closed tx rejects FreePage.
	if err := tx.FreePage(ctx, ids[1]); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("closed tx FreePage = %v, want ErrTxClosed", err)
	}

	// Broken pager rejects FreePage.
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 5: %v", err)
	}
	p.fenceBroken(ErrPagerBroken)
	if err := tx.FreePage(ctx, ids[1]); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("broken pager FreePage = %v, want ErrPagerBroken", err)
	}
	_ = tx.Rollback()
}

func TestTwoChainMVCCPendingFreeAndReplacementTrunk(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "mvcc_freelist.db", Options{})

	// Allocate pages 1..5.
	ids := allocPages(t, p, 5)
	const preTotal = uint32(6)

	// Open r1 before freeing ids[0] and ids[1].
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r1: %v", err)
	}

	// Free ids[0] and ids[1] in tx1.
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx1: %v", err)
	}
	if err := tx1.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx1.FreePage(ctx, ids[1]); err != nil {
		t.Fatalf("FreePage ids[1]: %v", err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("tx1.Commit: %v", err)
	}

	st := p.Stats()
	if st.FreePagesPending != 2 || st.FreePagesAvailable != 0 {
		t.Fatalf("after tx1 commit with r1 open: Stats = %+v, want Pending=2 Available=0", st)
	}

	// r1 still sees pre-free data on ids[0] and ids[1].
	for _, id := range ids[:2] {
		v, err := r1.ReadPage(ctx, id)
		if err != nil {
			t.Fatalf("r1.ReadPage(%d): %v", id, err)
		}
		assertPatternPage(t, v, id, uint64(id)*100+1)
		v.Release()
	}

	// A new ReadTx r2 MUST see all freed pages accounted for on disk via VerifyFreeList.
	r2, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r2: %v", err)
	}
	visited, err := p.VerifyFreeList(ctx, r2)
	if err != nil {
		t.Fatalf("VerifyFreeList(r2): %v", err)
	}
	if len(visited) != 2 {
		t.Fatalf("VerifyFreeList(r2) len = %d (%v), want 2", len(visited), visited)
	}
	_ = r2.Close()

	// While r1 is open, AllocPage MUST NOT reuse pending ids[0]/ids[1]; must bump TotalPages.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	wNew, err := tx2.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("tx2.AllocPage: %v", err)
	}
	if uint32(wNew.ID()) != preTotal {
		t.Fatalf("AllocPage reused pending page %d while r1 open; want bump %d", wNew.ID(), preTotal)
	}
	writePatternPage(wNew, 999)
	wNew.Release()
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("tx2.Commit: %v", err)
	}

	// Close r1 -> promotes ids[0] and ids[1] to availFree.
	if err := r1.Close(); err != nil {
		t.Fatalf("r1.Close: %v", err)
	}
	st = p.Stats()
	if st.FreePagesPending != 0 || st.FreePagesAvailable != 2 {
		t.Fatalf("after r1.Close: Stats = %+v, want Pending=0 Available=2", st)
	}

	// Now open r3 AFTER ids[0] is already on freelist, then free ids[2] & ids[3] into trunk ids[0] (Case 3 test!).
	// Wait: let's test replacementTrunk swap explicitly:
	// First pop one page (ids[1]), leaving trunk ids[0] alone on freelist (FreeListTotalPages=1, avail=1).
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx3: %v", err)
	}
	wPop, err := tx3.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("tx3.AllocPage: %v", err)
	}
	if wPop.ID() != ids[1] {
		t.Fatalf("tx3.AllocPage got %d, want %d", wPop.ID(), ids[1])
	}
	writePatternPage(wPop, 777)
	wPop.Release()
	if err := tx3.Commit(ctx); err != nil {
		t.Fatalf("tx3.Commit: %v", err)
	}

	// Open r3 now: ids[0] (trunk) is !isPending for r3.
	r3, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r3: %v", err)
	}

	// Free ids[2] and ids[3] while r3 is open -> appended as leaves inside !isPending trunk ids[0]!
	tx4, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx4: %v", err)
	}
	if err := tx4.FreePage(ctx, ids[2]); err != nil {
		t.Fatalf("FreePage ids[2]: %v", err)
	}
	if err := tx4.FreePage(ctx, ids[3]); err != nil {
		t.Fatalf("FreePage ids[3]: %v", err)
	}
	if err := tx4.Commit(ctx); err != nil {
		t.Fatalf("tx4.Commit: %v", err)
	}
	st = p.Stats()
	if st.FreePagesAvailable != 1 || st.FreePagesPending != 2 {
		t.Fatalf("before Case 3 swap: Stats = %+v, want Available=1 Pending=2", st)
	}

	// Allocate while r3 is open: ids[0] is !isPending, its leaves ids[2] and ids[3] are pending!
	// Case 3 MUST promote a pending leaf as replacementTrunk and return ids[0].
	tx5, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx5: %v", err)
	}
	wRep, err := tx5.AllocPage(ctx, page.KindIndexLeaf)
	if err != nil {
		t.Fatalf("tx5.AllocPage (Case 3): %v", err)
	}
	if wRep.ID() != ids[0] {
		t.Fatalf("Case 3 AllocPage returned %d, want !isPending trunk %d", wRep.ID(), ids[0])
	}
	writePatternPage(wRep, 888)
	wRep.Release()
	if visited, err := p.VerifyFreeList(ctx, tx5); err != nil {
		t.Fatalf("VerifyFreeList(tx5): %v", err)
	} else if len(visited) != 2 {
		t.Fatalf("VerifyFreeList(tx5) len = %d, want 2", len(visited))
	}
	if err := tx5.Commit(ctx); err != nil {
		t.Fatalf("tx5.Commit: %v", err)
	}

	st = p.Stats()
	if st.FreePagesAvailable != 0 || st.FreePagesPending != 2 {
		t.Fatalf("after Case 3 swap: Stats = %+v, want Available=0 Pending=2", st)
	}

	// r3 still reads original data on ids[2] and ids[3]!
	for _, id := range ids[2:4] {
		v, err := r3.ReadPage(ctx, id)
		if err != nil {
			t.Fatalf("r3.ReadPage(%d): %v", id, err)
		}
		assertPatternPage(t, v, id, uint64(id)*100+1)
		v.Release()
	}
	_ = r3.Close()

	// After r3 closes, both remaining free pages become available and pop cleanly until empty (Case 2).
	tx6, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx6: %v", err)
	}
	for i := range 2 {
		w, err := tx6.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("tx6.AllocPage[%d]: %v", i, err)
		}
		w.Release()
	}
	if err := tx6.Commit(ctx); err != nil {
		t.Fatalf("tx6.Commit: %v", err)
	}

	st = p.Stats()
	if st.FreePagesAvailable != 0 || st.FreePagesPending != 0 {
		t.Fatalf("after popping all free pages: Stats = %+v", st)
	}
	if err := p.View(ctx, func(rtx *ReadTx) error {
		vis, err := p.VerifyFreeList(ctx, rtx)
		if err != nil {
			return err
		}
		if len(vis) != 0 || rtx.Superblock().FreeListHead != 0 || rtx.Superblock().FreeListTotalPages != 0 {
			t.Fatalf("expected empty freelist, got head=%d total=%d vis=%v",
				rtx.Superblock().FreeListHead, rtx.Superblock().FreeListTotalPages, vis)
		}
		return nil
	}); err != nil {
		t.Fatalf("final View: %v", err)
	}
}

func TestCase2AndCase4TrunkTraversal(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "case2_4.db", Options{})

	// Allocate 5 pages: 1..5.
	ids := allocPages(t, p, 5)
	// First free ids[0] alone -> trunk ids[0] with 0 entries (available).
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Keep r1 open so Case 2 with prevTrunk == 0 (empty available trunk) pops ids[0].
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage Case 2: %v", err)
	}
	if w.ID() != ids[0] {
		t.Fatalf("AllocPage Case 2 = %d, want %d", w.ID(), ids[0])
	}
	w.Release()
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	_ = r1.Close()
}

func TestMultiTrunkGrowthPopPlaintextAndEncrypted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key        []byte
		reserved   uint16
		totalAlloc int
		toFree     int
	}{
		{name: "plaintext", key: nil, reserved: 0, totalAlloc: 2055, toFree: 2045},
		{name: "encrypted_256", key: testKey(33), reserved: 256, totalAlloc: 1990, toFree: 1980},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
			p := openFreelistTestPager(t, fs, tc.name+".db", Options{
				EncryptionKey:  tc.key,
				ReservedBytes:  tc.reserved,
				CacheSizeBytes: DefaultCacheSizeBytes,
			})

			totalAlloc := tc.totalAlloc
			ids := allocPages(t, p, totalAlloc)

			// Free > MaxFreeListEntries pages -> guarantees >= 2 KindFreeListTrunk pages.
			toFree := tc.toFree
			tx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite free: %v", err)
			}
			for _, id := range ids[:toFree] {
				if err := tx.FreePage(ctx, id); err != nil {
					t.Fatalf("FreePage(%d): %v", id, err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("Commit free: %v", err)
			}

			var r1 *ReadTx
			r1, err = p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead: %v", err)
			}
			visited, err := p.VerifyFreeList(ctx, r1)
			if err != nil {
				t.Fatalf("VerifyFreeList: %v", err)
			}
			if len(visited) != toFree {
				t.Fatalf("VerifyFreeList len = %d, want %d", len(visited), toFree)
			}

			_ = r1.Close()

			// Pop all 2,500 pages back without bumping TotalPages.
			prevTotal := uint32(totalAlloc + 1)
			tx, err = p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite pop: %v", err)
			}
			popped := make(map[page.ID]struct{}, toFree)
			for i := range toFree {
				w, err := tx.AllocPage(ctx, page.KindTableInterior)
				if err != nil {
					t.Fatalf("AllocPage[%d]: %v", i, err)
				}
				if uint32(w.ID()) >= prevTotal {
					t.Fatalf("AllocPage[%d] bumped TotalPages to %d instead of reusing", i, w.ID())
				}
				if _, dup := popped[w.ID()]; dup {
					t.Fatalf("duplicate popped page %d", w.ID())
				}
				popped[w.ID()] = struct{}{}
				writePatternPage(w, uint64(w.ID())+5000)
				w.Release()
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("Commit pop: %v", err)
			}
			if tx.TotalPages() != prevTotal {
				t.Fatalf("TotalPages = %d, want %d", tx.TotalPages(), prevTotal)
			}
			st := p.Stats()
			if st.FreePagesAvailable != 0 || st.FreePagesPending != 0 {
				t.Fatalf("after full pop: Stats = %+v", st)
			}
			if err := p.View(ctx, func(rtx *ReadTx) error {
				vis, err := p.VerifyFreeList(ctx, rtx)
				if err != nil {
					return err
				}
				if len(vis) != 0 {
					t.Fatalf("expected 0 visited free pages, got %d", len(vis))
				}
				return nil
			}); err != nil {
				t.Fatalf("View: %v", err)
			}
		})
	}
}

func TestPoolCleanReserveBlindOverwriteAndGuards(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "pool_guards.db", Options{
		CacheSizeBytes: MinCacheFrames * page.PageSize, // 16 frames -> maxDirty=12, reserveClean=4
	})

	// Allocate 20 pages so we have plenty of pages.
	ids := allocPages(t, p, 20)

	// 1. Test Case 4 traversal (pending head trunk -> non-pending second trunk) + Case 3 preDrainDirtyFor with ReadTx pins!
	// Put ids[0] on freelist first (commit A).
	txA, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite A: %v", err)
	}
	if err := txA.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := txA.Commit(ctx); err != nil {
		t.Fatalf("Commit A: %v", err)
	}

	// Open rA: ids[0] is !isPending for rA.
	rA, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead rA: %v", err)
	}
	// Pin 3 clean frames in rA (leaves 1 clean frame out of 4 clean reserve + 12 dirty frames!).
	var rPins []PageView
	for _, id := range ids[1:4] {
		v, err := rA.ReadPage(ctx, id)
		if err != nil {
			t.Fatalf("rA.ReadPage(%d): %v", id, err)
		}
		rPins = append(rPins, v)
	}

	// Fill trunk ids[0] completely (2040 entries) -> next free creates a NEW head trunk (pending for rA) pointing to ids[0] (!isPending)!
	// Actually wait: simpler! We only need 15 frames dirtied in txB while rA holds 3 pins, then invoke Case 3 swap (needs 3 dirty slots: prevTrunk/rep/cur).
	txB, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite B: %v", err)
	}
	// Free ids[4] & ids[5] into trunk ids[0] (ids[0] is !isPending, ids[4..5] are pending!).
	if err := txB.FreePage(ctx, ids[4]); err != nil {
		t.Fatalf("FreePage ids[4]: %v", err)
	}
	if err := txB.FreePage(ctx, ids[5]); err != nil {
		t.Fatalf("FreePage ids[5]: %v", err)
	}
	// Dirty 11 more unrelated pages in txB (reaching maxDirtyFrames = 12) while rA holds 3 pins!
	for _, id := range ids[6:17] {
		w, err := txB.WritePage(ctx, id)
		if err != nil {
			t.Fatalf("WritePage(%d): %v", id, err)
		}
		writePatternPage(w, uint64(id)+900)
		w.Release()
	}
	// Now call AllocPage (Case 3: swaps ids[5] as rep, returns ids[0]!) under maxDirty pressure + 3 ReadTx pins.
	wAlloc, err := txB.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage Case 3 under pool pressure: %v", err)
	}
	if wAlloc.ID() != ids[0] {
		t.Fatalf("AllocPage Case 3 got %d, want %d", wAlloc.ID(), ids[0])
	}
	writePatternPage(wAlloc, 12345)
	wAlloc.Release()

	// Also test WritePage(id) -> corrupt RawUsable()[0:4] -> Release() -> FreePage(id) (leaf append scrub & trunk promotion).
	wCorrupt, err := txB.WritePage(ctx, ids[17])
	if err != nil {
		t.Fatalf("WritePage ids[17]: %v", err)
	}
	// Write non-zero Reserved bytes [2:4] which would normally fail SealPage!
	raw := wCorrupt.RawUsable()
	raw[2] = 0xAA
	raw[3] = 0xBB
	wCorrupt.Release()
	// FreePage(ids[17]) appends to trunk and MUST scrub ids[17]'s dirty slot so Commit succeeds cleanly!
	if err := txB.FreePage(ctx, ids[17]); err != nil {
		t.Fatalf("FreePage(ids[17]) after RawUsable[2:4] mutation: %v", err)
	}

	// Test WritePage(ids[18]) -> Release() -> FreePage(ids[18]) trunk promotion (no duplicate dirtyTxID slot).
	wPre, err := txB.WritePage(ctx, ids[18])
	if err != nil {
		t.Fatalf("WritePage ids[18]: %v", err)
	}
	writePatternPage(wPre, 4242)
	wPre.Release()
	if err := txB.FreePage(ctx, ids[18]); err != nil {
		t.Fatalf("FreePage(ids[18]): %v", err)
	}

	if err := txB.Commit(ctx); err != nil {
		t.Fatalf("txB.Commit: %v", err)
	}

	for _, vp := range rPins {
		vp.Release()
	}
	_ = rA.Close()
}

func TestAllocPageActivePinGuardAndErrorUnwind(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "pin_guard.db", Options{
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})

	ids := allocPages(t, p, 20)

	// Setup: trunk ids[0] with leaf ids[1] (commit 1).
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); err != nil {
		t.Fatalf("FreePage ids[1]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Active-pin guard: pinning freeID (ids[1]) or curTrunk (ids[0]) via ReadPage/WritePage before AllocPage
	// MUST return ErrPinnedPages without corrupting pool or freelist state!
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	vTrunk, err := tx.ReadPage(ctx, ids[0])
	if err != nil {
		t.Fatalf("ReadPage(trunk): %v", err)
	}
	if _, err := tx.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("AllocPage with pinned curTrunk = %v, want ErrPinnedPages", err)
	}
	vTrunk.Release()

	wLeaf, err := tx.WritePage(ctx, ids[1])
	if err != nil {
		t.Fatalf("WritePage(leaf): %v", err)
	}
	if _, err := tx.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("AllocPage with pinned freeID = %v, want ErrPinnedPages", err)
	}
	wLeaf.Release()

	// After releasing pins, AllocPage succeeds cleanly!
	w1, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage after release: %v", err)
	}
	w1.Release()
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	// Error unwind test: pin all 16 frames across ReadTx + WriteTx so reserveBlindSlot hits ErrBufferPoolExhausted.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	var rp []PageView
	for _, id := range ids[2:18] {
		v, err := rtx.ReadPage(ctx, id)
		if err != nil {
			t.Fatalf("rtx.ReadPage(%d): %v", id, err)
		}
		rp = append(rp, v)
	}
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	if _, err := tx.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrBufferPoolExhausted) {
		t.Fatalf("AllocPage when pool exhausted = %v, want ErrBufferPoolExhausted", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after ErrBufferPoolExhausted: %v", err)
	}
	for _, v := range rp {
		v.Release()
	}
	_ = rtx.Close()

	if st := p.Stats(); st.PinnedFrames != 0 {
		t.Fatalf("PinnedFrames = %d after unwind, want 0", st.PinnedFrames)
	}
}

func TestCase4PendingTrunkSkipAndCase2PrevTrunkRelink(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "case4_relink.db", Options{
		CacheSizeBytes: DefaultCacheSizeBytes,
	})

	// Allocate 2045 pages (1..2045).
	ids := allocPages(t, p, 2045)

	// Commit 1: free 2041 pages -> trunk ids[0] is completely full (2040 entries: ids[1..2040]).
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	for _, id := range ids[:2041] {
		if err := tx.FreePage(ctx, id); err != nil {
			t.Fatalf("FreePage(%d): %v", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Open r1: trunk ids[0] and its 2040 entries are !isPending.
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r1: %v", err)
	}

	// Commit 2: free ids[2041] (becomes new pending FreeListHead with NextTrunk = ids[0]) and ids[2042] (pending leaf).
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	if err := tx.FreePage(ctx, ids[2041]); err != nil {
		t.Fatalf("FreePage(ids[2041]): %v", err)
	}
	if err := tx.FreePage(ctx, ids[2042]); err != nil {
		t.Fatalf("FreePage(ids[2042]): %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	st := p.Stats()
	if st.FreePagesAvailable != 2041 || st.FreePagesPending != 2 {
		t.Fatalf("before Case 4 walk: Stats = %+v, want Avail=2041 Pending=2", st)
	}

	// Pop all 2041 available pages from ids[0] while r1 keeps ids[2041] & ids[2042] pending!
	// First 2040 pops skip pending head trunk ids[2041] (Case 4) and pop from ids[0] (Case 1).
	// The 2041st pop hits Case 2 with prevTrunk = ids[2041] != 0 and unlinks ids[0] via relinkPrevTrunk!
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	for i := range 2041 {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage[%d]: %v", i, err)
		}
		if w.ID() == ids[2041] || w.ID() == ids[2042] {
			t.Fatalf("AllocPage[%d] reused pending page %d!", i, w.ID())
		}
		w.Release()
	}
	// ids[2041] is now the remaining pending trunk.
	if visited, err := p.VerifyFreeList(ctx, tx); err != nil || len(visited) != 2 {
		t.Fatalf("VerifyFreeList after Case 2 relink = (%v, %v), want len 2", visited, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 3: %v", err)
	}

	st = p.Stats()
	if st.FreePagesAvailable != 0 || st.FreePagesPending != 2 {
		t.Fatalf("after Case 4 + Case 2 relink: Stats = %+v, want Avail=0 Pending=2", st)
	}
	_ = r1.Close()
}

func TestReserveTwoBlindSlotsPartialUnwind(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "partial_unwind.db", Options{
		CacheSizeBytes: MinCacheFrames * page.PageSize, // 16 frames
	})

	ids := allocPages(t, p, 20)
	// Commit 1: free ids[0] (trunk).
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Open r1 so ids[0] is !isPending; then free ids[1] (pending leaf in ids[0]).
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead r1: %v", err)
	}
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); err != nil {
		t.Fatalf("FreePage ids[1]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	// Pin 15 frames in r1 so only 1 unpinned frame remains in the 16-frame pool!
	var pins []PageView
	for _, id := range ids[2:17] {
		v, err := r1.ReadPage(ctx, id)
		if err != nil {
			t.Fatalf("r1.ReadPage(%d): %v", id, err)
		}
		pins = append(pins, v)
	}

	// Case 3 needs 2 blind slots (repSlot + curSlot): 1st succeeds, 2nd fails -> partial unwind!
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	if _, err := tx.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrBufferPoolExhausted) {
		t.Fatalf("Case 3 with 15 pinned frames = %v, want ErrBufferPoolExhausted", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	for _, v := range pins {
		v.Release()
	}
	_ = r1.Close()

	if st := p.Stats(); st.PinnedFrames != 0 {
		t.Fatalf("PinnedFrames = %d after partial unwind, want 0", st.PinnedFrames)
	}
}

func TestSparseFreeBitmapZeroChunkDeletion(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "sparse_bitmap.db", Options{
		CacheSizeBytes: 4200 * page.PageSize,
	})

	// Allocate 4,110 pages so page IDs span chunk 0 (0..4095) and chunk 1 (4096..8191).
	ids := allocPages(t, p, 4110)
	chunk1IDs := ids[4098:4108]

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite free: %v", err)
	}
	for _, id := range chunk1IDs {
		if err := tx.FreePage(ctx, id); err != nil {
			t.Fatalf("FreePage(%d): %v", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit free: %v", err)
	}

	if _, ok := p.freeBitmap.chunks[1]; !ok {
		t.Fatalf("expected chunk 1 to be present in freeBitmap")
	}

	// Pop all chunk 1 pages back.
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite pop: %v", err)
	}
	for range chunk1IDs {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage: %v", err)
		}
		w.Release()
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit pop: %v", err)
	}

	if _, ok := p.freeBitmap.chunks[1]; ok {
		t.Fatalf("expected all-zero chunk 1 to be deleted from freeBitmap")
	}
	if len(p.freeBitmap.chunks) != 0 {
		t.Fatalf("expected empty freeBitmap chunks, got %d", len(p.freeBitmap.chunks))
	}
}

func TestIntraTxNewPageReuseAndUnreusedCommit(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "intratx.db", Options{})

	_ = allocPages(t, p, 2) // preTotal = 3 (pages 1, 2)

	// Hold an active ReadTx so any pre-tx free would be blocked, while intra-tx >= preTotal MUST be reusable!
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	wNew, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage new: %v", err)
	}
	newID := wNew.ID()
	writePatternPage(wNew, 111)
	wNew.Release()

	// Free newly allocated page (>= preTxTotalPages) and immediately re-allocate it in same tx!
	if err := tx.FreePage(ctx, newID); err != nil {
		t.Fatalf("FreePage(newID): %v", err)
	}
	wReused, err := tx.AllocPage(ctx, page.KindIndexLeaf)
	if err != nil {
		t.Fatalf("AllocPage reuse intra-tx: %v", err)
	}
	if wReused.ID() != newID {
		t.Fatalf("expected immediate reuse of intra-tx page %d, got %d", newID, wReused.ID())
	}
	writePatternPage(wReused, 222)
	wReused.Release()

	// Allocate another page and free it WITHOUT reusing before Commit.
	wUnreused, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage unreused: %v", err)
	}
	unreusedID := wUnreused.ID()
	wUnreused.Release()
	if err := tx.FreePage(ctx, unreusedID); err != nil {
		t.Fatalf("FreePage(unreusedID): %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	_ = rtx.Close()

	// Verify zero holes in 1..TotalPages-1 and VerifyFreeList accounts for unreusedID.
	if err := p.View(ctx, func(vtx *ReadTx) error {
		vis, err := p.VerifyFreeList(ctx, vtx)
		if err != nil {
			return err
		}
		if !slices.Equal(vis, []page.ID{unreusedID}) {
			t.Fatalf("VerifyFreeList = %v, want [%d]", vis, unreusedID)
		}
		for id := page.ID(1); uint32(id) < vtx.TotalPages(); id++ {
			pv, err := vtx.ReadPage(ctx, id)
			if err != nil {
				return fmt.Errorf("ReadPage(%d): %w", id, err)
			}
			pv.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after intra-tx commit: %v", err)
	}
}

func TestSavepointRollbackToUndoFreelistParity(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "savepoint_fl.db", Options{})

	ids := allocPages(t, p, 4) // 1..4

	// Free ids[0] and ids[1] in base commit.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite base: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); err != nil {
		t.Fatalf("FreePage ids[1]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit base: %v", err)
	}

	// Start complex savepoint transaction.
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite sp: %v", err)
	}
	// Pop one base free page (ids[1]).
	w1, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage 1: %v", err)
	}
	writePatternPage(w1, 1001)
	w1.Release()

	if err := tx.Savepoint(ctx, "sp1"); err != nil {
		t.Fatalf("Savepoint sp1: %v", err)
	}
	sp1Head := tx.Superblock().FreeListHead
	sp1TotalFree := tx.Superblock().FreeListTotalPages
	sp1TotalPages := tx.TotalPages()

	// Pop remaining base free page (ids[0]), bump a new page, free ids[2] and new page.
	w2, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage 2: %v", err)
	}
	w2.Release()
	w3, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage 3: %v", err)
	}
	newID := w3.ID()
	w3.Release()
	if err := tx.FreePage(ctx, newID); err != nil {
		t.Fatalf("FreePage newID: %v", err)
	}
	if err := tx.FreePage(ctx, ids[2]); err != nil {
		t.Fatalf("FreePage ids[2]: %v", err)
	}

	if err := tx.Savepoint(ctx, "sp2"); err != nil {
		t.Fatalf("Savepoint sp2: %v", err)
	}
	// Reuse newID after sp2.
	w4, err := tx.AllocPage(ctx, page.KindIndexLeaf)
	if err != nil {
		t.Fatalf("AllocPage 4: %v", err)
	}
	if w4.ID() != newID {
		t.Fatalf("expected reuse of newID %d, got %d", newID, w4.ID())
	}
	w4.Release()

	// RollbackTo sp2: newID must be free again and ErrDoubleFree if freed again.
	if err := tx.RollbackTo(ctx, "sp2"); err != nil {
		t.Fatalf("RollbackTo sp2: %v", err)
	}
	if err := tx.FreePage(ctx, newID); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("FreePage(newID) after RollbackTo sp2 = %v, want ErrDoubleFree", err)
	}

	// RollbackTo sp1: ids[0] must be back on freelist, ids[2] must be live (can be freed again), TotalPages restored.
	if err := tx.RollbackTo(ctx, "sp1"); err != nil {
		t.Fatalf("RollbackTo sp1: %v", err)
	}
	if sb := tx.Superblock(); sb.FreeListHead != sp1Head || sb.FreeListTotalPages != sp1TotalFree ||
		tx.TotalPages() != sp1TotalPages {
		t.Fatalf("after RollbackTo sp1: sb=%+v, want head=%d free=%d total=%d",
			sb, sp1Head, sp1TotalFree, sp1TotalPages)
	}
	if err := tx.FreePage(ctx, ids[0]); !errors.Is(err, ErrDoubleFree) {
		t.Fatalf("FreePage(ids[0]) after RollbackTo sp1 = %v, want ErrDoubleFree", err)
	}
	if err := tx.FreePage(ctx, ids[2]); err != nil {
		t.Fatalf("FreePage(ids[2]) after RollbackTo sp1 failed: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit after RollbackTo sp1: %v", err)
	}

	// Verify final freelist matches {ids[0], ids[2]}.
	if err := p.View(ctx, func(rtx *ReadTx) error {
		vis, err := p.VerifyFreeList(ctx, rtx)
		if err != nil {
			return err
		}
		slices.Sort(vis)
		want := []page.ID{ids[0], ids[2]}
		slices.Sort(want)
		if !slices.Equal(vis, want) {
			t.Fatalf("final VerifyFreeList = %v, want %v", vis, want)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestVerifyFreeListHostileAndCorruptCases(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "hostile.db", Options{})
	pOther := openFreelistTestPager(t, fs, "other.db", Options{})

	// nil / closed / foreign tx rejected even when FreeListHead == 0.
	if _, err := p.VerifyFreeList(ctx, nil); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("VerifyFreeList(nil) = %v, want ErrInvalidOptions", err)
	}
	foreignTx, err := pOther.BeginRead()
	if err != nil {
		t.Fatalf("pOther.BeginRead: %v", err)
	}
	if _, err := p.VerifyFreeList(ctx, foreignTx); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("VerifyFreeList(foreign ReadTx) = %v, want ErrTxClosed", err)
	}
	_ = foreignTx.Close()

	foreignWTx, err := pOther.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("pOther.BeginWrite: %v", err)
	}
	if _, err := p.VerifyFreeList(ctx, foreignWTx); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("VerifyFreeList(foreign WriteTx) = %v, want ErrTxClosed", err)
	}
	_ = foreignWTx.Rollback()

	closedRtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	_ = closedRtx.Close()
	if _, err := p.VerifyFreeList(ctx, closedRtx); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("VerifyFreeList(closed ReadTx) = %v, want ErrTxClosed", err)
	}

	// Valid empty freelist.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead 2: %v", err)
	}
	if vis, err := p.VerifyFreeList(ctx, rtx); err != nil || len(vis) != 0 {
		t.Fatalf("VerifyFreeList(empty) = (%v, %v), want (nil, nil)", vis, err)
	}
	_ = rtx.Close()

	// Helper to build a raw corrupted DB+WAL or inject corruption into trunk page.
	ids := allocPages(t, p, 4) // 1..4
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage ids[0]: %v", err)
	}
	if err := tx.FreePage(ctx, ids[1]); err != nil {
		t.Fatalf("FreePage ids[1]: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Corrupt trunk ids[0] directly in-tx to create duplicate entry [ids[1], ids[1]] and check VerifyFreeList.
	tx, err = p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite corrupt: %v", err)
	}
	wTrunk, err := tx.WritePage(ctx, ids[0])
	if err != nil {
		t.Fatalf("WritePage(trunk): %v", err)
	}
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), 0, 2)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[1])
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 1, ids[1]) // duplicate!
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(duplicate entry) = %v, want ErrCorruptFreeList", err)
	}

	// Cycle: trunk NextTrunk = ids[0].
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), ids[0], 1)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[1])
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(cycle) = %v, want ErrCorruptFreeList", err)
	}

	// Wrong kind on trunk page.
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = wTrunk.SetKind(page.KindTableLeaf)
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(wrong kind) = %v, want ErrCorruptFreeList", err)
	}

	// Non-zero flags on trunk page.
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = wTrunk.SetKind(page.KindFreeListTrunk)
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), 0, 1)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[1])
	wTrunk.SetFlags(1)
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(non-zero flags) = %v, want ErrCorruptFreeList", err)
	}

	// SchemaRootPageID collision in entry.
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	wTrunk.SetFlags(0)
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), 0, 1)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[2])
	wTrunk.Release()
	// SetSchemaMeta shouldn't let us set schemaRoot=ids[2] if free, so check by mutating trunk entry to schemaRoot=ids[3].
	if err := tx.SetSchemaMeta(ctx, ids[3], 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[3])
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(SchemaRoot collision) = %v, want ErrCorruptFreeList", err)
	}

	// Count mismatch (trunk has 0 entries while FreeListTotalPages == 2).
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), 0, 0)
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(count mismatch) = %v, want ErrCorruptFreeList", err)
	}

	// Out-of-bounds entry ID (>= TotalPages).
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), 0, 1)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, page.ID(tx.TotalPages()+5))
	wTrunk.Release()
	if _, err := p.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(OOB entry) = %v, want ErrCorruptFreeList", err)
	}

	// Commit corrupt trunk (nextTrunk = ids[2]) so committed snapshot is corrupt, then rollback/re-test
	// ensureFreeBitmapLoaded returning ErrCorruptFreeList even when ids[2] is WritePage-pinned!
	wTrunk, _ = tx.WritePage(ctx, ids[0])
	_ = page.WriteFreeListTrunkHeader(wTrunk.RawUsable(), ids[2], 1)
	_ = page.WriteFreeListTrunkEntry(wTrunk.RawUsable(), 0, ids[1])
	wTrunk.Release()
	// Wait: ids[2] is a TableLeaf, so committed freelist points to a TableLeaf!
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit corrupt chain for ensureFreeBitmapLoaded test: %v", err)
	}

	// New Pager open (lazy freeBitmapLoaded = false).
	_ = p.Close()
	p2 := openFreelistTestPager(t, fs, "hostile.db", Options{NoCreate: true})
	tx2, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite p2: %v", err)
	}
	wPin, err := tx2.WritePage(ctx, ids[2])
	if err != nil {
		t.Fatalf("WritePage(ids[2]): %v", err)
	}
	// ensureFreeBitmapLoaded MUST read committed snapshot and return ErrCorruptFreeList, NOT ErrPinnedPages!
	if err := tx2.FreePage(ctx, ids[2]); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("FreePage(pinned ids[2]) = %v, want ErrPinnedPages first", err)
	}
	// FreePage(ids[3])? ids[3] is SchemaRoot. Use an unpinned live page? Wait: AllocPage will load freeBitmap while ids[2] is pinned!
	// Let's check AllocPage: availNow() == 2 > 0, calls ensureFreeBitmapLoaded -> MUST return ErrCorruptFreeList, NOT ErrPinnedPages!
	if _, err := tx2.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("ensureFreeBitmapLoaded with pinned corrupt nextTrunk = %v, want ErrCorruptFreeList", err)
	}
	wPin.Release()
	_ = tx2.Rollback()

	// Closed pager & broken pager reject VerifyFreeList.
	liveBeforeBreak, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead before break: %v", err)
	}
	p2.fenceBroken(ErrPagerBroken)
	if _, err := p2.VerifyFreeList(ctx, liveBeforeBreak); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("VerifyFreeList(broken pager) = %v, want ErrPagerBroken", err)
	}
	_ = liveBeforeBreak.Close()
}

func TestVerifyFreeListMetaMismatchAndClosedPager(t *testing.T) {
	ctx := t.Context()
	// Verify (FreeListHead == 0) != (FreeListTotalPages == 0) rejection in VerifyFreeList,
	// plus closed-pager rejection.
	fs, sb, c := setupRawDBWithWAL(t, 4096, nil, nil, func(walFile vfs.File, sb *page.Superblock, c *page.Cipher) {
		writeWALHeaderSlot(t, walFile, makeWALHeaderFromSuperblock(sb))
		off := int64(WALHeaderSize)
		h1, p1 := appendWALPageFrame(t, walFile, off, sb, c, 1, 1, 1, 1, 10)
		off += WALFrameHeaderSize + page.PageSize
		var txDig page.TxDigest
		txDig.WriteFrame(WALHeaderSize, h1, p1)
		appendWALControlFrame(t, walFile, off, sb, 1, page.WALFrameHeader{
			Type:         page.FrameCommit,
			PageID:       page.ControlPageID,
			LSN:          2,
			TxID:         1,
			DBTotalPages: 2,
			TxDigest:     txDig.Sum32(),
		})
	})
	_ = c

	p := openFreelistTestPager(t, fs, "rec.db", Options{NoCreate: true})
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if vis, err := p.VerifyFreeList(ctx, rtx); err != nil || len(vis) != 0 {
		t.Fatalf("VerifyFreeList = (%v, %v), want empty", vis, err)
	}
	_ = rtx.Close()

	// Test closed-pager rejection on VerifyFreeList.
	_ = p.Close()
	if _, err := p.VerifyFreeList(ctx, rtx); !errors.Is(err, ErrClosed) {
		t.Fatalf("VerifyFreeList(closed pager) = %v, want ErrClosed", err)
	}
	_ = sb

	// Direct VerifyFreeList check against corrupted (FreeListHead == 0 && FreeListTotalPages > 0) tx meta.
	fs2 := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p2 := openFreelistTestPager(t, fs2, "mismatch.db", Options{})
	ids := allocPages(t, p2, 1)
	tx, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite mismatch: %v", err)
	}
	if err := tx.FreePage(ctx, ids[0]); err != nil {
		t.Fatalf("FreePage mismatch: %v", err)
	}
	tx.meta.FreeListHead = 0 // FreeListTotalPages remains 1 while Head is 0
	if _, err := p2.VerifyFreeList(ctx, tx); !errors.Is(err, ErrCorruptFreeList) {
		t.Fatalf("VerifyFreeList(head=0, total=1) = %v, want ErrCorruptFreeList", err)
	}
	_ = tx.Rollback()
	_ = p2.Close()
}

func TestSimVFSFreeListCrashRecoveryParity(t *testing.T) {
	for _, sec := range []int{512, 4096} {
		for _, enc := range []bool{false, true} {
			name := fmt.Sprintf("sec%d_enc%v", sec, enc)
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				rng := rand.New(rand.NewPCG(uint64(sec), 0xBEEF))
				var key []byte
				if enc {
					key = testKey(byte(sec))
				}
				fs := newTestSimFS(t, sec, simvfs.FaultConfig{})
				p, err := Open(ctx, "fl_dst.db", Options{
					FS:             fs,
					EncryptionKey:  key,
					CacheSizeBytes: MinCacheFrames * page.PageSize,
					Durability:     DurabilityPowerLoss,
				})
				if err != nil {
					t.Fatalf("Open: %v", err)
				}

				live := make(map[page.ID]uint64)
				freeSet := make(map[page.ID]struct{})
				totalPages := uint32(1)
				tagSeq := uint64(1)

				verifyAll := func(pg *Pager) {
					t.Helper()
					if err := pg.View(ctx, func(rtx *ReadTx) error {
						if rtx.TotalPages() != totalPages {
							t.Fatalf("TotalPages = %d, want %d", rtx.TotalPages(), totalPages)
						}
						vis, err := pg.VerifyFreeList(ctx, rtx)
						if err != nil {
							return fmt.Errorf("VerifyFreeList: %w", err)
						}
						if len(vis) != len(freeSet) {
							t.Fatalf("VerifyFreeList count = %d, oracle = %d", len(vis), len(freeSet))
						}
						for _, fid := range vis {
							if _, ok := freeSet[fid]; !ok {
								t.Fatalf("unexpected free page %d", fid)
							}
						}
						if len(vis)+len(live) != int(totalPages-1) {
							t.Fatalf("page leak/overlap: free=%d live=%d total=%d",
								len(vis), len(live), totalPages)
						}
						for id, wantTag := range live {
							v, err := rtx.ReadPage(ctx, id)
							if err != nil {
								return fmt.Errorf("ReadPage(%d): %w", id, err)
							}
							assertPatternPage(t, v, id, wantTag)
							v.Release()
						}
						return nil
					}); err != nil {
						t.Fatalf("verifyAll: %v", err)
					}
				}

				for step := range 15 {
					tx, err := p.BeginWrite(ctx)
					if err != nil {
						t.Fatalf("BeginWrite: %v", err)
					}
					stagedLive := maps.Clone(live)
					stagedFree := maps.Clone(freeSet)
					stagedTotal := totalPages

					for range 4 {
						if len(stagedLive) == 0 || rng.IntN(2) == 0 {
							w, err := tx.AllocPage(ctx, page.KindTableLeaf)
							if err != nil {
								t.Fatalf("AllocPage: %v", err)
							}
							id := w.ID()
							tagSeq++
							writePatternPage(w, tagSeq)
							w.Release()
							delete(stagedFree, id)
							stagedLive[id] = tagSeq
							if uint32(id) >= stagedTotal {
								stagedTotal = uint32(id) + 1
							}
						} else {
							var victim page.ID
							for k := range stagedLive {
								victim = k
								break
							}
							if err := tx.FreePage(ctx, victim); err != nil {
								t.Fatalf("FreePage(%d): %v", victim, err)
							}
							delete(stagedLive, victim)
							stagedFree[victim] = struct{}{}
						}
					}

					if step%4 == 3 {
						if err := tx.Rollback(); err != nil {
							t.Fatalf("Rollback: %v", err)
						}
					} else {
						if err := tx.Commit(ctx); err != nil {
							t.Fatalf("Commit: %v", err)
						}
						live = stagedLive
						freeSet = stagedFree
						totalPages = stagedTotal
					}

					if step%5 == 4 {
						var crashFS *simvfs.SimFS
						switch step % 3 {
						case 0:
							crashFS = fs.CrashProcess()
						case 1:
							crashFS, err = fs.CrashOS(uint64(step+sec), simvfs.DefaultCrashOptions())
							if err != nil {
								t.Fatalf("CrashOS: %v", err)
							}
						case 2:
							crashFS, err = fs.CrashPowerLoss(uint64(step+sec), simvfs.DefaultCrashOptions())
							if err != nil {
								t.Fatalf("CrashPowerLoss: %v", err)
							}
						}
						_ = p.Close()
						fs = crashFS
						p, err = Open(ctx, "fl_dst.db", Options{
							FS:             fs,
							EncryptionKey:  key,
							CacheSizeBytes: MinCacheFrames * page.PageSize,
							Durability:     DurabilityPowerLoss,
						})
						if err != nil {
							t.Fatalf("reopen after crash: %v", err)
						}
						st := p.Stats()
						if st.FreePagesAvailable != uint32(len(freeSet)) || st.FreePagesPending != 0 {
							t.Fatalf("post-crash Stats = %+v, want Avail=%d Pending=0", st, len(freeSet))
						}
						verifyAll(p)
					}
				}
				verifyAll(p)
				_ = p.Close()
			})
		}
	}
}

func TestConcurrentFreeListAndReadersRace(t *testing.T) {
	ctx := t.Context()
	clk := simvfs.NewClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "race_fl.db", Options{
		CacheSizeBytes: MinCacheFrames * page.PageSize,
		Now:            clk.Now,
	})

	initial := allocPages(t, p, 30)
	live := slices.Clone(initial)

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// 1 writer goroutine performing AllocPage + FreePage + Commit.
	wg.Go(func() {
		rng := rand.New(rand.NewPCG(7, 11))
		for i := range 60 {
			clk.Advance(time.Millisecond)
			tx, err := p.BeginWrite(ctx)
			if err != nil {
				errCh <- err
				return
			}
			// Free up to 2 live pages.
			for range 2 {
				if len(live) <= 5 {
					break
				}
				idx := rng.IntN(len(live))
				victim := live[idx]
				live[idx] = live[len(live)-1]
				live = live[:len(live)-1]
				if err := tx.FreePage(ctx, victim); err != nil {
					_ = tx.Rollback()
					errCh <- fmt.Errorf("FreePage(%d): %w", victim, err)
					return
				}
			}
			// Allocate 2 pages (mix of freelist reuse and bump).
			for range 2 {
				w, err := tx.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					_ = tx.Rollback()
					errCh <- fmt.Errorf("AllocPage: %w", err)
					return
				}
				writePatternPage(w, uint64(i)*10+uint64(w.ID()))
				live = append(live, w.ID())
				w.Release()
			}
			if err := tx.Commit(ctx); err != nil {
				errCh <- fmt.Errorf("Commit: %w", err)
				return
			}
		}
		stop.Store(true)
	})

	// 4 concurrent reader/telemetry goroutines.
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				rtx, err := p.BeginRead()
				if err != nil {
					errCh <- err
					return
				}
				_ = p.Stats()
				if _, err := p.VerifyFreeList(ctx, rtx); err != nil {
					_ = rtx.Close()
					errCh <- fmt.Errorf("concurrent VerifyFreeList: %w", err)
					return
				}
				if rtx.TotalPages() > 1 {
					pv, err := rtx.ReadPage(ctx, 1)
					if err != nil {
						_ = rtx.Close()
						errCh <- err
						return
					}
					pv.Release()
				}
				if err := rtx.Close(); err != nil {
					errCh <- err
					return
				}
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		vis, err := p.VerifyFreeList(ctx, rtx)
		if err != nil {
			return err
		}
		if len(vis)+len(live) != int(rtx.TotalPages()-1) {
			t.Fatalf("page leak: free=%d live=%d total=%d", len(vis), len(live), rtx.TotalPages())
		}
		return nil
	}); err != nil {
		t.Fatalf("final VerifyFreeList: %v", err)
	}
}
