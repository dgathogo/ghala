package pager

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

func openBeforeCommitTestPager(t *testing.T, name string) *Pager {
	t.Helper()
	p, err := Open(t.Context(), name, Options{
		FS:         vfs.NewMemFS(),
		Durability: DurabilityProcessCrash,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return p
}

func TestWriteTx_BeforeCommit_OrderEmptyTxAndError(t *testing.T) {
	ctx := t.Context()
	p := openBeforeCommitTestPager(t, "before_commit.db")

	// Seed one page first.
	var pid page.ID
	if err := p.Update(ctx, func(rw PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		pid = w.ID()
		w.Payload()[0] = 0x11
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed alloc: %v", err)
	}

	// 1. BeforeCommit runs BEFORE the empty-tx fast-path: a tx that performs writes ONLY
	// inside BeforeCommit must durably persist those page writes.
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx1: %v", err)
	}
	tx1.BeforeCommit(func(cbCtx context.Context) error {
		w, werr := tx1.WritePage(cbCtx, pid)
		if werr != nil {
			return werr
		}
		w.Payload()[0] = 0x22
		w.Release()
		return nil
	})
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit tx1: %v", err)
	}
	if err := p.View(ctx, func(rtx *ReadTx) error {
		v, rerr := rtx.ReadPage(ctx, pid)
		if rerr != nil {
			return rerr
		}
		defer v.Release()
		if v.Payload()[0] != 0x22 {
			t.Fatalf("after tx1 BeforeCommit, byte[0] = 0x%x, want 0x22", v.Payload()[0])
		}
		return nil
	}); err != nil {
		t.Fatalf("View after tx1: %v", err)
	}

	// 2. RollbackTo rewinds BeforeCommit callbacks registered after the savepoint.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	var keptRan, rewoundRan atomic.Int32
	tx2.BeforeCommit(func(cbCtx context.Context) error {
		keptRan.Add(1)
		w, werr := tx2.WritePage(cbCtx, pid)
		if werr != nil {
			return werr
		}
		w.Payload()[1] = 0xAA
		w.Release()
		return nil
	})
	if err := tx2.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	tx2.BeforeCommit(func(context.Context) error {
		rewoundRan.Add(1)
		return nil
	})
	if err := tx2.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo: %v", err)
	}
	// FlushBeforeCommit invokes only kept callback mid-tx without clearing it.
	if err := tx2.FlushBeforeCommit(ctx); err != nil {
		t.Fatalf("FlushBeforeCommit: %v", err)
	}
	if keptRan.Load() != 1 || rewoundRan.Load() != 0 {
		t.Fatalf("after FlushBeforeCommit: kept=%d rewound=%d, want (1, 0)", keptRan.Load(), rewoundRan.Load())
	}
	// Respects canceled ctx on FlushBeforeCommit.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(tx2.FlushBeforeCommit(cCtx), context.Canceled) {
		t.Fatalf("FlushBeforeCommit canceled ctx did not return context.Canceled")
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}
	if keptRan.Load() != 2 || rewoundRan.Load() != 0 {
		t.Fatalf("after Commit tx2: kept=%d rewound=%d, want (2, 0)", keptRan.Load(), rewoundRan.Load())
	}

	// 3. BeforeCommit error aborts, rolls back changes, and releases writeSem.
	sentinel := errors.New("before commit failed")
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx3: %v", err)
	}
	tx3.BeforeCommit(func(cbCtx context.Context) error {
		w, werr := tx3.WritePage(cbCtx, pid)
		if werr != nil {
			return werr
		}
		w.Payload()[0] = 0x99
		w.Release()
		return sentinel
	})
	if err := tx3.Commit(ctx); !errors.Is(err, sentinel) {
		t.Fatalf("Commit tx3 err = %v, want %v", err, sentinel)
	}

	// 4. Rollback clears BeforeCommit callbacks.
	tx4, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx4: %v", err)
	}
	var rolledBackRan atomic.Int32
	tx4.BeforeCommit(func(context.Context) error {
		rolledBackRan.Add(1)
		return nil
	})
	if err := tx4.Rollback(); err != nil {
		t.Fatalf("Rollback tx4: %v", err)
	}
	if rolledBackRan.Load() != 0 {
		t.Fatalf("Rollback invoked BeforeCommit callback")
	}

	// 5. BeforeCommit leaking a page pin fails Commit with ErrPinnedPages and rolls back cleanly.
	tx5, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx5: %v", err)
	}
	tx5.BeforeCommit(func(cbCtx context.Context) error {
		_, rerr := tx5.ReadPage(cbCtx, pid)
		return rerr
	})
	if err := tx5.Commit(ctx); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("Commit tx5 err = %v, want ErrPinnedPages", err)
	}
	if tx5.IsActive() {
		t.Fatal("tx5.IsActive() = true after BeforeCommit pin-leak rollback, want false")
	}

	// 6. OnSavepointRollback fires on savepoint rollback and is discarded on ReleaseSavepoint.
	tx6, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx6: %v", err)
	}
	if !tx6.IsActive() {
		t.Fatal("tx6.IsActive() = false while active")
	}
	var keptRB, rewoundRB atomic.Int32
	if err := tx6.Savepoint(ctx, "outer"); err != nil {
		t.Fatalf("Savepoint outer: %v", err)
	}
	tx6.OnSavepointRollback(func() { keptRB.Add(1) })
	if err := tx6.Savepoint(ctx, "inner"); err != nil {
		t.Fatalf("Savepoint inner: %v", err)
	}
	tx6.OnSavepointRollback(func() { rewoundRB.Add(1) })
	if err := tx6.RollbackTo(ctx, "inner"); err != nil {
		t.Fatalf("RollbackTo inner: %v", err)
	}
	if rewoundRB.Load() != 1 || keptRB.Load() != 0 {
		t.Fatalf("after inner rollback: rewound=%d kept=%d, want (1, 0)", rewoundRB.Load(), keptRB.Load())
	}
	tx6.OnSavepointRollback(func() { rewoundRB.Add(1) })
	if err := tx6.ReleaseSavepoint("outer"); err != nil {
		t.Fatalf("ReleaseSavepoint outer: %v", err)
	}
	if err := tx6.Commit(ctx); err != nil {
		t.Fatalf("Commit tx6: %v", err)
	}
	if tx6.IsActive() {
		t.Fatal("tx6.IsActive() = true after Commit")
	}
	if rewoundRB.Load() != 1 || keptRB.Load() != 0 {
		t.Fatalf("after ReleaseSavepoint + Commit: rewound=%d kept=%d, want (1, 0)", rewoundRB.Load(), keptRB.Load())
	}

	// Subsequent writer succeeds and sees tx1/tx2 state (not tx3/tx5).
	if err := p.View(ctx, func(rtx *ReadTx) error {
		v, rerr := rtx.ReadPage(ctx, pid)
		if rerr != nil {
			return rerr
		}
		defer v.Release()
		if v.Payload()[0] != 0x22 || v.Payload()[1] != 0xAA {
			t.Fatalf("unexpected page state after aborted txs: [0]=0x%x [1]=0x%x", v.Payload()[0], v.Payload()[1])
		}
		return nil
	}); err != nil {
		t.Fatalf("final View: %v", err)
	}
}
