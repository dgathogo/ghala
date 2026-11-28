package storage

import (
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
)

// MemIO is a RAM-backed storage.IO used by :memory: databases. Pages live in a
// byte slice that grows on demand and is never flushed to the OS. It presents
// the same interface as FileManager so the buffer pool and table code paths are
// identical for file-backed and in-memory databases.
type MemIO struct {
	mu     sync.RWMutex
	pages  [][]byte
	closed bool
}

// NewMemIO creates an empty RAM-backed page store.
func NewMemIO() *MemIO {
	return &MemIO{}
}

// ReadPage copies the page at id into buf. Reading a page that was never
// written returns ErrShortRead.
func (m *MemIO) ReadPage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return ErrFileClosed
	}
	if int(id) >= len(m.pages) || m.pages[id] == nil {
		return ErrShortRead
	}
	copy(buf, m.pages[id])
	return nil
}

// WritePage stores buf as the page at id, growing the store as needed.
func (m *MemIO) WritePage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrFileClosed
	}
	m.ensure(int(id))
	copy(m.pages[id], buf[:page.PageSize])
	return nil
}

// PageCount returns the number of pages currently stored.
func (m *MemIO) PageCount() (page.ID, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return 0, ErrFileClosed
	}
	return page.ID(len(m.pages)), nil
}

// Truncate drops every page at or beyond pageCount.
func (m *MemIO) Truncate(pageCount page.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrFileClosed
	}
	if int(pageCount) < len(m.pages) {
		clear(m.pages[pageCount:])
		m.pages = m.pages[:pageCount]
	}
	return nil
}

// Sync is a no-op: memory pages are always durable within the process.
func (m *MemIO) Sync() error {
	return nil
}

// Close releases the backing store. Subsequent operations return ErrFileClosed.
func (m *MemIO) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.pages = nil
	return nil
}

// ensure grows the page slice so index n is addressable.
func (m *MemIO) ensure(n int) {
	for len(m.pages) <= n {
		m.pages = append(m.pages, make([]byte, page.PageSize))
	}
}
