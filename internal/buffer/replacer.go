// Package buffer implements the ZenithDB buffer pool: a fixed set of in-memory
// frames caching page-sized blocks read from a storage.IO backend, with
// clock-sweep eviction, pin counting, and dirty tracking.
package buffer

import (
	"errors"
	"sync"
)

// FrameID identifies a frame slot within the buffer pool. Valid IDs are in
// the range [0, capacity).
type FrameID int

var (
	// ErrNoVictim indicates no unpinned frame is available for eviction.
	ErrNoVictim = errors.New("buffer: no unpinned frame available for eviction")

	// ErrFrameRegistered indicates the frame ID already exists in the replacer.
	ErrFrameRegistered = errors.New("buffer: frame already registered")

	// ErrInvalidFrame indicates a frame ID is outside the replacer's capacity
	// or refers to a frame the replacer does not track.
	ErrInvalidFrame = errors.New("buffer: invalid frame id")

	// ErrNotPinned indicates an unpin was attempted on a frame whose pin count
	// is already zero.
	ErrNotPinned = errors.New("buffer: frame is not pinned")
)

// replacerState is the per-frame mutable state guarded by the replacer mutex.
type replacerState struct {
	pinned     int
	referenced bool
}

// Replacer implements the clock-sweep (second-chance) eviction policy.
//
// Frames are registered with the replacer when they enter the pool. Eviction
// sweeps the frames in round-robin order starting from the clock hand: a frame
// whose reference bit is set survives the sweep with its bit cleared; a frame
// with a clear reference bit and zero pin count is evicted. Pinned frames are
// never evicted.
//
// All methods are safe for concurrent use.
type Replacer struct {
	mu      sync.Mutex
	hand    FrameID
	size    int
	states  []replacerState
	tracked []bool
}

// NewReplacer creates a Replacer with capacity for the given number of frames.
func NewReplacer(capacity int) *Replacer {
	if capacity < 1 {
		capacity = 1
	}
	return &Replacer{
		states:  make([]replacerState, capacity),
		tracked: make([]bool, capacity),
	}
}

// Grow increases the replacer's capacity by n frames. The new frames start
// untracked, so they are not eviction candidates until Register is called for
// them. It is how the pool expands to hold a transaction's working set when
// that set exceeds the pool's initial capacity. A non-positive n is a no-op.
func (r *Replacer) Grow(n int) {
	if n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, make([]replacerState, n)...)
	r.tracked = append(r.tracked, make([]bool, n)...)
}

// Shrink reduces the replacer's capacity to newCap frames. The caller must have
// removed all frames with ID >= newCap beforehand.
func (r *Replacer) Shrink(newCap int) {
	if newCap < 1 {
		newCap = 1
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if newCap >= len(r.states) {
		return
	}
	r.states = r.states[:newCap]
	r.tracked = r.tracked[:newCap]
	if int(r.hand) >= newCap {
		r.hand = 0
	}
}

// Register adds a frame to the eviction pool. The frame starts unpinned with
// its reference bit set, so it will not be the immediate victim of the next
// eviction attempt. Registering an already-tracked frame returns
// ErrFrameRegistered.
func (r *Replacer) Register(id FrameID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id < 0 || int(id) >= len(r.states) {
		return ErrInvalidFrame
	}
	if r.tracked[id] {
		return ErrFrameRegistered
	}
	r.tracked[id] = true
	r.states[id] = replacerState{pinned: 0, referenced: true}
	r.size++
	return nil
}

// Pin increments the pin count of a frame, making it ineligible for eviction
// and marking it recently referenced for the clock-sweep policy.
func (r *Replacer) Pin(id FrameID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id < 0 || int(id) >= len(r.states) {
		return
	}
	if !r.tracked[id] {
		return
	}
	r.states[id].pinned++
	r.states[id].referenced = true
}

// Unpin decrements the pin count of a frame, restoring eviction eligibility
// when the count reaches zero. Unpinning a frame that is not pinned returns
// ErrNotPinned.
func (r *Replacer) Unpin(id FrameID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id < 0 || int(id) >= len(r.states) {
		return ErrInvalidFrame
	}
	if !r.tracked[id] {
		return ErrInvalidFrame
	}
	if r.states[id].pinned == 0 {
		return ErrNotPinned
	}
	r.states[id].pinned--
	return nil
}

// Evict selects the next victim using the clock-sweep algorithm. A frame is
// chosen only when its pin count is zero and its reference bit is clear; each
// frame examined with its reference bit set has the bit cleared instead. If no
// victim can be found after two full sweeps, ErrNoVictim is returned.
func (r *Replacer) Evict() (FrameID, error) {
	return r.EvictWhere(nil)
}

// EvictWhere is Evict restricted to frames for which ok reports true. A frame
// that fails ok is skipped like a pinned frame: it is never chosen, and its
// reference bit is left untouched. A nil ok admits every frame, making it
// equivalent to Evict. It lets the pool pass over a dirty frame whose WAL
// record is not yet durable and reuse a clean one instead of failing the
// eviction outright.
//
// ok is invoked while the replacer's lock is held, so it must not call back
// into the replacer.
func (r *Replacer) EvictWhere(ok func(FrameID) bool) (FrameID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	capacity := FrameID(len(r.states))
	// Two full sweeps: the first clears reference bits, the second evicts the
	// first unreferenced unpinned frame encountered.
	for range 2 {
		for step := range FrameID(len(r.states)) {
			id := (r.hand + step) % capacity
			if !r.tracked[id] || r.states[id].pinned > 0 {
				continue
			}
			if ok != nil && !ok(id) {
				continue
			}
			if r.states[id].referenced {
				r.states[id].referenced = false
				continue
			}
			// Victim found: remove from the pool and advance the hand past it.
			r.tracked[id] = false
			r.states[id] = replacerState{}
			r.size--
			r.hand = (id + 1) % capacity
			return id, nil
		}
	}
	// No victim after two sweeps: restore the reference bits cleared during the
	// first pass so the pool state is unchanged by a failed eviction.
	for id := range r.states {
		if r.tracked[id] {
			r.states[id].referenced = true
		}
	}
	return 0, ErrNoVictim
}

// Remove drops a frame from the eviction pool regardless of its pin count.
// It is used when a frame is retired (for example when its page is deleted)
// and must no longer be considered for eviction. Removing a frame the replacer
// does not track returns ErrInvalidFrame.
func (r *Replacer) Remove(id FrameID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id < 0 || int(id) >= len(r.states) {
		return ErrInvalidFrame
	}
	if !r.tracked[id] {
		return ErrInvalidFrame
	}
	r.tracked[id] = false
	r.states[id] = replacerState{}
	r.size--
	return nil
}

// Size returns the number of frames currently tracked as eviction candidates.
func (r *Replacer) Size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.size
}
