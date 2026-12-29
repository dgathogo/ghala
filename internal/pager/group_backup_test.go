package pager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func TestUpdateValidationAndManagedTx(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "upd_val.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       WALHeaderSize,
	})

	if err := p.Update(ctx, nil); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Update(nil) = %v, want ErrInvalidOptions", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.Update(cctx, func(PageReadWriter) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Update(canceled) = %v, want context.Canceled", err)
	}

	// ReadOnly precedence over MaxWALSizeBytes.
	_ = p.Close()
	ro := openFreelistTestPager(t, fs, "upd_val.db", Options{
		ReadOnly:        true,
		MaxWALSizeBytes: WALHeaderSize,
	})
	if err := ro.Update(ctx, func(PageReadWriter) error { return nil }); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("ro.Update = %v, want ErrReadOnly", err)
	}
	_ = ro.Close()

	// Managed *WriteTx guards and savepoint isolation inside Update.
	p2 := openFreelistTestPager(t, fs, "upd_managed.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err := p2.Update(ctx, func(rw PageReadWriter) error {
		wtx, ok := rw.(*WriteTx)
		if !ok {
			t.Fatalf("rw type = %T, want *WriteTx", rw)
		}
		if err := wtx.Commit(ctx); !errors.Is(err, ErrTxClosed) {
			return fmt.Errorf("managed Commit = %w, want ErrTxClosed", err)
		}
		if err := wtx.Rollback(); !errors.Is(err, ErrTxClosed) {
			return fmt.Errorf("managed Rollback = %w, want ErrTxClosed", err)
		}
		if err := rw.RollbackTo(ctx, "__batch_0"); !errors.Is(err, ErrNoSuchSavepoint) {
			return fmt.Errorf("internal savepoint RollbackTo = %w, want ErrNoSuchSavepoint", err)
		}
		if err := rw.ReleaseSavepoint("__batch_0"); !errors.Is(err, ErrNoSuchSavepoint) {
			return fmt.Errorf("internal savepoint ReleaseSavepoint = %w, want ErrNoSuchSavepoint", err)
		}

		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		writePatternPage(w, 111)
		w.Release()

		if err := rw.Savepoint(ctx, "user_sp"); err != nil {
			return err
		}
		w2, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		writePatternPage(w2, 222)
		w2.Release()
		if err := rw.RollbackTo(ctx, "user_sp"); err != nil {
			return err
		}
		if err := rw.ReleaseSavepoint("user_sp"); err != nil {
			return err
		}
		if _, err := p2.VerifyFreeList(ctx, rw); err != nil {
			return fmt.Errorf("VerifyFreeList inside Update: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Update managed check: %v", err)
	}

	// Broken and closed precedence.
	p2.fenceBroken(ErrPagerBroken)
	if err := p2.Update(ctx, func(PageReadWriter) error { return nil }); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("broken Update = %v, want ErrPagerBroken", err)
	}
	_ = p2.Close()
	if err := p2.Update(ctx, func(PageReadWriter) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Update = %v, want ErrClosed", err)
	}
}

func TestGroupCommitBatchingAndConcurrentReaders(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "group.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})

	const numWriters = 16
	const opsPerWriter = 4
	const totalWrites = numWriters * opsPerWriter

	var (
		mu          sync.Mutex
		committedID = make(map[page.ID]uint64, totalWrites)
		onCommitCnt atomic.Int64
	)

	fs.ResetMetrics()

	// Hold writeSem briefly to guarantee concurrent writers queue into a shared batch.
	p.writeSem <- struct{}{}
	semReleased := false
	t.Cleanup(func() {
		if !semReleased {
			<-p.writeSem
		}
	})
	var (
		wg               sync.WaitGroup
		round0Wg         sync.WaitGroup
		round1Start      = make(chan struct{})
		closeRound1Once  sync.Once
		stopReaders      = make(chan struct{})
		stopReadersOnce  sync.Once
		closeRound1      = func() { closeRound1Once.Do(func() { close(round1Start) }) }
		closeStopReaders = func() { stopReadersOnce.Do(func() { close(stopReaders) }) }
	)
	t.Cleanup(closeRound1)
	t.Cleanup(closeStopReaders)

	round0Wg.Add(numWriters)
	start := make(chan struct{})
	for g := range numWriters {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			round0Done := false
			defer func() {
				if !round0Done {
					round0Wg.Done()
				}
			}()
			<-start
			for i := range opsPerWriter {
				tag := uint64(gid*100 + i + 1)
				var assigned page.ID
				err := p.Update(ctx, func(rw PageReadWriter) error {
					w, err := rw.AllocPage(ctx, page.KindTableLeaf)
					if err != nil {
						return err
					}
					assigned = w.ID()
					writePatternPage(w, tag)
					w.Release()
					rw.OnCommit(func() {
						onCommitCnt.Add(1)
					})
					return nil
				})
				if err != nil {
					t.Errorf("writer %d op %d Update: %v", gid, i, err)
					return
				}
				mu.Lock()
				committedID[assigned] = tag
				mu.Unlock()
				if i == 0 {
					round0Done = true
					round0Wg.Done()
					<-round1Start
				}
			}
		}(g)
	}

	// 8 concurrent readers verifying atomic snapshot visibility and freelist consistency.
	var readerWg sync.WaitGroup
	for r := range 8 {
		readerWg.Add(1)
		go func(rid int) {
			defer readerWg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				if err := p.View(ctx, func(rtx *ReadTx) error {
					if _, err := p.VerifyFreeList(ctx, rtx); err != nil {
						return err
					}
					tp := rtx.TotalPages()
					if tp > 1 {
						id := page.ID(1 + (rid % int(tp-1)))
						v, err := rtx.ReadPage(ctx, id)
						if err != nil {
							return err
						}
						v.Release()
					}
					return nil
				}); err != nil {
					t.Errorf("reader %d View: %v", rid, err)
					return
				}
				runtime.Gosched()
			}
		}(r)
	}

	close(start)
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.batchMu.Lock()
		leaderActive := p.batchLeaderActive
		queued := len(p.pendingUpdates)
		p.batchMu.Unlock()
		if leaderActive && queued == numWriters-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d writers to queue (leaderActive=%v queued=%d)",
				numWriters-1, leaderActive, queued)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	semReleased = true
	<-p.writeSem
	round0Wg.Wait()

	round0Sync := fs.Metrics().SyncFull
	if round0Sync != 1 {
		t.Fatalf("round0 SyncFull = %d for %d concurrent writers, want 1", round0Sync, numWriters)
	}

	closeRound1()
	wg.Wait()
	closeStopReaders()
	readerWg.Wait()

	metrics := fs.Metrics()
	if metrics.SyncFull > totalWrites-(numWriters-1) {
		t.Fatalf("SyncFull = %d for %d updates; expected group commit batching (<= %d)",
			metrics.SyncFull, totalWrites, totalWrites-(numWriters-1))
	}
	if onCommitCnt.Load() != totalWrites {
		t.Fatalf("OnCommit count = %d, want %d", onCommitCnt.Load(), totalWrites)
	}
	if len(committedID) != totalWrites {
		t.Fatalf("committed pages = %d, want %d", len(committedID), totalWrites)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != totalWrites+1 {
			t.Fatalf("TotalPages = %d, want %d", rtx.TotalPages(), totalWrites+1)
		}
		for id, tag := range committedID {
			v, err := rtx.ReadPage(ctx, id)
			if err != nil {
				return err
			}
			assertPatternPage(t, v, id, tag)
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("final View: %v", err)
	}
}

func TestUpdateLeaderAdmissionCancelAndHandoff(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "handoff.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})

	// Hold writeSem so Leader1 blocks in Step 2 admission while Follower2 & Follower3 queue.
	p.writeSem <- struct{}{}
	handoffSemReleased := false
	t.Cleanup(func() {
		if !handoffSemReleased {
			<-p.writeSem
		}
	})

	leaderCtx, cancelLeader := context.WithCancel(ctx)
	f2Ctx, cancelF2 := context.WithCancel(ctx)

	leaderDone := make(chan error, 1)
	f2Done := make(chan error, 1)
	f3Done := make(chan error, 1)

	go func() {
		leaderDone <- p.Update(leaderCtx, func(rw PageReadWriter) error {
			t.Error("canceled leader fn should not run")
			return nil
		})
	}()
	time.Sleep(10 * time.Millisecond)

	go func() {
		f2Done <- p.Update(f2Ctx, func(rw PageReadWriter) error {
			t.Error("canceled follower 2 fn should not run")
			return nil
		})
	}()
	go func() {
		f3Done <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			writePatternPage(w, 777)
			w.Release()
			return nil
		})
	}()
	time.Sleep(15 * time.Millisecond)

	// Cancel Follower 2 before leader exits.
	cancelF2()
	if err := <-f2Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("follower 2 err = %v, want context.Canceled", err)
	}

	// Cancel Leader 1 -> must hand leadership to Follower 3 without hijacking.
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader 1 err = %v, want context.Canceled", err)
	}

	handoffSemReleased = true
	<-p.writeSem
	if err := <-f3Done; err != nil {
		t.Fatalf("follower 3 err = %v, want nil", err)
	}

	// Subsequent standalone Update must not be hijacked and must succeed immediately.
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		v, err := rw.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		assertPatternPage(t, v, 1, 777)
		v.Release()
		return nil
	}); err != nil {
		t.Fatalf("post-handoff Update: %v", err)
	}

	// Post-claim ctx.Done(): Update must NEVER return while fn is executing.
	inFn := make(chan struct{})
	unblockFn := make(chan struct{})
	var fnReturned atomic.Bool
	postClaimCtx, cancelPostClaim := context.WithCancel(ctx)
	postClaimDone := make(chan error, 1)
	go func() {
		postClaimDone <- p.Update(postClaimCtx, func(rw PageReadWriter) error {
			close(inFn)
			<-unblockFn
			fnReturned.Store(true)
			return nil
		})
	}()
	<-inFn
	cancelPostClaim()
	select {
	case err := <-postClaimDone:
		t.Fatalf("Update returned early (%v) while fn was still executing!", err)
	case <-time.After(15 * time.Millisecond):
	}
	close(unblockFn)
	if err := <-postClaimDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("post-claim canceled Update = %v, want context.Canceled", err)
	}
	if !fnReturned.Load() {
		t.Fatal("Update returned before fn finished")
	}
}

func waitBatchQueued(t *testing.T, p *Pager, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		p.batchMu.Lock()
		got := len(p.pendingUpdates)
		active := p.batchLeaderActive
		p.batchMu.Unlock()
		if active && got >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d queued followers", want)
}

func TestUpdateIntraBatchVisibilityFreelistAndOnCommitOrder(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "vis.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize, // 16 frames
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})

	// Pre-allocate 2 pages before batch (Page 1 & Page 2).
	preIDs := allocPages(t, p, 2)
	if len(preIDs) != 2 {
		t.Fatalf("preIDs = %v", preIDs)
	}

	// Hold writeSem so all 4 callbacks enter the same batch.
	p.writeSem <- struct{}{}

	var (
		orderMu     sync.Mutex
		commitSeq   []string
		batchSyncs  uint64
		newIDs      []page.ID
		reusedID    page.ID
		errSentinel = errors.New("cb C failure")
	)
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	doneC := make(chan error, 1)
	doneD := make(chan error, 1)

	fs.ResetMetrics()

	// Callback A: allocate 20 pages (> 16 pool frames to force WAL spills + evictions) and set schema meta.
	go func() {
		doneA <- p.Update(ctx, func(rw PageReadWriter) error {
			for i := range 20 {
				w, err := rw.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					return err
				}
				writePatternPage(w, uint64(5000+i))
				newIDs = append(newIDs, w.ID())
				w.Release()
			}
			if err := rw.SetSchemaMeta(ctx, newIDs[0], 42); err != nil {
				return err
			}
			rw.OnCommit(func() {
				// Must execute post-wal.Sync and BEFORE writeSem is released.
				if tryAcquireSem(p.writeSem) {
					<-p.writeSem
					t.Error("writeSem was already released before OnCommit!")
				}
				batchSyncs = fs.Metrics().SyncFull
				orderMu.Lock()
				commitSeq = append(commitSeq, "A")
				orderMu.Unlock()
			})
			return nil
		})
	}()
	waitBatchQueued(t, p, 0)

	// Callback B: reads evicted Page newIDs[0] from A, verifies TotalPages/SchemaMeta,
	// frees pre-batch Page 1 (must stay pending across B..D even with 0 readers),
	// frees newIDs[19] (>= preBatchTotalPages, so immediately reusable), and allocates -> must reuse newIDs[19], NOT preIDs[0].
	go func() {
		doneB <- p.Update(ctx, func(rw PageReadWriter) error {
			v, err := rw.ReadPage(ctx, newIDs[0])
			if err != nil {
				return err
			}
			assertPatternPage(t, v, newIDs[0], 5000)
			v.Release()

			if sb := rw.Superblock(); sb.SchemaRootPageID != newIDs[0] || sb.SchemaEpoch != 42 {
				return fmt.Errorf("unexpected intra-batch schema meta: %+v", sb)
			}
			if err := rw.FreePage(ctx, preIDs[0]); err != nil {
				return err
			}
			if err := rw.FreePage(ctx, newIDs[19]); err != nil {
				return err
			}
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			reusedID = w.ID()
			if reusedID != newIDs[19] {
				w.Release()
				return fmt.Errorf("AllocPage got %d, want %d (must not reuse pre-batch freed page %d)",
					reusedID, newIDs[19], preIDs[0])
			}
			writePatternPage(w, 8888)
			w.Release()
			rw.OnCommit(func() {
				orderMu.Lock()
				commitSeq = append(commitSeq, "B")
				orderMu.Unlock()
			})
			return nil
		})
	}()
	waitBatchQueued(t, p, 1)

	// Callback C: attempts double-free of preIDs[0] -> ErrDoubleFree (isolated).
	go func() {
		doneC <- p.Update(ctx, func(rw PageReadWriter) error {
			rw.OnCommit(func() {
				orderMu.Lock()
				commitSeq = append(commitSeq, "C-SHOULD-NOT-RUN")
				orderMu.Unlock()
			})
			if err := rw.FreePage(ctx, preIDs[0]); !errors.Is(err, ErrDoubleFree) {
				return fmt.Errorf("expected ErrDoubleFree, got %w", err)
			}
			return errSentinel
		})
	}()
	waitBatchQueued(t, p, 2)

	// Callback D: modifies preIDs[1] and succeeds.
	go func() {
		doneD <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, preIDs[1])
			if err != nil {
				return err
			}
			writePatternPage(w, 9999)
			w.Release()
			rw.OnCommit(func() {
				orderMu.Lock()
				commitSeq = append(commitSeq, "D")
				orderMu.Unlock()
			})
			return nil
		})
	}()
	waitBatchQueued(t, p, 3)

	// External ReadTx before batch commits must still see pre-batch TotalPages == 3.
	rPre, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead pre-commit: %v", err)
	}
	if rPre.TotalPages() != 3 {
		_ = rPre.Close()
		t.Fatalf("rPre.TotalPages = %d, want 3", rPre.TotalPages())
	}
	_ = rPre.Close()

	<-p.writeSem

	if err := <-doneA; err != nil {
		t.Fatalf("A err: %v", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("B err: %v", err)
	}
	if err := <-doneC; !errors.Is(err, errSentinel) {
		t.Fatalf("C err = %v, want %v", err, errSentinel)
	}
	if err := <-doneD; err != nil {
		t.Fatalf("D err: %v", err)
	}

	if batchSyncs != 1 {
		t.Fatalf("SyncFull inside OnCommit = %d, want 1", batchSyncs)
	}
	if fmt.Sprint(commitSeq) != "[A B D]" {
		t.Fatalf("OnCommit sequence = %v, want [A B D]", commitSeq)
	}

	if err := p.View(ctx, func(rtx *ReadTx) error {
		freeIDs, err := p.VerifyFreeList(ctx, rtx)
		if err != nil {
			return err
		}
		if len(freeIDs) != 1 || freeIDs[0] != preIDs[0] {
			t.Fatalf("VerifyFreeList = %v, want [%d]", freeIDs, preIDs[0])
		}
		vRe, err := rtx.ReadPage(ctx, newIDs[19])
		if err != nil {
			return err
		}
		assertPatternPage(t, vRe, newIDs[19], 8888)
		vRe.Release()

		vD, err := rtx.ReadPage(ctx, preIDs[1])
		if err != nil {
			return err
		}
		assertPatternPage(t, vD, preIDs[1], 9999)
		vD.Release()
		return nil
	}); err != nil {
		t.Fatalf("post-batch View: %v", err)
	}
}

func TestUpdateIsolatedFailurePinLeakAndTruncateAbort(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "rewind.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})

	baseIDs := allocPages(t, p, 2)

	// Batch: [ok1, pinLeak, errAfterMutate, ok2]
	p.writeSem <- struct{}{}
	d1 := make(chan error, 1)
	d2 := make(chan error, 1)
	d3 := make(chan error, 1)
	d4 := make(chan error, 1)

	var onCommitRan atomic.Int64
	go func() {
		d1 <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 1001)
			w.Release()
			rw.OnCommit(func() { onCommitRan.Add(1) })
			return nil
		})
	}()
	waitBatchQueued(t, p, 0)
	go func() {
		d2 <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 9999) // leaked pin.
			rw.OnCommit(func() { onCommitRan.Add(100) })
			_ = w // intentionally never released
			return nil
		})
	}()
	waitBatchQueued(t, p, 1)
	go func() {
		d3 <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 8888)
			w.Release()
			if wa, err := rw.AllocPage(ctx, page.KindTableLeaf); err != nil {
				return err
			} else {
				wa.Release()
			}
			return errors.New("boom3")
		})
	}()
	waitBatchQueued(t, p, 2)
	go func() {
		d4 <- p.Update(ctx, func(rw PageReadWriter) error {
			v, err := rw.ReadPage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			assertPatternPage(t, v, baseIDs[0], 1001)
			v.Release()
			w, err := rw.WritePage(ctx, baseIDs[1])
			if err != nil {
				return err
			}
			writePatternPage(w, 2002)
			w.Release()
			rw.OnCommit(func() { onCommitRan.Add(1) })
			return nil
		})
	}()
	waitBatchQueued(t, p, 3)
	<-p.writeSem

	if err := <-d1; err != nil {
		t.Fatalf("d1 = %v", err)
	}
	if err := <-d2; !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("d2 = %v, want ErrPinnedPages", err)
	}
	if err := <-d3; err == nil || err.Error() != "boom3" {
		t.Fatalf("d3 = %v, want boom3", err)
	}
	if err := <-d4; err != nil {
		t.Fatalf("d4 = %v", err)
	}
	if onCommitRan.Load() != 2 {
		t.Fatalf("onCommitRan = %d, want 2", onCommitRan.Load())
	}

	// Fatal Truncate failure on callback 2 -> fences ErrPagerBroken and wakes ALL waiting followers.
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
	p.writeSem <- struct{}{}
	t1 := make(chan error, 1)
	t2 := make(chan error, 1)
	t3 := make(chan error, 1)

	go func() {
		t1 <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 3333)
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, p, 0)
	go func() {
		t2 <- p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseIDs[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 4444)
			w.Release()
			// Flush to WAL explicitly so RollbackTo must call walFile.Truncate.
			if err := rw.Savepoint(ctx, "spill_before_fail"); err != nil {
				return err
			}
			wt := rw.(*WriteTx)
			if err := p.pool.flushAllDirty(ctx, wt.id); err != nil {
				return err
			}
			if err := wt.flushWALBuffer(); err != nil {
				return err
			}
			return errors.New("trigger truncate")
		})
	}()
	waitBatchQueued(t, p, 1)
	go func() {
		t3 <- p.Update(ctx, func(rw PageReadWriter) error {
			return nil
		})
	}()
	waitBatchQueued(t, p, 2)
	<-p.writeSem

	e1, e2, e3 := <-t1, <-t2, <-t3
	if !errors.Is(e1, ErrPagerBroken) || !errors.Is(e2, ErrPagerBroken) || !errors.Is(e3, ErrPagerBroken) {
		t.Fatalf("fatal truncate abort errors = (%v, %v, %v), want all ErrPagerBroken", e1, e2, e3)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
}

func TestUpdateSyncFaultAndMaxWALSizeLimit(t *testing.T) {
	ctx := t.Context()
	// 1. Shared Sync fault fences ErrPagerBroken and publishes 0 commits.
	fsSync := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	pSync := openFreelistTestPager(t, fsSync, "sync_fault.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	_ = fsSync.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 1})
	pSync.writeSem <- struct{}{}
	s1 := make(chan error, 1)
	s2 := make(chan error, 1)
	go func() {
		s1 <- pSync.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, pSync, 0)
	go func() {
		s2 <- pSync.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, pSync, 1)
	<-pSync.writeSem
	if err1, err2 := <-s1, <-s2; !errors.Is(err1, ErrPagerBroken) || !errors.Is(err2, ErrPagerBroken) {
		t.Fatalf("sync fault errs = (%v, %v), want ErrPagerBroken", err1, err2)
	}
	_ = fsSync.SetFaults(simvfs.FaultConfig{})
	_ = pSync.Close()

	// 2. MaxWALSizeBytes in Update: pinned reader returns ErrWALSizeLimitExceeded without deadlock,
	//    closing reader unblocks automatic WAL reset on next Update.
	fsCap := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	const walCap = int64(WALHeaderSize + 2*(WALFrameHeaderSize+page.PageSize) + 512)
	pCap := openFreelistTestPager(t, fsCap, "upd_cap.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       walCap,
	})
	_ = allocPages(t, pCap, 3)

	r, err := pCap.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if err := pCap.Update(ctx, func(rw PageReadWriter) error { return nil }); !errors.Is(err, ErrWALSizeLimitExceeded) {
		_ = r.Close()
		t.Fatalf("Update above MaxWALSizeBytes with active reader = %v, want ErrWALSizeLimitExceeded", err)
	}
	_ = r.Close()

	if err := pCap.Update(ctx, func(rw PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		writePatternPage(w, 4242)
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("Update after reader closed: %v", err)
	}
	if pCap.Stats().WALSizeBytes >= walCap {
		t.Fatalf("WALSizeBytes after reset+1 page = %d >= %d", pCap.Stats().WALSizeBytes, walCap)
	}

	// 3. Leader fails Step 2 admission with ErrWALSizeLimitExceeded while follower is queued;
	//    reader closes right as follower wakes up -> follower becomes leader and succeeds.
	_ = allocPages(t, pCap, 3) // WAL >= walCap again
	rPin, err := pCap.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead pin: %v", err)
	}
	// Hold ckptSem so Leader1 blocks inside enforceMaxWALSize while Follower2 queues behind it.
	pCap.ckptSem <- struct{}{}
	lErrCh := make(chan error, 1)
	fErrCh := make(chan error, 1)
	go func() {
		lErrCh <- pCap.Update(ctx, func(rw PageReadWriter) error { return nil })
	}()
	waitBatchQueued(t, pCap, 0)
	go func() {
		fErrCh <- pCap.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			writePatternPage(w, 5151)
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, pCap, 1)
	<-pCap.ckptSem
	if err := <-lErrCh; !errors.Is(err, ErrWALSizeLimitExceeded) {
		_ = rPin.Close()
		t.Fatalf("leader ErrWALSizeLimitExceeded = %v", err)
	}
	// Close rPin so the promoted follower unblocks; depending on scheduling relative to rPin.Close(),
	// either nil or ErrWALSizeLimitExceeded is valid (the key invariant is no hang).
	_ = rPin.Close()
	if err := <-fErrCh; err != nil && !errors.Is(err, ErrWALSizeLimitExceeded) {
		t.Fatalf("follower err = %v", err)
	}

	// 4. Post-fn flush fault (FailAfterWrites) isolates only failing callback K while keeping 1..K-1.
	fsFlush := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	pFlush := openFreelistTestPager(t, fsFlush, "flush_fault.db", Options{
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	baseF := allocPages(t, pFlush, 1)
	pFlush.writeSem <- struct{}{}
	semFReleased := false
	t.Cleanup(func() {
		if !semFReleased {
			<-pFlush.writeSem
		}
	})
	fd1 := make(chan error, 1)
	fd2 := make(chan error, 1)
	go func() {
		fd1 <- pFlush.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.WritePage(ctx, baseF[0])
			if err != nil {
				return err
			}
			writePatternPage(w, 6060)
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, pFlush, 0)
	go func() {
		fd2 <- pFlush.Update(ctx, func(rw PageReadWriter) error {
			// Leave dirty page for post-fn flushAllDirty, while FailAfterWrites=2 fails its WAL write.
			_ = fsFlush.SetFaults(simvfs.FaultConfig{FailAfterWrites: 1})
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			writePatternPage(w, 7070)
			w.Release()
			return nil
		})
	}()
	waitBatchQueued(t, pFlush, 1)
	semFReleased = true
	<-pFlush.writeSem
	if err := <-fd1; err != nil {
		t.Fatalf("fd1 = %v", err)
	}
	if err := <-fd2; !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("fd2 = %v, want ErrInjected", err)
	}
	_ = fsFlush.SetFaults(simvfs.FaultConfig{})
	if err := pFlush.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != 2 {
			t.Fatalf("TotalPages = %d, want 2", rtx.TotalPages())
		}
		v, err := rtx.ReadPage(ctx, baseF[0])
		if err != nil {
			return err
		}
		assertPatternPage(t, v, baseF[0], 6060)
		v.Release()
		return nil
	}); err != nil {
		t.Fatalf("post-flush-fault View: %v", err)
	}
}

func TestBackupValidationSelfOverwriteAndLockContention(t *testing.T) {
	ctx := t.Context()

	// 1. SimFS path canonicalization & self-overwrite / WAL / escape checks.
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p := openFreelistTestPager(t, fs, "live.db", Options{DisableAutoCheckpoint: true})
	_ = allocPages(t, p, 2)

	if err := p.BackupTo(ctx, nil, ""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Backup empty dst = %v, want ErrInvalidOptions", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.BackupTo(cctx, nil, "out.db"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Backup canceled = %v, want context.Canceled", err)
	}
	for _, bad := range []string{"live.db", "/live.db", "./live.db", "live.db-wal", "/live.db-wal", "../escape.db"} {
		if err := p.BackupTo(ctx, nil, bad); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Backup(%q) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// Lock contention on existing dstPath (rw and ro).
	otherRW := openFreelistTestPager(t, fs, "busy_rw.db", Options{DisableAutoCheckpoint: true})
	if err := p.BackupTo(ctx, nil, "busy_rw.db"); !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("Backup over open rw dst = %v, want ErrLocked", err)
	}
	_ = otherRW.Close()

	otherRO := openFreelistTestPager(t, fs, "busy_rw.db", Options{ReadOnly: true})
	if err := p.BackupTo(ctx, nil, "busy_rw.db"); !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("Backup over open ro dst = %v, want ErrLocked", err)
	}
	_ = otherRO.Close()

	// Broken and closed pager guards.
	p.fenceBroken(ErrPagerBroken)
	if err := p.BackupTo(ctx, nil, "ok.db"); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("broken Backup = %v, want ErrPagerBroken", err)
	}
	_ = p.Close()
	if err := p.BackupTo(ctx, nil, "ok.db"); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Backup = %v, want ErrClosed", err)
	}

	// 2. OSFS relative path, symlink, and hardlink self-overwrite guards.
	dir := t.TempDir()
	osFS := vfs.NewOSFS()
	srcPath := filepath.Join(dir, "real.db")
	pOS := openFreelistTestPager(t, osFS, srcPath, Options{DisableAutoCheckpoint: true})
	_ = allocPages(t, pOS, 1)

	symPath := filepath.Join(dir, "sym.db")
	if err := os.Symlink(srcPath, symPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("skipping Windows symlink alias check without symlink privilege: %v", err)
		} else {
			t.Fatalf("Symlink: %v", err)
		}
	} else if err := pOS.BackupTo(ctx, nil, symPath); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Backup symlink = %v, want ErrInvalidOptions", err)
	}
	hardPath := filepath.Join(dir, "hard.db")
	if err := os.Link(srcPath, hardPath); err != nil {
		t.Fatalf("Link: %v", err)
	}
	if err := pOS.BackupTo(ctx, nil, hardPath); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Backup hardlink = %v, want ErrInvalidOptions", err)
	}
	if err := pOS.BackupTo(ctx, nil, filepath.Join(dir, ".", "real.db-wal")); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Backup -wal alias = %v, want ErrInvalidOptions", err)
	}
}

func TestBackupModesPoolBypassNonceAndFreeListParity(t *testing.T) {
	ctx := t.Context()

	for _, encrypted := range []bool{false, true} {
		var key []byte
		if encrypted {
			key = testKey(55)
		}
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p := openFreelistTestPager(t, fs, "src.db", Options{
			EncryptionKey:         key,
			CacheSizeBytes:        MinCacheFrames * page.PageSize,
			Durability:            DurabilityPowerLoss,
			DisableAutoCheckpoint: true,
		})

		// Empty TotalPages == 1 backup must produce full 8192 B file.
		emptyBkp := "empty.db"
		if err := p.BackupTo(ctx, nil, emptyBkp); err != nil {
			t.Fatalf("empty Backup (enc=%v): %v", encrypted, err)
		}
		info, err := fs.Stat(emptyBkp)
		if err != nil || info.Size() != page.PageSize {
			t.Fatalf("empty backup Stat = (%v, %v), want size %d", info, err, page.PageSize)
		}

		// Populate uncheckpointed WAL pages, freelist trunks, and SchemaMeta.
		ids := allocPages(t, p, 8)
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			if err := rw.FreePage(ctx, ids[2]); err != nil {
				return err
			}
			if err := rw.FreePage(ctx, ids[5]); err != nil {
				return err
			}
			return rw.SetSchemaMeta(ctx, ids[0], 7)
		}); err != nil {
			t.Fatalf("populate src: %v", err)
		}

		// 1. Live rw Backup: verify zero pool stat changes and <= 1 AEAD nonce consumed.
		stBefore := p.Stats()
		if err := p.BackupTo(ctx, nil, "bkp_rw.db"); err != nil {
			t.Fatalf("rw Backup (enc=%v): %v", encrypted, err)
		}
		stAfter := p.Stats()
		if stAfter.CacheHits != stBefore.CacheHits ||
			stAfter.CacheMisses != stBefore.CacheMisses ||
			stAfter.CacheEvictions != stBefore.CacheEvictions {
			t.Fatalf("Backup perturbed pool stats: before=%+v after=%+v", stBefore, stAfter)
		}
		maxNonces := uint64(0)
		if encrypted {
			maxNonces = 1
		}
		if delta := stAfter.EncryptedPageWrites - stBefore.EncryptedPageWrites; delta > maxNonces {
			t.Fatalf("Backup consumed %d AEAD nonces, want <= %d", delta, maxNonces)
		}

		verifyBackupFile := func(bkpFS vfs.FS, path string) {
			t.Helper()
			roBkp, err := Open(ctx, path, Options{FS: bkpFS, ReadOnly: true, EncryptionKey: key})
			if err != nil {
				t.Fatalf("Open backup %q: %v", path, err)
			}
			defer func() { _ = roBkp.Close() }()
			if err := roBkp.View(ctx, func(rtx *ReadTx) error {
				sb := rtx.Superblock()
				if sb.TotalPages != 9 || sb.SchemaRootPageID != ids[0] || sb.SchemaEpoch != 7 {
					t.Fatalf("backup meta = %+v", sb)
				}
				freeIDs, err := roBkp.VerifyFreeList(ctx, rtx)
				if err != nil {
					return err
				}
				if len(freeIDs) != 2 {
					t.Fatalf("backup VerifyFreeList = %v, want 2 entries", freeIDs)
				}
				v, err := rtx.ReadPage(ctx, ids[1])
				if err != nil {
					return err
				}
				assertPatternPage(t, v, ids[1], uint64(ids[1])*100+1)
				v.Release()
				return nil
			}); err != nil {
				t.Fatalf("verify backup %q: %v", path, err)
			}
		}
		verifyBackupFile(fs, "bkp_rw.db")
		_ = p.Close()

		// 2. ReadOnly pager Backup (over source with uncheckpointed WAL).
		roSrc, err := Open(ctx, "src.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open ro src: %v", err)
		}
		if err := roSrc.BackupTo(ctx, nil, "bkp_ro.db"); err != nil {
			_ = roSrc.Close()
			t.Fatalf("ro Backup (enc=%v): %v", encrypted, err)
		}
		_ = roSrc.Close()
		verifyBackupFile(fs, "bkp_ro.db")

		// 3. OpenReaderAt pager Backup onto OSFS t.TempDir().
		f, err := fs.Open("bkp_rw.db", vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("open bkp_rw.db: %v", err)
		}
		sz, _ := f.Size()
		raw := make([]byte, sz)
		if err := readFullAt(f, raw, 0); err != nil {
			t.Fatalf("read raw: %v", err)
		}
		_ = f.Close()

		raPager, err := OpenReaderAt(
			bytes.NewReader(raw), int64(len(raw)),
			Options{EncryptionKey: key, CacheSizeBytes: MinCacheFrames * page.PageSize},
		)
		if err != nil {
			t.Fatalf("OpenReaderAt: %v", err)
		}
		osDst := filepath.Join(t.TempDir(), "from_readerat.db")
		if err := raPager.BackupTo(ctx, nil, osDst); err != nil {
			_ = raPager.Close()
			t.Fatalf("OpenReaderAt Backup (enc=%v): %v", encrypted, err)
		}
		_ = raPager.Close()
		verifyBackupFile(vfs.NewOSFS(), osDst)
	}
}

func TestBackupExistingDestWALGenerationAndCrashCuts(t *testing.T) {
	ctx := t.Context()
	key := testKey(77)

	// 1. Overwrite a previously rw-opened same-DBSalt dst with WALGeneration=3 and uncheckpointed WAL.
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	pSrc, err := Open(ctx, "src.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	_ = allocPages(t, pSrc, 3)

	// Seed dst.db from an initial backup, open dst.db rw, checkpoint-restart twice to reach WALGeneration=3,
	// then leave an uncommitted/uncheckpointed frame in dst.db-wal.
	if err := pSrc.BackupTo(ctx, nil, "dst.db"); err != nil {
		t.Fatalf("initial Backup: %v", err)
	}
	pDst, err := Open(ctx, "dst.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	for range 2 {
		_ = allocPages(t, pDst, 1)
		if _, err := pDst.Checkpoint(ctx, CheckpointRestart); err != nil {
			t.Fatalf("dst CheckpointRestart: %v", err)
		}
	}
	// Leave uncheckpointed commit in dst.db-wal at generation 3.
	_ = allocPages(t, pDst, 1)
	_ = pDst.Close()

	// Add more data to src, then overwrite dst.db via Backup.
	_ = allocPages(t, pSrc, 2)
	if err := pSrc.BackupTo(ctx, nil, "dst.db"); err != nil {
		t.Fatalf("overwrite Backup: %v", err)
	}
	sbDst := readDiskSuperblock(t, fs, "dst.db", key)
	if sbDst.Meta.WALGeneration != 4 {
		t.Fatalf("overwritten dst WALGeneration = %d, want 4", sbDst.Meta.WALGeneration)
	}

	// 2. Pre-Rename fault check: incompatible existing dst (different DBSalt) with uncheckpointed dst-wal.
	//    Inject write/sync failure during tmpFile Page 0 / SyncFull: dst-wal MUST survive untouched.
	pOther, err := Open(ctx, "other.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open other: %v", err)
	}
	_ = allocPages(t, pOther, 2) // Page 1, Page 2 committed in other.db-wal.
	_ = pOther.Close()

	// Fail SyncFull on tmpFile (1st Sync is tmpFile.SyncFull).
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 1})
	if err := pSrc.BackupTo(ctx, nil, "other.db"); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("faulted Backup = %v, want ErrInjected", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	if _, err := fs.Stat("other.db.bkp.tmp"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("tmp file survived faulted backup: %v", err)
	}
	// other.db + other.db-wal MUST still reopen with its 2 committed pages intact.
	pOtherCheck, err := Open(ctx, "other.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
	if err != nil {
		t.Fatalf("other.db damaged after pre-Rename backup fault: %v", err)
	}
	if err := pOtherCheck.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != 3 {
			t.Fatalf("other.db TotalPages = %d, want 3", rtx.TotalPages())
		}
		return nil
	}); err != nil {
		t.Fatalf("other.db View: %v", err)
	}
	_ = pOtherCheck.Close()

	// 3. Crash cut simulation between Rename and Remove/SyncDir:
	//    Backup src -> same-DBSalt dst2, fail on SyncDir (after Rename & Remove), then CrashPowerLoss.
	if err := pSrc.BackupTo(ctx, nil, "dst2.db"); err != nil {
		t.Fatalf("seed dst2: %v", err)
	}
	pDst2, err := Open(ctx, "dst2.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open dst2: %v", err)
	}
	_ = allocPages(t, pDst2, 1) // dst2.db-wal at gen 1
	_ = pDst2.Close()

	// Fail on 2nd Sync (1st is tmpFile.SyncFull, 2nd is SyncDir).
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 2})
	if err := pSrc.BackupTo(ctx, nil, "dst2.db"); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("SyncDir-faulted Backup = %v, want ErrInjected", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	crashedFS, err := fs.CrashPowerLoss(42, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	pDst2After, err := Open(ctx, "dst2.db", Options{FS: crashedFS, ReadOnly: true, EncryptionKey: key})
	if err != nil {
		t.Fatalf("reopen dst2 after crash cut: %v", err)
	}
	if err := pDst2After.Close(); err != nil {
		t.Fatalf("close dst2After: %v", err)
	}

	// 4. Stale .bkp.tmp overwrite, locked .bkp.tmp rejection, streaming ctx cancel cleanup,
	//    and corrupt source cold page detection.
	staleTmp, err := fs.Open("fresh.db.bkp.tmp", vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("create stale tmp: %v", err)
	}
	_, _ = staleTmp.WriteAt([]byte("stale"), 0)
	_ = staleTmp.Close()
	if err := pSrc.BackupTo(ctx, nil, "fresh.db"); err != nil {
		t.Fatalf("Backup over stale tmp: %v", err)
	}

	// Locked .bkp.tmp rejects concurrent Backup with ErrLocked.
	lockedTmp, err := fs.Open("fresh2.db.bkp.tmp", vfs.OpenOptions{Create: true, Lock: vfs.LockExclusive})
	if err != nil {
		t.Fatalf("lock tmp: %v", err)
	}
	if err := pSrc.BackupTo(ctx, nil, "fresh2.db"); !errors.Is(err, vfs.ErrLocked) {
		_ = lockedTmp.Close()
		t.Fatalf("Backup with locked tmp = %v, want ErrLocked", err)
	}
	_ = lockedTmp.Close()
	_ = fs.Remove("fresh2.db.bkp.tmp")

	// Incompatible overwrite succeeds (unlinks old incompatible -wal post-Rename).
	if err := pSrc.BackupTo(ctx, nil, "other.db"); err != nil {
		t.Fatalf("incompatible overwrite Backup: %v", err)
	}
	roOther, err := Open(ctx, "other.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open overwritten other.db: %v", err)
	}
	_ = roOther.Close()

	// Cancel ctx during Backup streaming (FailAfterReads cleans up .bkp.tmp).
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterReads: 1})
	if err := pSrc.BackupTo(ctx, nil, "fail_read.db"); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("read-faulted Backup = %v, want ErrInjected", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	if _, err := fs.Stat("fail_read.db.bkp.tmp"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("tmp survived read fault: %v", err)
	}

	_ = pSrc.Close()
}

func TestConcurrentUpdateCheckpointBackupSoakAndSimVFSDST(t *testing.T) {
	ctx := t.Context()

	// Part A: Concurrent -race soak (8 Update writers + 4 readers + Checkpoints + Backups).
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(99)
	p := openFreelistTestPager(t, fs, "soak.db", Options{
		EncryptionKey:  key,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
		Durability:     DurabilityPowerLoss,
	})
	_ = allocPages(t, p, 4)

	var workersWg sync.WaitGroup
	var readersWg sync.WaitGroup
	stop := make(chan struct{})
	for w := range 8 {
		workersWg.Add(1)
		go func(wid int) {
			defer workersWg.Done()
			for i := range 8 {
				if err := p.Update(ctx, func(rw PageReadWriter) error {
					pg, err := rw.AllocPage(ctx, page.KindTableLeaf)
					if err != nil {
						return err
					}
					writePatternPage(pg, uint64(wid*100+i+1))
					pg.Release()
					return nil
				}); err != nil {
					t.Errorf("soak writer %d[%d]: %v", wid, i, err)
					return
				}
			}
		}(w)
	}
	for r := range 4 {
		readersWg.Add(1)
		go func(rid int) {
			defer readersWg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := p.View(ctx, func(rtx *ReadTx) error {
					_, err := p.VerifyFreeList(ctx, rtx)
					return err
				}); err != nil {
					t.Errorf("soak reader %d: %v", rid, err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}(r)
	}
	workersWg.Go(func() {
		for i := range 3 {
			mode := CheckpointPassive
			if i == 1 {
				mode = CheckpointRestart
			}
			if _, err := p.Checkpoint(ctx, mode); err != nil {
				t.Errorf("soak Checkpoint(%v): %v", mode, err)
			}
			bkpName := fmt.Sprintf("soak_bkp_%d.db", i)
			if err := p.BackupTo(ctx, nil, bkpName); err != nil {
				t.Errorf("soak Backup(%s): %v", bkpName, err)
				return
			}
			ro, err := Open(ctx, bkpName, Options{FS: fs, ReadOnly: true, EncryptionKey: key})
			if err != nil {
				t.Errorf("soak Open(%s): %v", bkpName, err)
				return
			}
			if err := ro.View(ctx, func(rtx *ReadTx) error {
				_, err := ro.VerifyFreeList(ctx, rtx)
				return err
			}); err != nil {
				t.Errorf("soak VerifyFreeList(%s): %v", bkpName, err)
			}
			_ = ro.Close()
		}
	})
	workersWg.Wait()
	close(stop)
	readersWg.Wait()
	_ = p.Close()

	// Part B: Brisk multi-seed simvfs power-loss DST combining Update + Freelist + Checkpoint + Backup.
	for _, sector := range []int{512, 4096} {
		for _, enc := range []bool{false, true} {
			for _, seed := range []uint64{11, 202} {
				runGroupBackupDSTSeed(t, seed, sector, enc)
			}
		}
	}
}

func runGroupBackupDSTSeed(t *testing.T, seed uint64, sectorSize int, encrypted bool) {
	t.Helper()
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(seed, seed^0x51515151))
	var key []byte
	if encrypted {
		key = testKey(byte(seed))
	}

	fs := newTestSimFS(t, sectorSize, simvfs.FaultConfig{})
	oracle := newOracleModel()
	freeOracle := make(map[page.ID]struct{})

	p, err := Open(ctx, "dst3.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if encrypted {
		oracle.minEncWrite = p.Stats().EncryptedPageWrites
	}

	tagSeq := uint64(1000)
	for step := range 10 {
		staged := oracle.clone()
		stagedFree := maps.Clone(freeOracle)
		errSentinel := errors.New("intentional cb fail")

		// Run Update with occasional intentional rollback callback inside same batch.
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			ops := 2 + rng.IntN(3)
			for range ops {
				if len(staged.pages) == 0 || rng.IntN(2) == 0 {
					w, err := rw.AllocPage(ctx, page.KindTableLeaf)
					if err != nil {
						return err
					}
					id := w.ID()
					tagSeq++
					writePatternPage(w, tagSeq)
					w.Release()
					if _, wasFree := stagedFree[id]; wasFree {
						delete(stagedFree, id)
					} else if uint32(id) >= staged.totalPages {
						staged.totalPages = uint32(id) + 1
					}
					staged.pages[id] = tagSeq
				} else if len(staged.pages) > 1 {
					// Free a live non-schema page.
					for id := range staged.pages {
						if id != staged.schemaRoot {
							if err := rw.FreePage(ctx, id); err != nil {
								return err
							}
							delete(staged.pages, id)
							stagedFree[id] = struct{}{}
							break
						}
					}
				}
			}
			if rng.IntN(4) == 0 && len(staged.pages) > 0 {
				for id := range staged.pages {
					staged.schemaRoot = id
					staged.schemaEpoch++
					if err := rw.SetSchemaMeta(ctx, staged.schemaRoot, staged.schemaEpoch); err != nil {
						return err
					}
					break
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("step %d Update: %v", step, err)
		}
		oracle = staged
		freeOracle = stagedFree

		// Failing Update callback must preserve oracle state.
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			w.Release()
			return errSentinel
		}); !errors.Is(err, errSentinel) {
			t.Fatalf("failing Update = %v, want %v", err, errSentinel)
		}
		if encrypted {
			oracle.minEncWrite = p.Stats().EncryptedPageWrites
		}

		if step%3 == 1 {
			mode := CheckpointPassive
			if rng.IntN(2) == 0 {
				mode = CheckpointRestart
			}
			if _, err := p.Checkpoint(ctx, mode); err != nil {
				t.Fatalf("Checkpoint(%v): %v", mode, err)
			}
		}

		if step%3 == 2 {
			if err := p.BackupTo(ctx, nil, "dst3_bkp.db"); err != nil {
				t.Fatalf("Backup: %v", err)
			}
			bkpP, err := Open(ctx, "dst3_bkp.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
			if err != nil {
				t.Fatalf("Open backup: %v", err)
			}
			verifyModelParity(t, bkpP, oracle, false)
			if err := bkpP.View(ctx, func(rtx *ReadTx) error {
				visited, err := bkpP.VerifyFreeList(ctx, rtx)
				if err != nil {
					return err
				}
				if len(visited) != len(freeOracle) {
					t.Fatalf("backup free count = %d, oracle = %d", len(visited), len(freeOracle))
				}
				return nil
			}); err != nil {
				t.Fatalf("backup VerifyFreeList: %v", err)
			}
			_ = bkpP.Close()

			// Crash and reopen.
			switch rng.IntN(3) {
			case 0:
				fs = fs.CrashProcess()
			case 1:
				fs, err = fs.CrashOS(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashOS: %v", err)
				}
			case 2:
				fs, err = fs.CrashPowerLoss(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashPowerLoss: %v", err)
				}
			}

			p, err = Open(ctx, "dst3.db", Options{
				FS:                    fs,
				EncryptionKey:         key,
				CacheSizeBytes:        MinCacheFrames * page.PageSize,
				Durability:            DurabilityPowerLoss,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatalf("reopen dst3 after crash: %v", err)
			}
			verifyModelParity(t, p, oracle, encrypted)
			if err := p.View(ctx, func(rtx *ReadTx) error {
				visited, err := p.VerifyFreeList(ctx, rtx)
				if err != nil {
					return err
				}
				if len(visited) != len(freeOracle) {
					t.Fatalf("post-crash free count = %d, oracle = %d", len(visited), len(freeOracle))
				}
				return nil
			}); err != nil {
				t.Fatalf("post-crash VerifyFreeList: %v", err)
			}
			if encrypted {
				oracle.minEncWrite = p.Stats().EncryptedPageWrites
			}
		}
	}
	_ = p.Close()
}

type failRenameFS struct {
	vfs.FS
	err error
}

func (f *failRenameFS) Rename(_, _ string) error {
	return f.err
}

func TestGroupCommitPanicCleanupErrorJoinAndLockWait(t *testing.T) {
	ctx := t.Context()

	t.Run("leader_panic_wakes_followers_and_recovers_pager", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p := openFreelistTestPager(t, fs, "panic_leader.db", Options{
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		defer func() {
			if err := p.Close(); err != nil {
				t.Errorf("Close after leader panic: %v", err)
			}
		}()

		blocker, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite blocker: %v", err)
		}

		leaderDone := make(chan any, 1)
		go func() {
			defer func() { leaderDone <- recover() }()
			_ = p.Update(ctx, func(rw PageReadWriter) error {
				_, _ = rw.AllocPage(ctx, page.KindTableLeaf) // intentionally leave pinned to test pin cleanup
				panic("boom leader")
			})
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			active := p.batchLeaderActive
			p.batchMu.Unlock()
			if active {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for leader to activate")
			}
			time.Sleep(time.Millisecond)
		}

		followerErr := make(chan error, 1)
		go func() {
			followerErr <- p.Update(ctx, func(_ PageReadWriter) error {
				return nil
			})
		}()

		// Wait until follower is queued in pendingUpdates before releasing blocker.
		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			n := len(p.pendingUpdates)
			p.batchMu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for follower to queue")
			}
			time.Sleep(time.Millisecond)
		}
		if err := blocker.Rollback(); err != nil {
			t.Fatalf("blocker Rollback: %v", err)
		}

		if rec := <-leaderDone; rec != "boom leader" {
			t.Fatalf("leader recover = %v, want 'boom leader'", rec)
		}
		select {
		case err := <-followerErr:
			if err == nil {
				t.Fatalf("expected follower error after leader panic, got nil")
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("follower hung after leader panic")
		}

		// Subsequent Update must succeed (writeSem, batchLeaderActive, activeWriteTx recovered).
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("Update after leader panic: %v", err)
		}
	})

	t.Run("follower_panic_wakes_other_followers_and_recovers_pager", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p := openFreelistTestPager(t, fs, "panic_follower.db", Options{
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		defer func() {
			if err := p.Close(); err != nil {
				t.Errorf("Close after follower panic: %v", err)
			}
		}()

		// Hold writeSem with BeginWrite so leader, f1, and f2 all enter one batch when released.
		blocker, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite blocker: %v", err)
		}

		leaderDone := make(chan any, 1)
		go func() {
			defer func() { leaderDone <- recover() }()
			_ = p.Update(ctx, func(_ PageReadWriter) error {
				return nil
			})
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			active := p.batchLeaderActive
			p.batchMu.Unlock()
			if active {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for leader to activate")
			}
			time.Sleep(time.Millisecond)
		}

		f1Err := make(chan error, 1)
		f2Err := make(chan error, 1)
		go func() {
			f1Err <- p.Update(ctx, func(_ PageReadWriter) error {
				panic("boom follower 1")
			})
		}()
		go func() {
			f2Err <- p.Update(ctx, func(_ PageReadWriter) error {
				return nil
			})
		}()

		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			n := len(p.pendingUpdates)
			p.batchMu.Unlock()
			if n == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for 2 followers to queue")
			}
			time.Sleep(time.Millisecond)
		}
		if err := blocker.Rollback(); err != nil {
			t.Fatalf("blocker Rollback: %v", err)
		}

		if rec := <-leaderDone; rec != "boom follower 1" {
			t.Fatalf("leader recover = %v, want 'boom follower 1'", rec)
		}
		for i, ch := range []chan error{f1Err, f2Err} {
			select {
			case err := <-ch:
				if err == nil {
					t.Fatalf("follower %d err = nil, want non-nil", i+1)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("follower %d hung after follower panic", i+1)
			}
		}

		if err := p.Update(ctx, func(_ PageReadWriter) error { return nil }); err != nil {
			t.Fatalf("Update after follower panic: %v", err)
		}
	})

	t.Run("rollback_broken_error_preserved_for_leader", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p := openFreelistTestPager(t, fs, "rb_broken.db", Options{
			CacheSizeBytes: MinCacheFrames * page.PageSize,
		})
		defer func() { _ = p.Close() }()

		sentinel := errors.New("benign leader error")
		err := p.Update(ctx, func(rw PageReadWriter) error {
			// Allocate enough pages to spill to WAL on disk so rollback triggers Truncate.
			for range 45 {
				w, aErr := rw.AllocPage(ctx, page.KindTableLeaf)
				if aErr != nil {
					return aErr
				}
				w.Release()
			}
			_ = fs.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
			return sentinel
		})
		_ = fs.SetFaults(simvfs.FaultConfig{})
		if !errors.Is(err, sentinel) || !errors.Is(err, ErrPagerBroken) {
			t.Fatalf("Update err = %v, want both sentinel and ErrPagerBroken", err)
		}
	})

	t.Run("update_with_lock_wait_acquire_ctx_and_nowait_wal_cap", func(t *testing.T) {
		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		p := openFreelistTestPager(t, fs, "lock_wait.db", Options{
			CacheSizeBytes:        MinCacheFrames * page.PageSize,
			DisableAutoCheckpoint: true,
		})
		defer func() { _ = p.Close() }()

		// (a) acquireCtx timeout after follower is already claimed must still wait for callback completion.
		blockerA, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite blockerA: %v", err)
		}
		followerStarted := make(chan struct{})
		leaderErr := make(chan error, 1)
		go func() {
			leaderErr <- p.Update(ctx, func(_ PageReadWriter) error {
				return nil
			})
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			active := p.batchLeaderActive
			p.batchMu.Unlock()
			if active {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for leader to activate in part (a)")
			}
			time.Sleep(time.Millisecond)
		}

		acqCtx, acqCancel := context.WithCancel(ctx)
		followerDone := make(chan error, 1)
		go func() {
			followerDone <- p.UpdateWithLockWait(ctx, acqCtx, false, func(_ PageReadWriter) error {
				close(followerStarted)
				acqCancel()
				// Give acquireCtx.Done() time to become observable while callback is running.
				time.Sleep(10 * time.Millisecond)
				return nil
			})
		}()
		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			n := len(p.pendingUpdates)
			p.batchMu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for follower to queue in part (a)")
			}
			time.Sleep(time.Millisecond)
		}
		if err := blockerA.Rollback(); err != nil {
			t.Fatalf("blockerA Rollback: %v", err)
		}
		if err := <-leaderErr; err != nil {
			t.Fatalf("leader err: %v", err)
		}
		<-followerStarted
		if err := <-followerDone; err != nil {
			t.Fatalf("claimed follower err = %v, want nil", err)
		}

		// (b) acquireCtx timeout racing with promotion (req.leading=true) hands off cleanly to queued follower.
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		l1Ctx, l1Cancel := context.WithCancel(ctx)
		l1Done := make(chan error, 1)
		go func() {
			l1Done <- p.UpdateWithLockWait(l1Ctx, l1Ctx, false, func(_ PageReadWriter) error {
				return nil
			})
		}()
		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			active := p.batchLeaderActive
			p.batchMu.Unlock()
			if active {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for leader #1 to activate")
			}
			time.Sleep(time.Millisecond)
		}

		acqCtx2, acqCancel2 := context.WithCancel(ctx)
		w2Done := make(chan error, 1)
		go func() {
			w2Done <- p.UpdateWithLockWait(ctx, acqCtx2, false, func(_ PageReadWriter) error {
				return nil
			})
		}()
		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			n := len(p.pendingUpdates)
			p.batchMu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for waiter #2 to queue")
			}
			time.Sleep(time.Millisecond)
		}
		w3Done := make(chan error, 1)
		go func() {
			w3Done <- p.Update(ctx, func(_ PageReadWriter) error {
				return nil
			})
		}()
		deadline = time.Now().Add(2 * time.Second)
		for {
			p.batchMu.Lock()
			n := len(p.pendingUpdates)
			p.batchMu.Unlock()
			if n == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for waiter #3 to queue")
			}
			time.Sleep(time.Millisecond)
		}

		// Cancel leader #1 so handoffUpdateLeader promotes waiter #2 (setting req.leading=true),
		// and concurrently cancel acqCtx2 while waiter #3 remains queued to receive handoff.
		l1Cancel()
		acqCancel2()
		select {
		case err := <-l1Done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("leader #1 err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("leader #1 hung on cancel")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		for i, ch := range []chan error{w2Done, w3Done} {
			select {
			case err := <-ch:
				if i == 0 {
					if err != nil && !errors.Is(err, ErrBusy) {
						t.Fatalf("waiter #2 unexpected err = %v, want nil or ErrBusy", err)
					}
				} else if err != nil {
					t.Fatalf("waiter #3 err = %v, want nil", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("waiter #%d hung on promotion/handoff", i+2)
			}
		}
		if err := p.Update(ctx, func(_ PageReadWriter) error { return nil }); err != nil {
			t.Fatalf("Update after promotion cancel: %v", err)
		}

		// (c) noWait=true hitting MaxWALSizeBytes with active reader returns ErrWALSizeLimitExceeded.
		pCap := openFreelistTestPager(t, newTestSimFS(t, 4096, simvfs.FaultConfig{}), "wal_cap.db", Options{
			CacheSizeBytes:        MinCacheFrames * page.PageSize,
			MaxWALSizeBytes:       WALHeaderSize + 1,
			DisableAutoCheckpoint: true,
		})
		defer func() { _ = pCap.Close() }()
		if err := pCap.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("seed wal_cap: %v", err)
		}
		rtx, err := pCap.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead: %v", err)
		}
		defer func() { _ = rtx.Close() }()
		if err := pCap.UpdateWithLockWait(ctx, ctx, true, func(_ PageReadWriter) error {
			return nil
		}); !errors.Is(err, ErrWALSizeLimitExceeded) {
			t.Fatalf("noWait over MaxWALSizeBytes = %v, want ErrWALSizeLimitExceeded", err)
		}
	})
}

func TestBackupIncompatibleOverwriteRenameFailurePreservesOldDBAndWAL(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(77)

	pSrc := openFreelistTestPager(t, fs, "incomp_src.db", Options{
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		DisableAutoCheckpoint: true,
	})
	_ = allocPages(t, pSrc, 1)

	pDst, err := Open(ctx, "incomp_dst.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	_ = allocPages(t, pDst, 2) // committed in incomp_dst.db-wal.
	_ = pDst.Close()

	renameErr := errors.New("injected rename failure")
	if err := pSrc.BackupTo(ctx, &failRenameFS{FS: fs, err: renameErr}, "incomp_dst.db"); !errors.Is(
		err,
		renameErr,
	) {
		t.Fatalf("BackupTo with failing Rename = %v, want renameErr", err)
	}

	// Old destination DB + WAL MUST remain intact with all 3 pages (page 0 + 2 allocated).
	pCheck, err := Open(ctx, "incomp_dst.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
	if err != nil {
		t.Fatalf("reopen incomp_dst after failed Rename: %v", err)
	}
	if err := pCheck.View(ctx, func(rtx *ReadTx) error {
		if rtx.TotalPages() != 3 {
			return fmt.Errorf("incomp_dst TotalPages = %d, want 3 (WAL lost!)", rtx.TotalPages())
		}
		return nil
	}); err != nil {
		t.Fatalf("verify incomp_dst: %v", err)
	}
	_ = pCheck.Close()
	_ = pSrc.Close()
}

func TestBackupToRejectsSymlinkTempFileOnOSFS(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")
	victimPath := filepath.Join(dir, "victim.txt")
	tmpPath := dstPath + ".bkp.tmp"

	if err := os.WriteFile(victimPath, []byte("do-not-clobber"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victimPath, tmpPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	p, err := Open(ctx, srcPath, Options{})
	if err != nil {
		t.Fatalf("Open osfs src: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.BackupTo(ctx, nil, dstPath); err == nil {
		t.Fatalf("expected BackupTo to reject symlink .bkp.tmp, got nil")
	}
	got, err := os.ReadFile(victimPath)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(got) != "do-not-clobber" {
		t.Fatalf("victim file clobbered: got %q, want %q", got, "do-not-clobber")
	}
}
