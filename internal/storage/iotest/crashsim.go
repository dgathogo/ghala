package iotest

import (
	"math/rand/v2"
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// CrashSimIO simulates disk write buffering across unsynced writes and fsync
// barriers: WritePage stages bytes into a pending write cache until Sync
// promotes them to durable storage. SimulatePowerLoss models abrupt power loss
// with out-of-order pending drops and partial (torn) page writes.
type CrashSimIO struct {
	mu      sync.Mutex
	durable map[uint32][]byte
	pending map[uint32][]byte
	closed  bool

	// SyncFailures arms upcoming Sync errors before dropping pending writes.
	SyncFailures int
	SyncErr      error
}

var _ storage.IO = (*CrashSimIO)(nil)

// NewCrashSimIO creates an empty crash-simulation storage backend.
func NewCrashSimIO() *CrashSimIO {
	return &CrashSimIO{
		durable: make(map[uint32][]byte),
		pending: make(map[uint32][]byte),
	}
}

// ReadPage reads from pending writes first, falling back to durable storage.
func (c *CrashSimIO) ReadPage(id page.ID, buf []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return storage.ErrFileClosed
	}
	if p, ok := c.pending[uint32(id)]; ok {
		copy(buf, p)
		return nil
	}
	if p, ok := c.durable[uint32(id)]; ok {
		copy(buf, p)
		return nil
	}
	return storage.ErrShortRead
}

// WritePage buffers the page image into the unsynced pending set until Sync.
func (c *CrashSimIO) WritePage(id page.ID, buf []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return storage.ErrFileClosed
	}
	dup := make([]byte, len(buf))
	copy(dup, buf)
	c.pending[uint32(id)] = dup
	return nil
}

// PageCount returns the count of distinct page IDs in durable or pending state.
func (c *CrashSimIO) PageCount() (page.ID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, storage.ErrFileClosed
	}
	seen := make(map[uint32]struct{}, len(c.durable)+len(c.pending))
	for id := range c.durable {
		seen[id] = struct{}{}
	}
	for id := range c.pending {
		seen[id] = struct{}{}
	}
	return page.ID(len(seen)), nil
}

// Truncate drops pages at or beyond pageCount from both pending and durable
// storage.
func (c *CrashSimIO) Truncate(pageCount page.ID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return storage.ErrFileClosed
	}
	for id := range c.durable {
		if id >= uint32(pageCount) {
			delete(c.durable, id)
		}
	}
	for id := range c.pending {
		if id >= uint32(pageCount) {
			delete(c.pending, id)
		}
	}
	return nil
}

// Sync promotes all pending writes to durable storage.
func (c *CrashSimIO) Sync() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return storage.ErrFileClosed
	}
	if c.SyncFailures > 0 {
		c.SyncFailures--
		if c.SyncErr != nil {
			return c.SyncErr
		}
		return ErrInjected
	}
	for id, data := range c.pending {
		c.durable[id] = data
		delete(c.pending, id)
	}
	return nil
}

// Close closes the simulator.
func (c *CrashSimIO) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.durable = nil
	c.pending = nil
	return nil
}

// SimulatePowerLoss builds a deterministic post-crash FaultIO snapshot: every
// synced durable page survives intact, while unsynced pending pages are dropped
// with dropProb or partially torn (first 4096 bytes over prior durable image or
// zero tail) with tearProb.
func (c *CrashSimIO) SimulatePowerLoss(seed int64, dropProb, tearProb float64) *FaultIO {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := NewFaultIO()
	for id, data := range c.durable {
		dup := make([]byte, len(data))
		copy(dup, data)
		out.pages[id] = dup
	}

	pendingIDs := make([]uint32, 0, len(c.pending))
	for id := range c.pending {
		pendingIDs = append(pendingIDs, id)
	}
	slices.Sort(pendingIDs)

	rng := rand.New( //nolint:gosec // deterministic PRNG for repeatable crash simulation
		rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15),
	)
	for _, id := range pendingIDs {
		if rng.Float64() < dropProb {
			continue
		}
		pend := c.pending[id]
		if rng.Float64() < tearProb {
			tearLen := min(len(pend), 4096)
			base := out.pages[id]
			if len(base) != len(pend) {
				base = make([]byte, len(pend))
			} else {
				dupBase := make([]byte, len(base))
				copy(dupBase, base)
				base = dupBase
			}
			copy(base[:tearLen], pend[:tearLen])
			out.pages[id] = base
			continue
		}
		dup := make([]byte, len(pend))
		copy(dup, pend)
		out.pages[id] = dup
	}
	return out
}
