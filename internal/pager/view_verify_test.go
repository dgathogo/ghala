package pager

import (
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

func TestFrameVerificationStampLifecycle(t *testing.T) {
	ctx := t.Context()
	p, err := Open(ctx, "verify_stamp.db", Options{
		FS:         vfs.NewMemFS(),
		Durability: DurabilityProcessCrash,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	var pageID page.ID
	if err := p.Update(ctx, func(tx PageReadWriter) error {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		pageID = w.ID()
		if _, ok := w.Verified(1); ok {
			t.Fatalf("new page should start unverified")
		}
		w.Payload()[0] = 0x42
		w.MarkVerified(1, 123)
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("Update alloc: %v", err)
	}

	if err := p.View(ctx, func(tx *ReadTx) error {
		v, err := tx.ReadPage(ctx, pageID)
		if err != nil {
			return err
		}
		defer v.Release()
		val, ok := v.Verified(1)
		if !ok || val != 123 {
			t.Fatalf("ReadPage Verified(1) = (%d, %v), want (123, true)", val, ok)
		}
		if _, ok := v.Verified(2); ok {
			t.Fatalf("Verified(2) unexpectedly matched tag 1")
		}
		return nil
	}); err != nil {
		t.Fatalf("View 1: %v", err)
	}

	// Opening WritablePage captures pre-existing verification for the single pin,
	// clears the slot's public stamp while pinned, and invalidates on Release
	// unless MarkVerified is called again.
	if err := p.Update(ctx, func(tx PageReadWriter) error {
		w, err := tx.WritePage(ctx, pageID)
		if err != nil {
			return err
		}
		if val, ok := w.Verified(1); !ok || val != 123 {
			w.Release()
			t.Fatalf("WritablePage Verified(1) = (%d, %v), want (123, true)", val, ok)
		}
		w.Payload()[0] = 0x99
		w.Release()

		vAfter, err := tx.ReadPage(ctx, pageID)
		if err != nil {
			return err
		}
		defer vAfter.Release()
		if _, ok := vAfter.Verified(1); ok {
			t.Fatalf("raw WritablePage.Release without MarkVerified retained verification")
		}
		vAfter.MarkVerified(1, 456)
		return nil
	}); err != nil {
		t.Fatalf("Update raw modify: %v", err)
	}

	// Without overlapping pins, WritablePage captures preVerified and preserves MarkVerified on Release.
	if err := p.Update(ctx, func(tx PageReadWriter) error {
		w, err := tx.WritePage(ctx, pageID)
		if err != nil {
			return err
		}
		if val, ok := w.Verified(1); !ok || val != 456 {
			w.Release()
			t.Fatalf("WritablePage Verified(1) = (%d, %v), want (456, true)", val, ok)
		}
		w.MarkVerified(1, 457)
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("Update mark verified: %v", err)
	}

	// Aborted/rolled-back pins released via Rollback/releaseAll discard pendingVerified,
	// and RollbackTo clears post-savepoint stamps.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("Savepoint: %v", err)
	}
	w, err := tx.WritePage(ctx, pageID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("WritePage: %v", err)
	}
	w.Payload()[1] = 0x77
	w.MarkVerified(1, 789)
	w.Release()

	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("RollbackTo: %v", err)
	}
	v, err := tx.ReadPage(ctx, pageID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("ReadPage after RollbackTo: %v", err)
	}
	_, ok := v.Verified(1)
	v.Release()
	if ok {
		_ = tx.Rollback()
		t.Fatalf("RollbackTo retained post-savepoint verification stamp")
	}

	// Also leave a WritablePage pinned with MarkVerified and abort via Rollback -> releaseAll().
	wLeaked, err := tx.WritePage(ctx, pageID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("WritePage leaked: %v", err)
	}
	wLeaked.MarkVerified(1, 999)
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := p.View(ctx, func(rtx *ReadTx) error {
		vr, err := rtx.ReadPage(ctx, pageID)
		if err != nil {
			return err
		}
		defer vr.Release()
		if val, ok := vr.Verified(1); ok {
			t.Fatalf("after Rollback Verified(1) = (%d, %v), want unverified after dirty discard", val, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("View post-rollback: %v", err)
	}
}
