// Package iotest provides fault-injecting storage.IO implementations for
// tests that need to simulate failing or torn storage.
package iotest

import (
	"errors"
	"fmt"
	"maps"
	"sync"
	"syscall"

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
	// MaxPages, when > 0, simulates ENOSPC when writing a page ID >= MaxPages.
	MaxPages int
	// TornWriteOn lists 1-based WritePage call numbers that perform a partial
	// (torn) write of TornWriteBytes bytes before failing with WritePageErr or
	// storage.ErrShortWrite.
	TornWriteOn []int
	// TornWriteBytes caps the bytes copied during an injected torn write
	// (defaults to 4096 when <= 0).
	TornWriteBytes int

	// ReadPageFailOn lists 1-based ReadPage call numbers that fail.
	ReadPageFailOn []int
	// FailAllReads makes every ReadPage call fail.
	FailAllReads bool
	// ReadPageErr is returned by injected ReadPage failures
	// (defaults to ErrInjected).
	ReadPageErr error

	// SyncFailures is the number of upcoming Sync calls that fail.
	SyncFailures int
	// SyncErr is returned by injected Sync failures (defaults to ErrInjected).
	SyncErr error

	writePageCalls int
	readPageCalls  int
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
	f.readPageCalls++
	if f.shouldFailRead() {
		if f.ReadPageErr == nil {
			return ErrInjected
		}
		return f.ReadPageErr
	}
	p, ok := f.pages[uint32(id)]
	if !ok {
		return storage.ErrShortRead
	}
	copy(buf, p)
	return nil
}

// WritePage records the call, consumes an injected failure if one is armed,
// and otherwise stores a copy of the page. A failed write stores nothing unless
// TornWriteOn fires, which persists only TornWriteBytes bytes before failing.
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
	if f.MaxPages > 0 && int(id) >= f.MaxPages {
		if f.WritePageErr != nil {
			return f.WritePageErr
		}
		return syscall.ENOSPC
	}
	if f.shouldTearWrite() {
		torn := f.TornWriteBytes
		if torn <= 0 {
			torn = 4096
		}
		if torn > len(buf) {
			torn = len(buf)
		}
		p, exists := f.pages[uint32(id)]
		if !exists || len(p) != len(buf) {
			p = make([]byte, len(buf))
			f.pages[uint32(id)] = p
		}
		copy(p[:torn], buf[:torn])
		if f.WritePageErr != nil {
			return f.WritePageErr
		}
		return storage.ErrShortWrite
	}
	f.writtenPages[uint32(id)]++
	p := make([]byte, len(buf))
	copy(p, buf)
	f.pages[uint32(id)] = p
	return nil
}

func (f *FaultIO) shouldFailRead() bool {
	if f.FailAllReads {
		return true
	}
	for i, n := range f.ReadPageFailOn {
		if f.readPageCalls == n {
			f.ReadPageFailOn = append(f.ReadPageFailOn[:i], f.ReadPageFailOn[i+1:]...)
			return true
		}
	}
	return false
}

func (f *FaultIO) shouldTearWrite() bool {
	for i, n := range f.TornWriteOn {
		if f.writePageCalls == n {
			f.TornWriteOn = append(f.TornWriteOn[:i], f.TornWriteOn[i+1:]...)
			return true
		}
	}
	return false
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

// ReadPageCalls reports how many times ReadPage was invoked.
func (f *FaultIO) ReadPageCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readPageCalls
}

// WrittenPages returns a copy of the per-page successful write counts.
func (f *FaultIO) WrittenPages() map[uint32]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[uint32]int, len(f.writtenPages))
	maps.Copy(out, f.writtenPages)
	return out
}

// CorruptBit flips bit (0..7) at byteOffset in stored page id.
func (f *FaultIO) CorruptBit(id page.ID, byteOffset int, bit uint8) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pages == nil {
		return storage.ErrFileClosed
	}
	p, ok := f.pages[uint32(id)]
	if !ok {
		return storage.ErrShortRead
	}
	if byteOffset < 0 || byteOffset >= len(p) || bit > 7 {
		return fmt.Errorf("corrupt bit out of bounds: offset=%d len=%d bit=%d", byteOffset, len(p), bit)
	}
	p[byteOffset] ^= 1 << bit
	return nil
}

// Clone returns an independent deep copy of stored page images with zero armed
// failures.
func (f *FaultIO) Clone() *FaultIO {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := NewFaultIO()
	for id, data := range f.pages {
		dup := make([]byte, len(data))
		copy(dup, data)
		cp.pages[id] = dup
	}
	return cp
}
