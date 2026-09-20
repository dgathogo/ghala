package page

import (
	"sync"
	"sync/atomic"
)

type retiredBuffer struct {
	buf   *PageBuffer
	epoch uint64
}

// EpochReclaimer provides lock-free epoch-based memory reclamation for CoW page buffers.
//
// Invariant: A page buffer retired at epoch R cannot be overwritten or recycled until
// all active readers have advanced to an epoch strictly greater than R (min(Active Readers) > R).
type EpochReclaimer struct {
	mu          sync.Mutex
	globalEpoch atomic.Uint64
	readers     []*atomic.Uint64
	retired     []retiredBuffer
	pool        []*PageBuffer
	closed      bool
}

// NewEpochReclaimer creates an EpochReclaimer with support for up to maxReaders concurrent readers.
func NewEpochReclaimer(maxReaders int) *EpochReclaimer {
	if maxReaders < 16 {
		maxReaders = 16
	}
	readers := make([]*atomic.Uint64, maxReaders)
	for i := range readers {
		readers[i] = new(atomic.Uint64)
	}

	er := &EpochReclaimer{
		readers: readers,
		retired: make([]retiredBuffer, 0, 64),
		pool:    make([]*PageBuffer, 0, 64),
	}
	er.globalEpoch.Store(1)
	return er
}

// Allocate retrieves an 8KB PageBuffer from the internal pool or allocates a new one.
// The returned buffer is guaranteed to be zeroed.
func (er *EpochReclaimer) Allocate() *PageBuffer {
	er.mu.Lock()
	if n := len(er.pool); n > 0 {
		buf := er.pool[n-1]
		er.pool = er.pool[:n-1]
		er.mu.Unlock()
		clear(buf.Data[:])
		return buf
	}
	er.mu.Unlock()
	return new(PageBuffer)
}

// Enter registers an active reader at the current global epoch.
func (er *EpochReclaimer) Enter() (readerID int, epoch uint64) {
	epoch = er.globalEpoch.Load()
	for i, r := range er.readers {
		if r.CompareAndSwap(0, epoch) {
			return i, epoch
		}
	}

	// Dynamic fallback if all reader slots are busy
	er.mu.Lock()
	newSlot := new(atomic.Uint64)
	newSlot.Store(epoch)
	er.readers = append(er.readers, newSlot)
	idx := len(er.readers) - 1
	er.mu.Unlock()
	return idx, epoch
}

// Exit unregisters an active reader.
func (er *EpochReclaimer) Exit(readerID int) {
	if readerID >= 0 && readerID < len(er.readers) {
		er.readers[readerID].Store(0)
	}
}

// Advance increments and returns the global epoch.
func (er *EpochReclaimer) Advance() uint64 {
	return er.globalEpoch.Add(1)
}

// CurrentEpoch returns the current global epoch.
func (er *EpochReclaimer) CurrentEpoch() uint64 {
	return er.globalEpoch.Load()
}

// MinActiveEpoch returns the minimum epoch among all active readers,
// or the current global epoch if there are no active readers.
func (er *EpochReclaimer) MinActiveEpoch() uint64 {
	minActive := er.globalEpoch.Load()
	for _, r := range er.readers {
		e := r.Load()
		if e > 0 && e < minActive {
			minActive = e
		}
	}
	return minActive
}

// ActiveReaderCount returns the count of currently registered active readers.
func (er *EpochReclaimer) ActiveReaderCount() int {
	count := 0
	for _, r := range er.readers {
		if r.Load() > 0 {
			count++
		}
	}
	return count
}

// Retire places an old PageBuffer into the retirement queue at the current global epoch.
func (er *EpochReclaimer) Retire(buf *PageBuffer) {
	if buf == nil {
		return
	}
	epoch := er.globalEpoch.Load()
	er.mu.Lock()
	er.retired = append(er.retired, retiredBuffer{buf: buf, epoch: epoch})
	er.mu.Unlock()
}

// Reclaim scans the retirement queue and recycles buffers whose retirement epoch
// is strictly less than the minimum epoch of all currently active readers.
// Reclaimed buffers are cleared (memclr) and returned to the pool.
// Returns the count of reclaimed buffers.
func (er *EpochReclaimer) Reclaim() int {
	er.mu.Lock()
	defer er.mu.Unlock()

	if len(er.retired) == 0 {
		return 0
	}

	// Compute min active reader epoch
	minActive := er.globalEpoch.Load()
	for _, r := range er.readers {
		e := r.Load()
		if e > 0 && e < minActive {
			minActive = e
		}
	}

	var remaining []retiredBuffer
	reclaimedCount := 0

	for _, item := range er.retired {
		if item.epoch < minActive {
			// Memory safety: memclr before recycling
			clear(item.buf.Data[:])
			er.pool = append(er.pool, item.buf)
			reclaimedCount++
		} else {
			remaining = append(remaining, item)
		}
	}

	er.retired = remaining
	return reclaimedCount
}

// Close closes the epoch reclaimer.
func (er *EpochReclaimer) Close() {
	er.mu.Lock()
	defer er.mu.Unlock()
	er.closed = true
	for _, item := range er.retired {
		clear(item.buf.Data[:])
		er.pool = append(er.pool, item.buf)
	}
	er.retired = nil
}
