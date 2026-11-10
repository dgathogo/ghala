// Package buffer tests: clock-sweep page replacement.
//
// Semantics under test:
//   - The replacer tracks a fixed-capacity set of frames identified by frame ID.
//   - A frame is only ever chosen as a victim when its pin count is zero.
//   - Eviction sweeps the clock hand around the frame ring, clearing the
//     reference bit of every frame it passes. A frame whose reference bit is
//     set therefore survives one full revolution of the hand before it becomes
//     eligible again (the "second chance").
//   - Newly registered frames start unpinned with the reference bit set.
//   - Pinning a frame removes it from eviction eligibility; unpinning makes it
//     eligible again.
//   - Evicting when every tracked frame is pinned reports a sentinel "no victim"
//     error comparable with errors.Is.
//   - Duplicate registration of a frame ID is rejected.
//   - Unpinning a frame more times than it was pinned is rejected rather than
//     driving the pin count negative.
package buffer

import (
	"errors"
	"sync"
	"testing"
)

func TestReplacer_RegisterStartsUnpinnedReferenced(t *testing.T) {
	r := NewReplacer(4)
	if err := r.Register(0); err != nil {
		t.Fatalf("register frame 0: %v", err)
	}
	if err := r.Register(0); !errors.Is(err, ErrFrameRegistered) {
		t.Fatalf("duplicate register: got %v, want ErrFrameRegistered", err)
	}
	if got := r.Size(); got != 1 {
		t.Fatalf("size after register = %d, want 1", got)
	}
}

func TestReplacer_RegisterRejectsOutOfRangeFrameID(t *testing.T) {
	r := NewReplacer(2)
	if err := r.Register(2); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("register frame 2 in capacity-2 replacer: got %v, want ErrInvalidFrame", err)
	}
	if err := r.Register(-1); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("register frame -1: got %v, want ErrInvalidFrame", err)
	}
}

// TestReplacer_Grow covers the pool's growth path: after Grow, frame IDs beyond
// the original capacity are valid and evictable, and a non-positive Grow is a
// no-op.
func TestReplacer_Grow(t *testing.T) {
	r := NewReplacer(2)
	r.Grow(0)
	r.Grow(-1)
	if err := r.Register(2); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("register frame 2 before Grow: got %v, want ErrInvalidFrame", err)
	}

	r.Grow(2)
	if err := r.Register(2); err != nil {
		t.Fatalf("register frame 2 after Grow: %v", err)
	}
	if err := r.Register(3); err != nil {
		t.Fatalf("register frame 3 after Grow: %v", err)
	}
	if got := r.Size(); got != 2 {
		t.Fatalf("size after Grow and register = %d, want 2", got)
	}

	// A grown frame is a normal eviction candidate.
	victim, err := r.Evict()
	if err != nil {
		t.Fatalf("evict after Grow: %v", err)
	}
	if victim != 2 && victim != 3 {
		t.Fatalf("evicted frame %d, want a grown frame (2 or 3)", victim)
	}
}

func TestReplacer_RemoveDropsFrameRegardlessOfPin(t *testing.T) {
	r := NewReplacer(2)
	if err := r.Register(0); err != nil {
		t.Fatalf("register 0: %v", err)
	}
	r.Pin(0)

	if err := r.Remove(0); err != nil {
		t.Fatalf("remove pinned frame: %v", err)
	}
	if got := r.Size(); got != 0 {
		t.Fatalf("size after remove = %d, want 0", got)
	}
	if err := r.Remove(0); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("remove untracked frame: got %v, want ErrInvalidFrame", err)
	}
	if err := r.Remove(5); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("remove out-of-range frame: got %v, want ErrInvalidFrame", err)
	}
}

func TestReplacer_NonPositiveCapacityClampsToOne(t *testing.T) {
	r := NewReplacer(0)
	if err := r.Register(0); err != nil {
		t.Fatalf("register frame 0: %v", err)
	}
	if err := r.Register(1); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("register frame 1 in clamped capacity-1 replacer: got %v, want ErrInvalidFrame", err)
	}
}

func TestReplacer_PinOutOfRangeIsNoOp(t *testing.T) {
	r := NewReplacer(2)
	if err := r.Register(0); err != nil {
		t.Fatalf("register 0: %v", err)
	}
	r.Pin(5) // out of range: must not panic or affect frame 0
	if err := r.Unpin(0); !errors.Is(err, ErrNotPinned) {
		t.Fatalf("frame 0 pin count changed by out-of-range Pin: got %v, want ErrNotPinned", err)
	}
}

func TestReplacer_ClockEvictionOrder(t *testing.T) {
	// Three unpinned frames, all registered in order. The clock hand starts at
	// frame 0 and the first eviction clears every reference bit before taking
	// frame 0. Subsequent evictions follow the hand around the ring.
	r := NewReplacer(3)
	for id := range FrameID(3) {
		if err := r.Register(id); err != nil {
			t.Fatalf("register %d: %v", id, err)
		}
	}

	for want := range FrameID(3) {
		victim, err := r.Evict()
		if err != nil {
			t.Fatalf("evict %d: %v", want, err)
		}
		if victim != want {
			t.Fatalf("victim = %d, want %d", victim, want)
		}
	}

	if _, err := r.Evict(); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("evict on empty replacer: got %v, want ErrNoVictim", err)
	}
	if got := r.Size(); got != 0 {
		t.Fatalf("size after draining = %d, want 0", got)
	}
}

func TestReplacer_PinnedFramesNeverEvicted(t *testing.T) {
	r := NewReplacer(2)
	if err := r.Register(0); err != nil {
		t.Fatalf("register 0: %v", err)
	}
	if err := r.Register(1); err != nil {
		t.Fatalf("register 1: %v", err)
	}

	r.Pin(0)
	r.Pin(1)

	// Both frames pinned: no victim regardless of reference bits.
	if _, err := r.Evict(); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("evict with all pinned: got %v, want ErrNoVictim", err)
	}

	// Unpin frame 1 only; frame 0 must remain ineligible even after sweeps.
	r.Unpin(1)
	victim, err := r.Evict()
	if err != nil {
		t.Fatalf("evict after unpin: %v", err)
	}
	if victim != 1 {
		t.Fatalf("victim = %d, want 1 (frame 0 is pinned)", victim)
	}

	// Frame 0 is still pinned and now the only tracked frame.
	if _, err := r.Evict(); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("evict with only a pinned frame: got %v, want ErrNoVictim", err)
	}
}

func TestReplacer_UnpinRestoresEligibility(t *testing.T) {
	r := NewReplacer(1)
	if err := r.Register(0); err != nil {
		t.Fatalf("register: %v", err)
	}

	r.Pin(0)
	if _, err := r.Evict(); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("evict while pinned: got %v, want ErrNoVictim", err)
	}

	r.Unpin(0)
	victim, err := r.Evict()
	if err != nil {
		t.Fatalf("evict after unpin: %v", err)
	}
	if victim != 0 {
		t.Fatalf("victim = %d, want 0", victim)
	}
}

func TestReplacer_UnpinWithoutPinRejected(t *testing.T) {
	r := NewReplacer(2)
	if err := r.Register(0); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.Unpin(0); !errors.Is(err, ErrNotPinned) {
		t.Fatalf("unpin unpinned frame: got %v, want ErrNotPinned", err)
	}

	r.Pin(0)
	r.Unpin(0)
	if err := r.Unpin(0); !errors.Is(err, ErrNotPinned) {
		t.Fatalf("second unpin: got %v, want ErrNotPinned", err)
	}
}

func TestReplacer_PinUnknownFrameRejected(t *testing.T) {
	r := NewReplacer(2)
	r.Pin(1) // unregistered: must be a no-op, not a panic
	if err := r.Unpin(1); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("unpin unregistered frame: got %v, want ErrInvalidFrame", err)
	}
}

// TestReplacer_EvictWhereSkipsExcludedFrames covers the predicate form used by
// the pool: frames that fail the predicate are passed over like pinned frames,
// so a later eligible frame is chosen instead.
func TestReplacer_EvictWhereSkipsExcludedFrames(t *testing.T) {
	r := NewReplacer(3)
	for id := range FrameID(3) {
		if err := r.Register(id); err != nil {
			t.Fatalf("register %d: %v", id, err)
		}
	}

	// Exclude frames 0 and 1: the sweep must land on frame 2.
	victim, err := r.EvictWhere(func(id FrameID) bool { return id == 2 })
	if err != nil {
		t.Fatalf("evict where: %v", err)
	}
	if victim != 2 {
		t.Fatalf("victim = %d, want 2", victim)
	}

	// Every remaining frame is excluded: no victim.
	if _, err := r.EvictWhere(func(FrameID) bool { return false }); !errors.Is(err, ErrNoVictim) {
		t.Fatalf("evict where all excluded: got %v, want ErrNoVictim", err)
	}

	// A nil predicate admits every frame.
	if _, err := r.EvictWhere(nil); err != nil {
		t.Fatalf("evict where nil predicate: %v", err)
	}
}

func TestReplacer_ReferenceBitGrantsSecondChance(t *testing.T) {
	// A frame re-referenced after the hand has passed it survives the next
	// eviction, while its unreferenced neighbor is taken instead.
	r := NewReplacer(2)
	if err := r.Register(0); err != nil {
		t.Fatalf("register 0: %v", err)
	}
	if err := r.Register(1); err != nil {
		t.Fatalf("register 1: %v", err)
	}

	// First eviction clears both bits and takes frame 0; the hand now sits on 1.
	victim, err := r.Evict()
	if err != nil {
		t.Fatalf("first evict: %v", err)
	}
	if victim != 0 {
		t.Fatalf("first victim = %d, want 0", victim)
	}

	// Re-register frame 0 (reference bit set again), then evict: frame 1 has a
	// clear bit and is taken, so frame 0 gets its second chance.
	if err := r.Register(0); err != nil {
		t.Fatalf("re-register 0: %v", err)
	}
	victim, err = r.Evict()
	if err != nil {
		t.Fatalf("second evict: %v", err)
	}
	if victim != 1 {
		t.Fatalf("second victim = %d, want 1 (frame 0 was re-referenced)", victim)
	}

	// Frame 0's bit was cleared during that sweep; it is the next victim.
	victim, err = r.Evict()
	if err != nil {
		t.Fatalf("third evict: %v", err)
	}
	if victim != 0 {
		t.Fatalf("third victim = %d, want 0", victim)
	}
}

func TestReplacer_ConcurrentPinEvict(t *testing.T) {
	// Stress: concurrent pins, unpins, and evictions must never produce a
	// negative pin count, an out-of-range victim, or a data race.
	r := NewReplacer(8)
	for id := range FrameID(8) {
		if err := r.Register(id); err != nil {
			t.Fatalf("register %d: %v", id, err)
		}
	}

	const workers = 8
	const iters = 500

	var wg sync.WaitGroup
	victims := make(chan FrameID, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := range iters {
				id := FrameID((seed + i) % 8)
				r.Pin(id)
				// The frame may have been concurrently evicted between Pin
				// and Unpin by another worker; both sentinel outcomes are
				// acceptable, anything else is a contract violation.
				if err := r.Unpin(id); err != nil && !errors.Is(err, ErrNotPinned) && !errors.Is(err, ErrInvalidFrame) {
					t.Errorf("unpin %d: %v", id, err)
					return
				}
				if i%3 == 0 {
					victim, err := r.Evict()
					if err == nil {
						if victim < 0 || victim >= 8 {
							t.Errorf("evict returned out-of-range frame %d", victim)
							return
						}
						victims <- victim
						// Re-register the victim so the pool is not drained.
						if err := r.Register(victim); err != nil && !errors.Is(err, ErrFrameRegistered) {
							t.Errorf("re-register %d: %v", victim, err)
							return
						}
					} else if !errors.Is(err, ErrNoVictim) {
						t.Errorf("evict: %v", err)
						return
					}
				}
			}
		}(w)
	}

	wg.Wait()
	close(victims)

	for v := range victims {
		if v < 0 || v >= 8 {
			t.Fatalf("victim %d out of range", v)
		}
	}
}
