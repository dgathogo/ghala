package buffer

import (
	"errors"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract: DeletePage refuses to evict and reset a frame with active pins.
func TestPool_DeletePageRejectsPinnedFrame(t *testing.T) {
	io := storage.NewMemIO()
	p, err := NewPool(io, 4)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	id, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	if err := p.DeletePage(id); !errors.Is(err, ErrPagePinned) {
		t.Fatalf("DeletePage pinned = %v, want ErrPagePinned", err)
	}
	if err := p.UnpinPage(id, false); err != nil {
		t.Fatalf("UnpinPage: %v", err)
	}
	if err := p.DeletePage(id); err != nil {
		t.Fatalf("DeletePage unpinned: %v", err)
	}
}

// Contract: MarkCleanUpTo clears frames at or below maxLSN and keeps frames
// re-dirtied with a higher LSN dirty.
func TestPool_MarkCleanUpToRespectsLSN(t *testing.T) {
	io := storage.NewMemIO()
	p, err := NewPool(io, 4)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	id1, f1, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage 1: %v", err)
	}
	f1.SetLSN(10)
	_ = p.UnpinPage(id1, true)

	id2, f2, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage 2: %v", err)
	}
	f2.SetLSN(20)
	_ = p.UnpinPage(id2, true)

	p.MarkCleanUpTo([]page.ID{id1, id2}, 15)

	if f1.IsDirty() {
		t.Fatalf("frame 1 (LSN 10 <= 15) should be clean")
	}
	if !f2.IsDirty() {
		t.Fatalf("frame 2 (LSN 20 > 15) should remain dirty")
	}
}

// Contract: Replacer.Pin sets the reference bit so recently pinned frames
// survive a clock sweep ahead of colder frames.
func TestReplacer_PinSetsReferenceBit(t *testing.T) {
	r3 := NewReplacer(3)
	_ = r3.Register(0)
	_ = r3.Register(1)
	_ = r3.Register(2)
	// First Evict clears ref on 0, 1, 2, then evicts 0 (hand moves to 1).
	// Now 1 and 2 have referenced=false.
	v, err := r3.Evict()
	if err != nil || v != 0 {
		t.Fatalf("first Evict = (%d, %v), want (0, nil)", v, err)
	}
	// Pin and unpin 1 so it becomes hot (referenced=true).
	r3.Pin(1)
	if err := r3.Unpin(1); err != nil {
		t.Fatalf("Unpin(1): %v", err)
	}
	// Next Evict must skip hot frame 1 and evict cold frame 2.
	v, err = r3.Evict()
	if err != nil || v != 2 {
		t.Fatalf("second Evict = (%d, %v), want (2, nil)", v, err)
	}
}

// Contract: concurrent Grow and Register/Pin/Unpin/Remove on Replacer never race.
func TestReplacer_ConcurrentGrowNoRace(t *testing.T) {
	r := NewReplacer(2)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 10 {
			r.Grow(2)
		}
	})
	wg.Go(func() {
		for i := range FrameID(20) {
			_ = r.Register(i)
			r.Pin(i)
			_ = r.Unpin(i)
			_ = r.Remove(i)
		}
	})
	wg.Wait()
}
