package pager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs/simvfs"
)

func TestSavepointDeferredFlushAndEncryptedNonceLinear(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_enc.db", Options{FS: fs, EncryptionKey: testKey(33)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	stStart := p.Stats()
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	const steps = 40
	ids := make([]page.ID, 0, steps)
	for i := range steps {
		if spErr := tx.Savepoint(ctx, "stmt"); spErr != nil {
			t.Fatalf("Savepoint %d: %v", i, spErr)
		}
		w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			t.Fatalf("AllocPage %d: %v", i, aErr)
		}
		id := w.ID()
		writePatternPage(w, uint64(5000+i))
		w.Release()
		ids = append(ids, id)
		if relErr := tx.ReleaseSavepoint("stmt"); relErr != nil {
			t.Fatalf("ReleaseSavepoint %d: %v", i, relErr)
		}
	}

	// Deferred-flush savepoints must not seal or write WAL frames before Commit when pool has room.
	stMid := p.Stats()
	if stMid.WALSizeBytes != WALHeaderSize {
		t.Fatalf("WALSizeBytes before Commit = %d, want %d (deferred flush)", stMid.WALSizeBytes, WALHeaderSize)
	}
	if stMid.EncryptedPageWrites != stStart.EncryptedPageWrites {
		t.Fatalf("EncryptedPageWrites delta before Commit = %d, want 0",
			stMid.EncryptedPageWrites-stStart.EncryptedPageWrites)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	stEnd := p.Stats()
	// Should be linear O(N) encryptions (~steps + Page0), never O(N^2) (~steps*(steps+1)/2).
	if delta := stEnd.EncryptedPageWrites - stStart.EncryptedPageWrites; delta > uint64(steps+4) {
		t.Fatalf("EncryptedPageWrites delta = %d, want <= %d (O(N), not O(N^2))", delta, steps+4)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p2, err := Open(ctx, "sp_enc.db", Options{FS: fs, EncryptionKey: testKey(33)})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if err := p2.View(ctx, func(rtx *ReadTx) error {
		for i, id := range ids {
			v, rErr := rtx.ReadPage(ctx, id)
			if rErr != nil {
				return rErr
			}
			assertPatternPage(t, v, id, uint64(5000+i))
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after reopen: %v", err)
	}
}

func TestSavepointNestedPromotionAndFreePageRollback(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_nested.db", Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Seed 2 committed pages.
	var id1, id2 page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w1, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		id1 = w1.ID()
		writePatternPage(w1, 101)
		w1.Release()

		w2, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		id2 = w2.ID()
		writePatternPage(w2, 202)
		w2.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	// Dirty both pages BEFORE sp1.
	w1, err := tx.WritePage(ctx, id1)
	if err != nil {
		t.Fatalf("WritePage id1: %v", err)
	}
	writePatternPage(w1, 111)
	w1.Release()

	w2, err := tx.WritePage(ctx, id2)
	if err != nil {
		t.Fatalf("WritePage id2: %v", err)
	}
	writePatternPage(w2, 222)
	w2.Release()

	if err := tx.Savepoint(ctx, "sp1"); err != nil {
		t.Fatalf("Savepoint sp1: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp2"); err != nil {
		t.Fatalf("Savepoint sp2: %v", err)
	}

	// Inside sp2: modify pre-savepoint dirty id1, FreePage(pre-savepoint dirty id2), allocate new id3.
	w1b, err := tx.WritePage(ctx, id1)
	if err != nil {
		t.Fatalf("WritePage id1 in sp2: %v", err)
	}
	writePatternPage(w1b, 999)
	w1b.Release()

	if err := tx.FreePage(ctx, id2); err != nil {
		t.Fatalf("FreePage id2 in sp2: %v", err)
	}
	w3, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage id3 in sp2: %v", err)
	}
	writePatternPage(w3, 333)
	w3.Release()

	// Release sp2 -> must promote beforeImages of id1 & id2 into sp1!
	if err := tx.ReleaseSavepoint("sp2"); err != nil {
		t.Fatalf("ReleaseSavepoint sp2: %v", err)
	}

	// Mutate id1 again directly inside sp1, then RollbackTo(sp1).
	w1c, err := tx.WritePage(ctx, id1)
	if err != nil {
		t.Fatalf("WritePage id1 in sp1: %v", err)
	}
	writePatternPage(w1c, 888)
	w1c.Release()

	if err := tx.RollbackTo(ctx, "sp1"); err != nil {
		t.Fatalf("RollbackTo sp1: %v", err)
	}

	// Both pre-sp1 dirty pages must retain their 111 and 222 values!
	v1, err := tx.ReadPage(ctx, id1)
	if err != nil {
		t.Fatalf("ReadPage id1: %v", err)
	}
	assertPatternPage(t, v1, id1, 111)
	v1.Release()

	v2, err := tx.ReadPage(ctx, id2)
	if err != nil {
		t.Fatalf("ReadPage id2: %v", err)
	}
	assertPatternPage(t, v2, id2, 222)
	v2.Release()

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		vr1, err := rtx.ReadPage(ctx, id1)
		if err != nil {
			return err
		}
		assertPatternPage(t, vr1, id1, 111)
		vr1.Release()

		vr2, err := rtx.ReadPage(ctx, id2)
		if err != nil {
			return err
		}
		assertPatternPage(t, vr2, id2, 222)
		vr2.Release()
		return nil
	}); err != nil {
		t.Fatalf("View post-commit: %v", err)
	}
}

func TestSavepointSpillEvictUnderPressureAndRollback(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_pressure.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Seed initial page p1 and second page p2.
	var p1, p2 page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w1, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		p1 = w1.ID()
		writePatternPage(w1, 10)
		w1.Release()

		w2, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		p2 = w2.ID()
		writePatternPage(w2, 20)
		w2.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	// Dirty both p1 and p2 BEFORE savepoint "sp".
	w1, err := tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage p1: %v", err)
	}
	writePatternPage(w1, 1111)
	w1.Release()

	w2, err := tx.WritePage(ctx, p2)
	if err != nil {
		t.Fatalf("WritePage p2: %v", err)
	}
	writePatternPage(w2, 2222)
	w2.Release()

	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint sp: %v", err)
	}

	// Modify p1 inside sp, leave p2 untouched in sp, then force > MinCacheFrames allocations
	// so both p1 and p2 are spilled to WAL and evicted from the 16-frame pool during sp!
	w1b, err := tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage p1 in sp: %v", err)
	}
	writePatternPage(w1b, 9999)
	w1b.Release()

	for i := range 24 {
		wa, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("pressure AllocPage %d: %v", i, err)
		}
		writePatternPage(wa, uint64(3000+i))
		wa.Release()
	}

	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo sp: %v", err)
	}

	v1, err := tx.ReadPage(ctx, p1)
	if err != nil {
		t.Fatalf("ReadPage p1: %v", err)
	}
	assertPatternPage(t, v1, p1, 1111)
	v1.Release()

	v2, err := tx.ReadPage(ctx, p2)
	if err != nil {
		t.Fatalf("ReadPage p2: %v", err)
	}
	assertPatternPage(t, v2, p2, 2222)
	v2.Release()

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		vr1, err := rtx.ReadPage(ctx, p1)
		if err != nil {
			return err
		}
		assertPatternPage(t, vr1, p1, 1111)
		vr1.Release()

		vr2, err := rtx.ReadPage(ctx, p2)
		if err != nil {
			return err
		}
		assertPatternPage(t, vr2, p2, 2222)
		vr2.Release()
		return nil
	}); err != nil {
		t.Fatalf("View post-commit: %v", err)
	}
}

func TestGroupCommitDeferredSavepointIsolationAndRace(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "gc_sp.db", Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	var sharedID page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		sharedID = w.ID()
		writePatternPage(w, 1)
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Block leader briefly so all 3 callbacks join one group-commit batch.
	p.writeSem <- struct{}{}
	var wg sync.WaitGroup
	errs := make([]error, 3)

	wg.Go(func() {
		errs[0] = p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, sharedID)
			if err != nil {
				return err
			}
			writePatternPage(w, 777)
			w.Release()
			return nil
		})
	})
	waitBatchQueued(t, p, 0)
	wg.Go(func() {
		errs[1] = p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, sharedID)
			if err != nil {
				return err
			}
			writePatternPage(w, 666)
			w.Release()
			return errors.New("abort cb2")
		})
	})
	waitBatchQueued(t, p, 1)
	var extraID page.ID
	wg.Go(func() {
		errs[2] = p.Update(ctx, func(rw PageReadWriter) error {
			wa, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			extraID = wa.ID()
			writePatternPage(wa, 888)
			wa.Release()
			return nil
		})
	})
	waitBatchQueued(t, p, 2)
	<-p.writeSem
	wg.Wait()

	if errs[0] != nil || errs[1] == nil || errs[2] != nil {
		t.Fatalf("unexpected errs = %v, want [nil, err, nil]", errs)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		v1, err := rtx.ReadPage(ctx, sharedID)
		if err != nil {
			return err
		}
		assertPatternPage(t, v1, sharedID, 777)
		v1.Release()

		v2, err := rtx.ReadPage(ctx, extraID)
		if err != nil {
			return err
		}
		assertPatternPage(t, v2, extraID, 888)
		v2.Release()
		return nil
	}); err != nil {
		t.Fatalf("View post-batch: %v", err)
	}
}

func TestSavepointThreeLevelNestedPromoteEarliestAndDoubleRollback(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_3level.db", Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	var p1 page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		p1 = w.ID()
		writePatternPage(w, 1)
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	// Dirty p1 with V0=100 before sp0.
	w, err := tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage V0: %v", err)
	}
	writePatternPage(w, 100)
	w.Release()

	if err := tx.Savepoint(ctx, "sp0"); err != nil {
		t.Fatalf("Savepoint sp0: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp1"); err != nil {
		t.Fatalf("Savepoint sp1: %v", err)
	}

	// Mutate p1 to V1=200 inside sp1.
	w, err = tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage V1: %v", err)
	}
	writePatternPage(w, 200)
	w.Release()

	if err := tx.Savepoint(ctx, "sp2"); err != nil {
		t.Fatalf("Savepoint sp2: %v", err)
	}

	// Mutate p1 to V2=300 inside sp2.
	w, err = tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage V2: %v", err)
	}
	writePatternPage(w, 300)
	w.Release()

	// Release sp1 (skipping sp2): must promote earliest V0=100 into sp0, NOT V1=200.
	if err := tx.ReleaseSavepoint("sp1"); err != nil {
		t.Fatalf("ReleaseSavepoint sp1: %v", err)
	}

	// Double RollbackTo("sp0") test while sp0 stays open.
	if err := tx.RollbackTo(ctx, "sp0"); err != nil {
		t.Fatalf("RollbackTo#1 sp0: %v", err)
	}
	v, err := tx.ReadPage(ctx, p1)
	if err != nil {
		t.Fatalf("ReadPage after RollbackTo#1: %v", err)
	}
	assertPatternPage(t, v, p1, 100)
	v.Release()

	w, err = tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage after RollbackTo#1: %v", err)
	}
	writePatternPage(w, 400)
	w.Release()

	if err := tx.RollbackTo(ctx, "sp0"); err != nil {
		t.Fatalf("RollbackTo#2 sp0: %v", err)
	}
	v, err = tx.ReadPage(ctx, p1)
	if err != nil {
		t.Fatalf("ReadPage after RollbackTo#2: %v", err)
	}
	assertPatternPage(t, v, p1, 100)
	v.Release()

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestSavepointRollbackRestoreDirtyTriggersSpill(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_restore_spill.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize, // maxDirtyFrames = 12
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Allocate 20 pages (> MinCacheFrames=16) before savepoint so pages are both spilled and evicted.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	const count = 20
	ids := make([]page.ID, count)
	for i := range count {
		w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			t.Fatalf("AllocPage %d: %v", i, aErr)
		}
		ids[i] = w.ID()
		writePatternPage(w, uint64(1000+i))
		w.Release()
	}

	// Modify all 20 pages a second time BEFORE sp so spilled WAL frames hold 1000+i
	// while newer dirty RAM holds 2000+i; then modify inside sp to 9000+i so RollbackTo
	// triggers spills during restoreDirtySlot.
	for i, id := range ids {
		w, wErr := tx.WritePage(ctx, id)
		if wErr != nil {
			t.Fatalf("WritePage pre-sp %d: %v", i, wErr)
		}
		writePatternPage(w, uint64(2000+i))
		w.Release()
	}

	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint sp: %v", err)
	}

	for i, id := range ids {
		w, wErr := tx.WritePage(ctx, id)
		if wErr != nil {
			t.Fatalf("WritePage in sp %d: %v", i, wErr)
		}
		writePatternPage(w, uint64(9000+i))
		w.Release()
	}

	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo sp: %v", err)
	}
	if err := tx.ReleaseSavepoint("sp"); err != nil {
		t.Fatalf("ReleaseSavepoint sp: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p2, err := Open(ctx, "sp_restore_spill.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if err := p2.View(ctx, func(rtx *ReadTx) error {
		for i, id := range ids {
			v, rErr := rtx.ReadPage(ctx, id)
			if rErr != nil {
				return rErr
			}
			assertPatternPage(t, v, id, uint64(2000+i))
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after reopen: %v", err)
	}
}

func TestFreePageBeforeImageErrorLeavesTrunkIntact(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "free_err.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Seed a freelist trunk (pFree1 + pFree2), target page, and 24 scratch pages so WritePage
	// evicts pTarget without consuming the freelist trunk.
	var pFree1, pFree2, pTarget page.ID
	scratch := make([]page.ID, 24)
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w1, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		pFree1 = w1.ID()
		w1.Release()

		w2, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		pFree2 = w2.ID()
		w2.Release()

		w3, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		pTarget = w3.ID()
		writePatternPage(w3, 42)
		w3.Release()

		for i := range scratch {
			ws, sErr := rw.AllocPage(ctx, page.KindTableLeaf)
			if sErr != nil {
				return sErr
			}
			scratch[i] = ws.ID()
			ws.Release()
		}
		if err := rw.FreePage(ctx, pFree1); err != nil {
			return err
		}
		return rw.FreePage(ctx, pFree2)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	// Dirty pTarget before savepoint, then spill+evict pTarget using WritePage on scratch pages.
	wt, err := tx.WritePage(ctx, pTarget)
	if err != nil {
		t.Fatalf("WritePage pTarget: %v", err)
	}
	writePatternPage(wt, 84)
	wt.Release()

	for i, sid := range scratch {
		ws, sErr := tx.WritePage(ctx, sid)
		if sErr != nil {
			t.Fatalf("WritePage scratch %d: %v", i, sErr)
		}
		ws.Release()
	}

	if err := tx.flushWALBuffer(); err != nil {
		t.Fatalf("flushWALBuffer: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}

	// Pin trunk head into buffer pool so ReadPage(trunk) hits RAM and FreePage proceeds
	// to ensureBeforeImage(pTarget), which must read pTarget from WAL!
	vTrunk, err := tx.ReadPage(ctx, tx.meta.FreeListHead)
	if err != nil {
		t.Fatalf("ReadPage trunk: %v", err)
	}
	vTrunk.Release()

	// WritePage(trunk) hits RAM too, while ReadPage(pTarget) misses pool and reads WAL -> fault!
	if tx.pager.pool.hasDirtySlot(tx.id, pTarget) {
		t.Fatalf("expected pTarget to be evicted from pool before FaultConfig")
	}
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterReads: 1})
	if err := tx.FreePage(ctx, pTarget); err == nil {
		t.Fatalf("expected FreePage error when WAL read fails")
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})

	if _, err := p.VerifyFreeList(ctx, tx); err != nil {
		t.Fatalf("VerifyFreeList corrupted after failed FreePage: %v", err)
	}
	_ = tx.Rollback()
}

func TestWALWriteBufferCoalescesSequentialWritesAndRollback(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "wal_batch.db", Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	m0 := fs.Metrics()
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	const nPages = 20
	ids := make([]page.ID, nPages)
	for i := range nPages {
		w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			t.Fatalf("AllocPage %d: %v", i, aErr)
		}
		ids[i] = w.ID()
		writePatternPage(w, uint64(7000+i))
		w.Release()
	}

	// Test savepoint partial spill/rollback trimming inside WAL buffer too.
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	wExtra, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage extra: %v", err)
	}
	writePatternPage(wExtra, 99999)
	wExtra.Release()
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo: %v", err)
	}

	// Verify >256 KiB multi-batch spillover flushes across a large commit.
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	writes := fs.Metrics().Writes - m0.Writes
	// 20 dirty pages + FrameCommit (~165 KiB < 256 KiB) must coalesce into <= 2 Writes (ideally 1).
	if writes > 3 {
		t.Fatalf("coalesced Commit Writes = %d, want <= 3 for %d pages", writes, nPages)
	}

	// Exercise >256 KiB multi-batch WAL buffer overflow across 40 allocated pages.
	txLarge, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite txLarge: %v", err)
	}
	extraIDs := make([]page.ID, 40)
	for i := range 40 {
		wa, aErr := txLarge.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			t.Fatalf("AllocPage large %d: %v", i, aErr)
		}
		extraIDs[i] = wa.ID()
		writePatternPage(wa, uint64(8000+i))
		wa.Release()
	}
	// Alloc 40 pages to force a >256 KiB buffer overflow flush prior to Commit.
	if err := txLarge.Commit(ctx); err != nil {
		t.Fatalf("Commit txLarge: %v", err)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p2, err := Open(ctx, "wal_batch.db", Options{FS: fs})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if err := p2.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != uint32(nPages+len(extraIDs)+1) {
			return errors.New("unexpected TotalPages after Commit")
		}
		for i, id := range ids {
			v, rErr := rtx.ReadPage(ctx, id)
			if rErr != nil {
				return rErr
			}
			assertPatternPage(t, v, id, uint64(7000+i))
			v.Release()
		}
		for i, id := range extraIDs {
			v, rErr := rtx.ReadPage(ctx, id)
			if rErr != nil {
				return rErr
			}
			assertPatternPage(t, v, id, uint64(8000+i))
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after reopen: %v", err)
	}
}

func TestWALWriteBufferFlushErrorPreservesPreSavepointFramesAndReusesSlot(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "wal_err_recover.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize, // maxDirtyFrames = 12
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// 1. Seed 18 pages before savepoint in a 16-frame pool so 6+ pages spill into walWriteBuf
	// AND modify a spilled page before savepoint (triggers inPlaceSlotReuses inside walWriteBuf!).
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	preIDs := make([]page.ID, 18)
	for i := range 18 {
		w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			t.Fatalf("AllocPage pre %d: %v", i, aErr)
		}
		preIDs[i] = w.ID()
		writePatternPage(w, uint64(100+i))
		w.Release()
	}
	// Dirty preIDs[0] again before savepoint to force spill & later in-place reuse inside walWriteBuf.
	for round := range 2 {
		for i, id := range preIDs {
			w, wErr := tx.WritePage(ctx, id)
			if wErr != nil {
				t.Fatalf("WritePage round %d page %d: %v", round, i, wErr)
			}
			writePatternPage(w, uint64(1000*(round+1)+i))
			w.Release()
		}
	}
	if st := p.Stats(); st.InPlaceSlotReuses == 0 {
		t.Fatalf("expected InPlaceSlotReuses > 0 inside walWriteBuf, got 0")
	}

	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint sp: %v", err)
	}

	// 2. Inject a WriteAt fault on the next WriteAt so overflowing walWriteBatchBytes inside sp fails!
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterWrites: 1})
	sawErr := false
	for i := range 50 {
		w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
		if aErr != nil {
			sawErr = true
			break
		}
		writePatternPage(w, uint64(9000+i))
		w.Release()
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	if !sawErr {
		t.Fatalf("expected WAL buffer overflow WriteAt error inside savepoint")
	}

	// 3. RollbackTo(sp), Commit, close, and reopen: all 18 pre-sp pages must survive intact!
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo sp: %v", err)
	}
	if err := tx.ReleaseSavepoint("sp"); err != nil {
		t.Fatalf("ReleaseSavepoint sp: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p2, err := Open(ctx, "wal_err_recover.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if err := p2.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != 19 {
			return errors.New("unexpected TotalPages after Commit")
		}
		for i, id := range preIDs {
			v, rErr := rtx.ReadPage(ctx, id)
			if rErr != nil {
				return rErr
			}
			assertPatternPage(t, v, id, uint64(2000+i))
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after reopen: %v", err)
	}
}

type cancelAfterFirstErrCtx struct {
	context.Context
	calls atomic.Int32
}

func (c *cancelAfterFirstErrCtx) Err() error {
	if c.calls.Add(1) > 2 {
		return context.Canceled
	}
	return nil
}

func TestSavepointRollbackCancelSafetyNestedOpenAndReloadFault(t *testing.T) {
	ctx := t.Context()

	t.Run("nested_open_savepoints_revert_pre_and_post_outer", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p, err := Open(ctx, "sp_nested_open.db", Options{
			FS:             fs,
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = p.Close() }()

		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage p1: %v", err)
		}
		p1 := w.ID()
		writePatternPage(w, 10)
		w.Release()

		if err := tx.Savepoint(ctx, "sp1"); err != nil {
			t.Fatalf("Savepoint sp1: %v", err)
		}
		// Mutate pre-sp1 page p1 -> 20 inside sp1.
		w, err = tx.WritePage(ctx, p1)
		if err != nil {
			t.Fatalf("WritePage p1=20: %v", err)
		}
		writePatternPage(w, 20)
		w.Release()

		// Create post-sp1 page p2 inside sp1.
		w, err = tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage p2: %v", err)
		}
		p2 := w.ID()
		writePatternPage(w, 200)
		w.Release()

		// Open sp2 WITHOUT releasing it, then mutate BOTH p1 -> 30 and p2 -> 300.
		if err := tx.Savepoint(ctx, "sp2"); err != nil {
			t.Fatalf("Savepoint sp2: %v", err)
		}
		w, err = tx.WritePage(ctx, p1)
		if err != nil {
			t.Fatalf("WritePage p1=30: %v", err)
		}
		writePatternPage(w, 30)
		w.Release()
		w, err = tx.WritePage(ctx, p2)
		if err != nil {
			t.Fatalf("WritePage p2=300: %v", err)
		}
		writePatternPage(w, 300)
		w.Release()

		// Roll back directly to sp1: p1 must revert to 10 (earliest), p2 must be discarded.
		if err := tx.RollbackTo(ctx, "sp1"); err != nil {
			t.Fatalf("RollbackTo sp1: %v", err)
		}
		v, err := tx.ReadPage(ctx, p1)
		if err != nil {
			t.Fatalf("ReadPage p1: %v", err)
		}
		assertPatternPage(t, v, p1, 10)
		v.Release()
		if uint32(p2) < tx.TotalPages() {
			t.Fatalf("expected p2 (%d) discarded (TotalPages=%d)", p2, tx.TotalPages())
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	})

	t.Run("step2_reload_io_fault_fences_broken_and_cleans_up", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p, err := Open(ctx, "sp_reload_fault.db", Options{
			FS:             fs,
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = p.Close() }()

		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		const n = 10
		for i := range n {
			w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
			if aErr != nil {
				t.Fatalf("AllocPage %d: %v", i, aErr)
			}
			writePatternPage(w, uint64(500+i))
			w.Release()
		}
		if err := tx.Savepoint(ctx, "sp"); err != nil {
			t.Fatalf("Savepoint sp: %v", err)
		}
		// Allocate enough pages inside sp to spill pre-sp dirty pages to WAL on disk and evict them.
		for i := range 45 {
			w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
			if aErr != nil {
				t.Fatalf("AllocPage post-sp %d: %v", i, aErr)
			}
			writePatternPage(w, uint64(800+i))
			w.Release()
		}
		_ = fs.SetFaults(simvfs.FaultConfig{FailAfterReads: 1})
		rbErr := tx.RollbackTo(ctx, "sp")
		_ = fs.SetFaults(simvfs.FaultConfig{})
		if !errors.Is(rbErr, ErrPagerBroken) {
			t.Fatalf("RollbackTo Step 2 read fault = %v, want ErrPagerBroken", rbErr)
		}
		if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrPagerBroken) {
			t.Fatalf("BeginWrite after broken fence = %v, want ErrPagerBroken", err)
		}
	})

	t.Run("step2_and_step6_ignore_ctx_cancel_after_entry", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p, err := Open(ctx, "sp_nocancel.db", Options{
			FS:             fs,
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = p.Close() }()

		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		for i := range 10 {
			w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
			if aErr != nil {
				t.Fatalf("AllocPage %d: %v", i, aErr)
			}
			writePatternPage(w, uint64(100+i))
			w.Release()
		}
		if err := tx.Savepoint(ctx, "sp"); err != nil {
			t.Fatalf("Savepoint: %v", err)
		}
		for i := range 45 {
			w, aErr := tx.AllocPage(ctx, page.KindTableLeaf)
			if aErr != nil {
				t.Fatalf("AllocPage post-sp %d: %v", i, aErr)
			}
			writePatternPage(w, uint64(200+i))
			w.Release()
		}
		// Passes initial checkContext(ctx) calls (RollbackTo + rollbackToSavepointIdx),
		// then returns context.Canceled for any subsequent Step 2 / Step 6 checks.
		lateCancel := &cancelAfterFirstErrCtx{Context: ctx}
		if err := tx.RollbackTo(lateCancel, "sp"); err != nil {
			t.Fatalf("RollbackTo late-canceled ctx = %v, want nil (must not fence ErrPagerBroken)", err)
		}
		if got := lateCancel.calls.Load(); got != 2 {
			t.Fatalf("expected only 2 entry checkContext calls before WithoutCancel, got %d", got)
		}
		// Nil context is permitted by checkContext and must not panic in WithoutCancel.
		var nilCtx context.Context
		if err := tx.RollbackTo(nilCtx, "sp"); err != nil {
			t.Fatalf("RollbackTo nil ctx = %v, want nil", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	})
}

func TestSavepointRecycledBeforeImageMaps(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "sp_recycle.db", Options{
		FS:             fs,
		CacheSizeBytes: 64 * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	var p1, p2 page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w1, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		p1 = w1.ID()
		writePatternPage(w1, 1)
		w1.Release()

		w2, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		p2 = w2.ID()
		writePatternPage(w2, 2)
		w2.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}

	// Dirty p1 and p2 before savepoints so every savepoint captures before-images.
	w1, err := tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage p1: %v", err)
	}
	writePatternPage(w1, 10)
	w1.Release()

	w2, err := tx.WritePage(ctx, p2)
	if err != nil {
		t.Fatalf("WritePage p2: %v", err)
	}
	writePatternPage(w2, 20)
	w2.Release()

	// Create and release a savepoint touching p1; its map must be cleared and recycled.
	if err := tx.Savepoint(ctx, "sp1"); err != nil {
		t.Fatalf("Savepoint sp1: %v", err)
	}
	w1, err = tx.WritePage(ctx, p1)
	if err != nil {
		t.Fatalf("WritePage p1 in sp1: %v", err)
	}
	writePatternPage(w1, 11)
	w1.Release()
	if err := tx.ReleaseSavepoint("sp1"); err != nil {
		t.Fatalf("ReleaseSavepoint sp1: %v", err)
	}
	if len(tx.freeBeforeMaps) != 1 || len(tx.freeBeforeMaps[0]) != 0 {
		t.Fatalf("expected 1 empty recycled map after release, got len=%d", len(tx.freeBeforeMaps))
	}

	// Reuse the recycled map for sp2 touching only p2, then roll back sp2.
	// p1 must keep 11 (proving no stale p1 entry leaked from sp1) and p2 must revert to 20.
	if err := tx.Savepoint(ctx, "sp2"); err != nil {
		t.Fatalf("Savepoint sp2: %v", err)
	}
	w2, err = tx.WritePage(ctx, p2)
	if err != nil {
		t.Fatalf("WritePage p2 in sp2: %v", err)
	}
	writePatternPage(w2, 99)
	w2.Release()
	if err := tx.RollbackTo(ctx, "sp2"); err != nil {
		t.Fatalf("RollbackTo sp2: %v", err)
	}
	v1, err := tx.ReadPage(ctx, p1)
	if err != nil {
		t.Fatalf("ReadPage p1: %v", err)
	}
	assertPatternPage(t, v1, p1, 11)
	v1.Release()
	v2, err := tx.ReadPage(ctx, p2)
	if err != nil {
		t.Fatalf("ReadPage p2: %v", err)
	}
	assertPatternPage(t, v2, p2, 20)
	v2.Release()

	// Respect maxFreeBeforeMaps cap when releasing deeper nested savepoints.
	for i := range maxFreeBeforeMaps + 4 {
		name := fmt.Sprintf("nest_%d", i)
		if err := tx.Savepoint(ctx, name); err != nil {
			t.Fatalf("Savepoint %s: %v", name, err)
		}
		w, err := tx.WritePage(ctx, p1)
		if err != nil {
			t.Fatalf("WritePage %s: %v", name, err)
		}
		writePatternPage(w, uint64(100+i))
		w.Release()
	}
	if err := tx.ReleaseSavepoint("nest_0"); err != nil {
		t.Fatalf("ReleaseSavepoint nest_0: %v", err)
	}
	if len(tx.freeBeforeMaps) > maxFreeBeforeMaps {
		t.Fatalf("freeBeforeMaps exceeded cap: got %d > %d", len(tx.freeBeforeMaps), maxFreeBeforeMaps)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if tx.freeBeforeMaps != nil {
		t.Fatalf("expected freeBeforeMaps cleared on Commit, got len=%d", len(tx.freeBeforeMaps))
	}
}
