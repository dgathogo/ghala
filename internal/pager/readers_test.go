package pager

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

func openHelperReader(p *Pager) (*ReadTx, error) {
	return p.BeginRead()
}

func TestActiveReadersSnapshot_AgeBlockingAndStacks(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	t.Run("stacks_off", func(t *testing.T) {
		p, err := Open(ctx, "readers_off.db", Options{
			FS:                    vfs.NewMemFS(),
			DisableAutoCheckpoint: true,
			Now:                   nowFn,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = p.Close() }()

		if snap := p.ActiveReadersSnapshot(); len(snap) != 0 {
			t.Fatalf("expected empty snapshot, got %+v", snap)
		}

		r1, err := openHelperReader(p)
		if err != nil {
			t.Fatalf("BeginRead r1: %v", err)
		}
		defer func() { _ = r1.Close() }()

		now = now.Add(25 * time.Millisecond)
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
			if aerr != nil {
				return aerr
			}
			wp.Release()
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}

		r2, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead r2: %v", err)
		}
		defer func() { _ = r2.Close() }()

		now = now.Add(10 * time.Millisecond)
		snap := p.ActiveReadersSnapshot()
		if len(snap) != 2 {
			t.Fatalf("snap len = %d, want 2: %+v", len(snap), snap)
		}
		if snap[0].ReaderID != r1.ID() || snap[1].ReaderID != r2.ID() || snap[1].ReaderID <= snap[0].ReaderID {
			t.Fatalf("unexpected reader IDs: snap=%+v r1=%d r2=%d", snap, r1.ID(), r2.ID())
		}
		if snap[0].Age != 35*time.Millisecond || snap[1].Age != 10*time.Millisecond {
			t.Fatalf("unexpected reader ages: %+v", snap)
		}
		if !snap[0].BlockingCheckpointStage1 || snap[1].BlockingCheckpointStage1 {
			t.Fatalf("unexpected BlockingCheckpointStage1 flags: %+v", snap)
		}
		if !snap[0].BlockingWALReset || !snap[1].BlockingWALReset {
			t.Fatalf("expected BlockingWALReset=true while WAL non-empty, got %+v", snap)
		}
		if snap[0].Stack != "" || snap[1].Stack != "" {
			t.Fatalf("expected empty stacks when TrackReaderStacks=false, got %+v", snap)
		}
		if unsafe.Sizeof(r1.stackPCs) > 24 {
			t.Fatalf("ReadTx.stackPCs inline size = %d, want <= 24 (slice header only)", unsafe.Sizeof(r1.stackPCs))
		}
		if r1.stackPCs != nil || r2.stackPCs != nil {
			t.Fatalf("expected nil stackPCs when TrackReaderStacks=false, got %v / %v", r1.stackPCs, r2.stackPCs)
		}

		_ = r1.Close()
		_ = r2.Close()
		if _, err := p.Checkpoint(ctx, CheckpointRestart); err != nil {
			t.Fatalf("CheckpointRestart: %v", err)
		}
		r3, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead r3: %v", err)
		}
		snap = p.ActiveReadersSnapshot()
		if len(snap) != 1 || snap[0].BlockingCheckpointStage1 || snap[0].BlockingWALReset {
			t.Fatalf("expected non-blocking reader after WAL reset, got %+v", snap)
		}
		_ = r3.Close()
	})

	t.Run("stacks_on_and_closed", func(t *testing.T) {
		p, err := Open(ctx, "readers_on.db", Options{
			FS:                    vfs.NewMemFS(),
			DisableAutoCheckpoint: true,
			TrackReaderStacks:     true,
			Now:                   nowFn,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		r, err := openHelperReader(p)
		if err != nil {
			_ = p.Close()
			t.Fatalf("BeginRead: %v", err)
		}
		snap := p.ActiveReadersSnapshot()
		if len(snap) != 1 || !strings.Contains(snap[0].Stack, "openHelperReader") {
			_ = r.Close()
			_ = p.Close()
			t.Fatalf("expected stack containing openHelperReader, got %+v", snap)
		}
		if len(r.stackPCs) == 0 {
			_ = r.Close()
			_ = p.Close()
			t.Fatalf("expected captured stackPCs when TrackReaderStacks=true")
		}
		_ = r.Close()
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := p.ActiveReadersSnapshot(); got != nil {
			t.Fatalf("expected nil snapshot on closed pager, got %+v", got)
		}
	})
}

func TestActiveReadersSnapshot_ConcurrentRace(t *testing.T) {
	for _, trackStacks := range []bool{false, true} {
		name := "stacks_off"
		if trackStacks {
			name = "stacks_on"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			p, err := Open(ctx, "readers_race.db", Options{
				FS:                    vfs.NewMemFS(),
				DisableAutoCheckpoint: true,
				TrackReaderStacks:     trackStacks,
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = p.Close() }()

			var stop atomic.Bool
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					for !stop.Load() {
						rtx, berr := p.BeginRead()
						if berr != nil {
							return
						}
						_ = p.ActiveReadersSnapshot()
						_ = rtx.Close()
					}
				})
			}
			wg.Go(func() {
				for range 8 {
					_ = p.Update(ctx, func(rw PageReadWriter) error {
						wp, aerr := rw.AllocPage(ctx, page.KindTableLeaf)
						if aerr != nil {
							return aerr
						}
						wp.Release()
						return nil
					})
					_ = p.ActiveReadersSnapshot()
				}
				stop.Store(true)
			})
			wg.Wait()
		})
	}
}
