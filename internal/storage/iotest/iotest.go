// Package iotest provides fault-injecting storage.IO implementations for
// tests that need to simulate failing or torn storage.
package iotest

import (
	"errors"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// ErrInjected is the error returned by injected failures when no specific
// error is configured.
var ErrInjected = errors.New("injected i/o failure")

// FaultIO is an in-memory storage.IO whose write and sync operations can be
// made to fail on demand, simulating failing storage in tests. Pages written
// successfully are held in memory and readable back.
type FaultIO struct {
	mu    sync.Mutex
	pages map[uint32][]byte

	// WritePageFailOn lists 1-based WritePage call numbers that fail.
	WritePageFailOn []int
	// FailAllWrites makes every WritePage call fail.
	FailAllWrites bool
	// WritePageErr is returned by injected WritePage failures
	// (defaults to ErrInjected).
	WritePageErr error
	// SyncFailures is the number of upcoming Sync calls that fail.
	SyncFailures int
	// SyncErr is returned by injected Sync failures (defaults to ErrInjected).
	SyncErr error

	writePageCalls int
	syncCalls      int
	writtenPages   map[uint32]int
}

// Compile-time check that FaultIO satisfies storage.IO.
var _ storage.IO = (*FaultIO)(nil)

// NewFaultIO returns an empty in-memory FaultIO with no failures armed.
func NewFaultIO() *FaultIO {
	return &FaultIO{
		pages:        make(map[uint32][]byte),
		writtenPages: make(map[uint32]int),
	}
}

// ReadPage copies the stored page into buf. Reads of pages never written
// fail, mirroring reads past EOF on a real file.
func (f *FaultIO) ReadPage(id page.ID, buf []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pages == nil {
		return storage.ErrFileClosed
	}
	p, ok := f.pages[uint32(id)]
	if !ok {
		return storage.ErrShortRead
	}
	copy(buf, p)
	return nil
}

// WritePage records the call, consumes an injected failure if one is armed,
// and otherwise stores a copy of the page. A failed write stores nothing.
func (f *FaultIO) WritePage(id page.ID, buf []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pages == nil {
		return storage.ErrFileClosed
	}
	f.writePageCalls++
	if f.shouldFailWrite() {
		if f.WritePageErr == nil {
			return ErrInjected
		}
		return f.WritePageErr
	}
	f.writtenPages[uint32(id)]++
	p := make([]byte, len(buf))
	copy(p, buf)
	f.pages[uint32(id)] = p
	return nil
}

func (f *FaultIO) shouldFailWrite() bool {
	if f.FailAllWrites {
		return true
	}
	for i, n := range f.WritePageFailOn {
		if f.writePageCalls == n {
			f.WritePageFailOn = append(f.WritePageFailOn[:i], f.WritePageFailOn[i+1:]...)
			return true
		}
	}
	return false
}

// PageCount returns the number of pages currently stored.
func (f *FaultIO) PageCount() (page.ID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pages == nil {
		return 0, storage.ErrFileClosed
	}
	return page.ID(len(f.pages)), nil
}

// Truncate drops stored pages at or beyond the given page count.
func (f *FaultIO) Truncate(pageCount page.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pages == nil {
		return storage.ErrFileClosed
	}
	for id := range f.pages {
		if id >= uint32(pageCount) {
			delete(f.pages, id)
		}
	}
	return nil
}

// Sync consumes an injected failure if one is armed.
func (f *FaultIO) Sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncCalls++
	if f.SyncFailures > 0 {
		f.SyncFailures--
		if f.SyncErr == nil {
			return ErrInjected
		}
		return f.SyncErr
	}
	return nil
}

// Close releases the in-memory pages; subsequent operations fail.
func (f *FaultIO) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = nil
	return nil
}

// WritePageCalls reports how many times WritePage was invoked.
func (f *FaultIO) WritePageCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writePageCalls
}

// SyncCalls reports how many times Sync was invoked.
func (f *FaultIO) SyncCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.syncCalls
}

// WrittenPages returns a copy of the per-page successful write counts.
func (f *FaultIO) WrittenPages() map[uint32]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[uint32]int, len(f.writtenPages))
	for id, n := range f.writtenPages {
		out[id] = n
	}
	return out
}
