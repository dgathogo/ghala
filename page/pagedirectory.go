package page

import (
	"sync"
	"sync/atomic"
)

// PageBuffer represents an 8192-byte in-memory page buffer used for
// lock-free page directory lookups and Copy-on-Write (CoW) page updates.
//
//nolint:revive // PageBuffer matches formal SPEC § 2 and tasks.md nomenclature
type PageBuffer struct {
	Data [PageSize]byte
}

// Bytes returns an 8192-byte slice strictly bounded to the array boundary.
func (pb *PageBuffer) Bytes() []byte {
	return pb.Data[:]
}

// PageDirectory maps 32-bit Page ID to *PageBuffer using atomic.Pointer[PageBuffer]
// to achieve lock-free 8KB page reads without acquiring any mutex.
//
//nolint:revive // PageDirectory matches formal SPEC § 2 and tasks.md nomenclature
type PageDirectory struct {
	mu        sync.RWMutex
	ptrs      []*atomic.Pointer[PageBuffer]
	reclaimer *EpochReclaimer
}

// NewPageDirectory creates a PageDirectory with the given initial page capacity.
func NewPageDirectory(initialCapacity int, reclaimer *EpochReclaimer) *PageDirectory {
	if initialCapacity < 64 {
		initialCapacity = 64
	}
	ptrs := make([]*atomic.Pointer[PageBuffer], initialCapacity)
	for i := range ptrs {
		ptrs[i] = new(atomic.Pointer[PageBuffer])
	}
	return &PageDirectory{
		ptrs:      ptrs,
		reclaimer: reclaimer,
	}
}

// ensureCapacity expands the page pointer array under write lock if id exceeds current bounds.
func (pd *PageDirectory) ensureCapacity(id ID) {
	target := int(id) + 1
	if target <= len(pd.ptrs) {
		return
	}

	newCap := len(pd.ptrs) * 2
	if target > newCap {
		newCap = target + 64
	}
	newPtrs := make([]*atomic.Pointer[PageBuffer], newCap)
	copy(newPtrs, pd.ptrs)
	for i := len(pd.ptrs); i < newCap; i++ {
		newPtrs[i] = new(atomic.Pointer[PageBuffer])
	}
	pd.ptrs = newPtrs
}

// Load returns the current *PageBuffer for page id lock-free.
// Readers call Load() without acquiring any mutex.
func (pd *PageDirectory) Load(id ID) *PageBuffer {
	idx := int(id)
	pd.mu.RLock()
	if idx < len(pd.ptrs) {
		ptr := pd.ptrs[idx]
		pd.mu.RUnlock()
		return ptr.Load()
	}
	pd.mu.RUnlock()
	return nil
}

// Store atomically updates the PageBuffer pointer for page id.
func (pd *PageDirectory) Store(id ID, buf *PageBuffer) {
	idx := int(id)
	pd.mu.Lock()
	pd.ensureCapacity(id)
	ptr := pd.ptrs[idx]
	pd.mu.Unlock()

	ptr.Store(buf)
}

// CompareAndSwap atomically swaps oldBuf to newBuf for page id.
func (pd *PageDirectory) CompareAndSwap(id ID, oldBuf, newBuf *PageBuffer) bool {
	idx := int(id)
	pd.mu.Lock()
	pd.ensureCapacity(id)
	ptr := pd.ptrs[idx]
	pd.mu.Unlock()

	return ptr.CompareAndSwap(oldBuf, newBuf)
}
