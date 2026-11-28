package buffer

import (
	"errors"
	"testing"
)

// Contract tests for the durability gate over unstamped frames:
//
// - A dirty frame whose LSN has never been stamped (LSN 0) must never be
//   written to storage while a durability provider is wired: LSN 0 means the
//   page was mutated but its WAL frame does not exist yet, so persisting it
//   would put uncommitted rows on disk. Flush and eviction both refuse.
// - Once the frame's LSN is stamped and covered by the durable WAL LSN, the
//   frame flushes normally.
// - PinCount reports the number of outstanding pins on a resident page and
//   rejects unknown pages.

func TestPool_UnstampedDirtyFrameIsNeverWritten(t *testing.T) {
	p, io := newTestPool(t, 1)
	var durable uint64
	p.SetDurableLSNProvider(func() uint64 { return durable })

	id, f, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	f.Data()[0] = 0xFF
	if err := p.UnpinPage(id, true); err != nil {
		t.Fatalf("UnpinPage: %v", err)
	}

	// The frame is dirty with no stamped LSN: flushing it would persist a
	// mutation whose WAL frame does not exist.
	if err := p.FlushPage(id); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("FlushPage of unstamped dirty frame = %v, want ErrWALNotDurable", err)
	}

	// Eviction must refuse for the same reason: the only frame is the
	// unstamped dirty one, so fetching another page must fail.
	if _, err := p.FetchPage(9999); !errors.Is(err, ErrWALNotDurable) {
		t.Fatalf("fetch forcing eviction of unstamped frame = %v, want ErrWALNotDurable", err)
	}
	if got := io.writes.Load(); got != 0 {
		t.Fatalf("unstamped frame reached storage %d times, want 0", got)
	}

	// Stamping the LSN and advancing durability makes the frame flushable.
	p.mu.Lock()
	fid := p.pageTable[id]
	p.frames[fid].SetLSN(5)
	p.mu.Unlock()
	durable = 5
	if err := p.FlushPage(id); err != nil {
		t.Fatalf("FlushPage after stamp: %v", err)
	}
}

func TestPool_PinCount(t *testing.T) {
	p, _ := newTestPool(t, 2)

	id, _, err := p.NewPage()
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	if n, err := p.PinCount(id); err != nil || n != 1 {
		t.Fatalf("PinCount after NewPage = %d, %v; want 1, nil", n, err)
	}

	if _, err := p.FetchPage(id); err != nil {
		t.Fatalf("FetchPage: %v", err)
	}
	if n, _ := p.PinCount(id); n != 2 {
		t.Fatalf("PinCount after fetch = %d, want 2", n)
	}

	if err := p.UnpinPage(id, false); err != nil {
		t.Fatalf("UnpinPage: %v", err)
	}
	if n, _ := p.PinCount(id); n != 1 {
		t.Fatalf("PinCount after unpin = %d, want 1", n)
	}
	if err := p.UnpinPage(id, false); err != nil {
		t.Fatalf("UnpinPage: %v", err)
	}
	if n, _ := p.PinCount(id); n != 0 {
		t.Fatalf("PinCount after second unpin = %d, want 0", n)
	}

	if _, err := p.PinCount(9999); !errors.Is(err, ErrPageNotInPool) {
		t.Fatalf("PinCount of unknown page = %v, want ErrPageNotInPool", err)
	}
}
