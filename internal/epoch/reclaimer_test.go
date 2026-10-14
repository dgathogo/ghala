// Package epoch tests: epoch-based reclamation primitives.
//
// Semantics under test:
//   - A new reclaimer starts at global epoch 1; Advance increments it.
//   - MinActiveEpoch returns the minimum epoch among active readers, or the
//     current global epoch when no readers are active.
//   - Enter registers a reader at the current epoch; Exit unregisters it.
//   - Retiring a nil buffer is a no-op.
package epoch

import "testing"

func TestReclaimer_EpochLifecycle(t *testing.T) {
	r := NewReclaimer(4)
	defer r.Close()

	if got := r.CurrentEpoch(); got != 1 {
		t.Fatalf("initial epoch = %d, want 1", got)
	}
	if got := r.Advance(); got != 2 {
		t.Fatalf("advance = %d, want 2", got)
	}
	if got := r.CurrentEpoch(); got != 2 {
		t.Fatalf("epoch after advance = %d, want 2", got)
	}
}

func TestReclaimer_MinActiveEpoch(t *testing.T) {
	r := NewReclaimer(4)
	defer r.Close()

	// No active readers: min active epoch is the global epoch.
	if got := r.MinActiveEpoch(); got != r.CurrentEpoch() {
		t.Fatalf("min active epoch with no readers = %d, want %d", got, r.CurrentEpoch())
	}

	id, epoch := r.Enter()
	if got := r.MinActiveEpoch(); got != epoch {
		t.Fatalf("min active epoch with one reader = %d, want %d", got, epoch)
	}

	r.Advance()
	// The reader still holds the older epoch, so it remains the minimum.
	if got := r.MinActiveEpoch(); got != epoch {
		t.Fatalf("min active epoch after advance = %d, want %d", got, epoch)
	}

	r.Exit(id)
	if got := r.MinActiveEpoch(); got != r.CurrentEpoch() {
		t.Fatalf("min active epoch after exit = %d, want %d", got, r.CurrentEpoch())
	}
}

func TestReclaimer_RetireNilIsNoOp(t *testing.T) {
	r := NewReclaimer(4)
	defer r.Close()

	r.Retire(nil)
	if got := r.Reclaim(); got != 0 {
		t.Fatalf("reclaim after retiring nil = %d, want 0", got)
	}
}
