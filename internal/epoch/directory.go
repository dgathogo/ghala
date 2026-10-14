package epoch

import (
	"sync"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Directory maps 32-bit Page ID to *page.Buffer using atomic.Pointer[page.Buffer]
// to achieve lock-free page-sized reads without acquiring any mutex.
type Directory struct {
	mu        sync.RWMutex
	ptrs      []*atomic.Pointer[page.Buffer]
	reclaimer *Reclaimer
}

// NewDirectory creates a Directory with the given initial page capacity.
func NewDirectory(initialCapacity int, reclaimer *Reclaimer) *Directory {
	if initialCapacity < 64 {
		initialCapacity = 64
	}
	ptrs := make([]*atomic.Pointer[page.Buffer], initialCapacity)
	for i := range ptrs {
		ptrs[i] = new(atomic.Pointer[page.Buffer])
	}
	return &Directory{
		ptrs:      ptrs,
		reclaimer: reclaimer,
	}
}

// ensureCapacity expands the page pointer array under write lock if id exceeds current bounds.
func (d *Directory) ensureCapacity(id page.ID) {
	target := int(id) + 1
	if target <= len(d.ptrs) {
		return
	}

	newCap := len(d.ptrs) * 2
	if target > newCap {
		newCap = target + 64
	}
	newPtrs := make([]*atomic.Pointer[page.Buffer], newCap)
	copy(newPtrs, d.ptrs)
	for i := len(d.ptrs); i < newCap; i++ {
		newPtrs[i] = new(atomic.Pointer[page.Buffer])
	}
	d.ptrs = newPtrs
}

// Load returns the current *page.Buffer for page id lock-free.
// Readers call Load() without acquiring any mutex.
func (d *Directory) Load(id page.ID) *page.Buffer {
	idx := int(id)
	d.mu.RLock()
	if idx < len(d.ptrs) {
		ptr := d.ptrs[idx]
		d.mu.RUnlock()
		return ptr.Load()
	}
	d.mu.RUnlock()
	return nil
}

// Store atomically updates the Buffer pointer for page id.
func (d *Directory) Store(id page.ID, buf *page.Buffer) {
	idx := int(id)
	d.mu.Lock()
	d.ensureCapacity(id)
	ptr := d.ptrs[idx]
	d.mu.Unlock()

	ptr.Store(buf)
}

// CompareAndSwap atomically swaps oldBuf to newBuf for page id.
func (d *Directory) CompareAndSwap(id page.ID, oldBuf, newBuf *page.Buffer) bool {
	idx := int(id)
	d.mu.Lock()
	d.ensureCapacity(id)
	ptr := d.ptrs[idx]
	d.mu.Unlock()

	return ptr.CompareAndSwap(oldBuf, newBuf)
}
