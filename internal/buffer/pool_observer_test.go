package buffer

// Contract tests for the buffer pool observer seam.
//
// Semantics under test:
//   - Every FetchPage is reported exactly once: a hit when the page is served
//     from a resident frame, a miss when storage I/O is required. A fetch that
//     fails for lack of a victim still counts as a miss.
//   - Evicting a resident frame is reported once the victim leaves the pool;
//     a dirty victim's successful write-back is reported as a flush.
//   - A flush refused by the durability tripwire is reported as a refusal and
//     never as a flush.
//   - FlushAllDurable writes every dirty frame the tripwire allows, skips
//     refused frames without failing, and reports each outcome. The strict
//     FlushAll still fails on any refusal.
//   - A pool without an observer behaves exactly as before.

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// recordingObserver counts observer callbacks. The pool invokes the observer
// while holding its own lock, so plain ints are safe: tests read the counts
// only after the pool operations have returned.
type recordingObserver struct {
	hits, misses, evicts, flushes, refusals int
}

func (o *recordingObserver) OnPoolHit()      { o.hits++ }
func (o *recordingObserver) OnPoolMiss()     { o.misses++ }
func (o *recordingObserver) OnPageEvict()    { o.evicts++ }
func (o *recordingObserver) OnPageFlush()    { o.flushes++ }
func (o *recordingObserver) OnFlushRefusal() { o.refusals++ }

func newObservedPool(t *testing.T, capacity int) (*Pool, *recordingObserver) {
	t.Helper()
	p, err := NewPool(storage.NewMemIO(), capacity)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	obs := &recordingObserver{}
	p.SetObserver(obs)
	return p, obs
}

func TestPoolObserver_HitAndMiss(t *testing.T) {
	p, obs := newObservedPool(t, 4)
	seedPage(t, p.io, 7, 0x11)

	if _, err := p.FetchPage(7); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if err := p.UnpinPage(7, false); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if _, err := p.FetchPage(7); err != nil {
		t.Fatalf("second fetch: %v", err)
	}

	if obs.hits != 1 || obs.misses != 1 {
		t.Fatalf("after fetch-miss-unpin-fetch: hits=%d misses=%d, want 1/1", obs.hits, obs.misses)
	}
}

func TestPoolObserver_EvictionFlushesDirtyVictim(t *testing.T) {
	p, obs := newObservedPool(t, 1)

	id, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	if err := p.UnpinPage(id, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	// The pool is at capacity: allocating a second page must evict the dirty
	// victim, writing it back first.
	id2, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("second NewPage: %v", err)
	}
	if err := p.UnpinPage(id2, true); err != nil {
		t.Fatalf("unpin second: %v", err)
	}

	if obs.evicts != 1 || obs.flushes != 1 {
		t.Fatalf("after eviction: evicts=%d flushes=%d, want 1/1", obs.evicts, obs.flushes)
	}
	if obs.refusals != 0 || obs.misses != 0 || obs.hits != 0 {
		t.Fatalf("unexpected extra events: %+v", obs)
	}

	// The victim was written back, so re-fetching it is a storage miss, and
	// the frame that comes back must not be dirty.
	refetched, err := p.FetchPage(id)
	if err != nil {
		t.Fatalf("refetch evicted page: %v", err)
	}
	if refetched.IsDirty() {
		t.Error("refetched victim frame is dirty; write-back did not clear it")
	}
}

func TestPoolObserver_FlushRefusal(t *testing.T) {
	p, obs := newObservedPool(t, 2)
	p.SetDurableLSNProvider(func() uint64 { return 0 })

	id, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	if err := p.UnpinPage(id, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	// LSN 0 means the mutation's WAL frame does not exist yet: the tripwire
	// must refuse the write and the observer must see a refusal, not a flush.
	if err := p.FlushPage(id); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("FlushPage = %v, want ErrWALNotDurable", err)
	}
	if obs.refusals != 1 || obs.flushes != 0 {
		t.Fatalf("after refusal: refusals=%d flushes=%d, want 1/0", obs.refusals, obs.flushes)
	}
}

func TestFlushAllDurable_SkipsRefusedFrames(t *testing.T) {
	p, obs := newObservedPool(t, 4)
	p.SetDurableLSNProvider(func() uint64 { return 100 })

	// Page A carries an LSN the tripwire covers; page B does not.
	idA, fA, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage A: %v", err)
	}
	fA.SetLSN(50)
	if err := p.UnpinPage(idA, true); err != nil {
		t.Fatalf("unpin A: %v", err)
	}
	idB, fB, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage B: %v", err)
	}
	fB.SetLSN(200)
	if err := p.UnpinPage(idB, true); err != nil {
		t.Fatalf("unpin B: %v", err)
	}

	if err := p.FlushAllDurable(); err != nil {
		t.Fatalf("FlushAllDurable = %v, want nil (refusals are skipped, not fatal)", err)
	}
	if obs.flushes != 1 || obs.refusals != 1 {
		t.Fatalf("after FlushAllDurable: flushes=%d refusals=%d, want 1/1", obs.flushes, obs.refusals)
	}
	if fA.IsDirty() {
		t.Error("flushable frame stayed dirty")
	}
	if !fB.IsDirty() {
		t.Error("refused frame lost its dirty flag")
	}

	// The strict sweep still refuses: it must never silently skip.
	if err := p.FlushAll(); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("FlushAll = %v, want ErrWALNotDurable", err)
	}
}

func TestPoolWithoutObserver_Unchanged(t *testing.T) {
	p, err := NewPool(storage.NewMemIO(), 2)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	if err := p.UnpinPage(id, true); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if err := p.FlushPage(id); err != nil {
		t.Fatalf("FlushPage: %v", err)
	}
	if f.IsDirty() {
		t.Error("frame stayed dirty after flush")
	}
}
