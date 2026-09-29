package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
)

const (
	// PageTypeFreelist identifies a page storing recycled free page IDs.
	PageTypeFreelist = page.PageTypeFreelist

	// FreelistHeaderSize is the fixed size in bytes of a freelist page header.
	FreelistHeaderSize = 24

	// MaxFreelistEntries is the maximum number of 4-byte page IDs that fit in a freelist page.
	MaxFreelistEntries = (PageSize - FreelistHeaderSize) / 4
)

var (
	// ErrInvalidPageType indicates a page header type does not match the expected type.
	ErrInvalidPageType = page.ErrInvalidPageType

	// ErrCannotFreeSystemPage indicates an attempt to free a reserved system page (below FirstUserPageID).
	ErrCannotFreeSystemPage = errors.New("cannot free system page")

	// ErrInvalidPageID indicates a page ID is out of bounds.
	ErrInvalidPageID = errors.New("invalid page id")

	// ErrCorruptedFreelist indicates the freelist page header contains invalid metadata.
	ErrCorruptedFreelist = errors.New("corrupted freelist page")
)

// FreelistPage represents a storage page (PageTypeFreelist) containing an array of free page IDs.
// Memory is laid out with a FreelistHeaderSize header followed by up to MaxFreelistEntries 4-byte page IDs.
type FreelistPage struct {
	NextPageID ID
	entries    [MaxFreelistEntries]ID
	count      uint16
}

// Init initializes an empty FreelistPage linking to the next freelist page ID.
func (fp *FreelistPage) Init(next ID) {
	fp.NextPageID = next
	fp.count = 0
}

// IsEmpty returns true if there are no page IDs currently stored in this freelist page.
func (fp *FreelistPage) IsEmpty() bool {
	return fp.count == 0
}

// IsFull returns true if the page has reached its maximum capacity of 2042 entries.
func (fp *FreelistPage) IsFull() bool {
	return fp.count >= MaxFreelistEntries
}

// Count returns the number of page IDs currently stored in this freelist page.
func (fp *FreelistPage) Count() int {
	return int(fp.count)
}

// Push adds a page ID to the freelist page. Returns false if the page is full.
func (fp *FreelistPage) Push(id ID) bool {
	if fp.IsFull() {
		return false
	}
	fp.entries[fp.count] = id
	fp.count++
	return true
}

// Pop removes and returns the most recently added page ID (LIFO). Returns false if empty.
func (fp *FreelistPage) Pop() (ID, bool) {
	if fp.IsEmpty() {
		return 0, false
	}
	fp.count--
	id := fp.entries[fp.count]
	return id, true
}

// Encode serializes the FreelistPage into a page-sized buffer with zero allocations.
func (fp *FreelistPage) Encode(buf []byte) error {
	if len(buf) < PageSize {
		return ErrInvalidPageSize
	}

	binary.LittleEndian.PutUint16(buf[0:2], PageTypeFreelist)
	binary.LittleEndian.PutUint16(buf[2:4], fp.count)
	freeSpace := uint16(FreelistHeaderSize) + fp.count*4
	binary.LittleEndian.PutUint16(buf[4:6], freeSpace)
	binary.LittleEndian.PutUint16(buf[6:8], 0) // Padding / Reserved
	binary.LittleEndian.PutUint32(buf[8:12], uint32(fp.NextPageID))
	binary.LittleEndian.PutUint32(buf[12:16], 0) // PrevLeafPageID
	binary.LittleEndian.PutUint32(buf[16:20], 0) // PageLSN
	binary.LittleEndian.PutUint32(buf[20:24], 0) // Reserved

	for i := range fp.count {
		offset := FreelistHeaderSize + int(i)*4
		binary.LittleEndian.PutUint32(buf[offset:offset+4], uint32(fp.entries[i]))
	}

	return nil
}

// Decode deserializes and validates a FreelistPage from a page-sized buffer with zero allocations.
func (fp *FreelistPage) Decode(buf []byte) error {
	if len(buf) < PageSize {
		return ErrInvalidPageSize
	}

	pageType := binary.LittleEndian.Uint16(buf[0:2])
	if pageType != PageTypeFreelist {
		return ErrInvalidPageType
	}

	count := binary.LittleEndian.Uint16(buf[2:4])
	if count > MaxFreelistEntries {
		return ErrCorruptedFreelist
	}

	fp.NextPageID = ID(binary.LittleEndian.Uint32(buf[8:12]))
	fp.count = count

	for i := range count {
		offset := FreelistHeaderSize + int(i)*4
		fp.entries[i] = ID(binary.LittleEndian.Uint32(buf[offset : offset+4]))
	}

	return nil
}

type deferredFreePage struct {
	id    ID
	epoch uint64
}

// Allocator manages page allocation, deallocation, and recycling via Page 0 and freelist pages.
type Allocator struct {
	mu               sync.Mutex
	fm               *FileManager
	h                Header0
	fp               FreelistPage
	buf              page.Buffer
	reclaimer        *page.EpochReclaimer
	deferredFreelist []deferredFreePage
}

// NewAllocator creates an Allocator bound to the given FileManager.
// If the database file is empty, Page 0 is initialized with default system headers.
func NewAllocator(fm *FileManager) (*Allocator, error) {
	pageCount, err := fm.PageCount()
	if err != nil {
		return nil, fmt.Errorf("allocator get page count: %w", err)
	}

	alloc := &Allocator{
		fm: fm,
	}

	if pageCount == 0 {
		alloc.h = NewDefaultHeader0()
		if err := alloc.writeHeader0(); err != nil {
			return nil, fmt.Errorf("allocator init page 0: %w", err)
		}
	} else {
		if err := fm.ReadPage(0, alloc.buf[:]); err != nil {
			return nil, fmt.Errorf("allocator read page 0: %w", err)
		}
		if err := alloc.h.Decode(alloc.buf[:]); err != nil {
			return nil, fmt.Errorf("allocator decode page 0: %w", err)
		}
	}

	return alloc, nil
}

// SetReclaimer associates an EpochReclaimer with this allocator for epoch-deferred recycling.
func (a *Allocator) SetReclaimer(er *page.EpochReclaimer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reclaimer = er
}

// FreeDeferred registers a page to be freed once all readers active at or before
// the current epoch have exited (min(Active Readers Epoch) > Retirement Epoch).
func (a *Allocator) FreeDeferred(id ID) error {
	if id < FirstUserPageID {
		return ErrCannotFreeSystemPage
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if id >= a.h.TotalPageCount {
		return fmt.Errorf("page ID %d: %w", id, ErrInvalidPageID)
	}

	var epoch uint64
	if a.reclaimer != nil {
		epoch = a.reclaimer.CurrentEpoch()
	}

	a.deferredFreelist = append(a.deferredFreelist, deferredFreePage{id: id, epoch: epoch})
	return nil
}

// ReconcileDeferred promotes deferred freed pages whose retirement epoch is strictly
// less than the minimum active reader epoch into the active Freelist.
// Returns the count of pages transferred to the freelist.
func (a *Allocator) ReconcileDeferred() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reconcileDeferredLocked()
}

func (a *Allocator) reconcileDeferredLocked() (int, error) {
	if len(a.deferredFreelist) == 0 {
		return 0, nil
	}

	minEpoch := uint64(math.MaxUint64)
	if a.reclaimer != nil {
		minEpoch = a.reclaimer.MinActiveEpoch()
	}

	var remaining []deferredFreePage
	reconciled := 0

	for _, df := range a.deferredFreelist {
		if df.epoch < minEpoch {
			if err := a.freeLocked(df.id); err != nil {
				return reconciled, err
			}
			reconciled++
		} else {
			remaining = append(remaining, df)
		}
	}

	a.deferredFreelist = remaining
	return reconciled, nil
}

// Allocate allocates a new page, recycling from the freelist if available,
// or appending to EOF and advancing TotalPageCount.
func (a *Allocator) Allocate() (ID, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	_, _ = a.reconcileDeferredLocked()

	if a.h.FreelistHead == 0 {
		newPageID := a.h.TotalPageCount
		a.h.TotalPageCount++

		if err := a.writeHeader0(); err != nil {
			a.h.TotalPageCount--
			return 0, fmt.Errorf("allocator write header: %w", err)
		}

		clear(a.buf[:])
		if err := a.fm.WritePage(newPageID, a.buf[:]); err != nil {
			return 0, fmt.Errorf("allocator init new page %d: %w", newPageID, err)
		}

		return newPageID, nil
	}

	headID := a.h.FreelistHead
	if err := a.fm.ReadPage(headID, a.buf[:]); err != nil {
		return 0, fmt.Errorf("allocator read freelist head %d: %w", headID, err)
	}
	if err := a.fp.Decode(a.buf[:]); err != nil {
		return 0, fmt.Errorf("allocator decode freelist head %d: %w", headID, err)
	}

	if id, ok := a.fp.Pop(); ok {
		if err := a.fp.Encode(a.buf[:]); err != nil {
			return 0, fmt.Errorf("allocator encode freelist head %d: %w", headID, err)
		}
		if err := a.fm.WritePage(headID, a.buf[:]); err != nil {
			return 0, fmt.Errorf("allocator update freelist head %d: %w", headID, err)
		}
		return id, nil
	}

	// The head freelist page has no remaining entries. Recycle the freelist page itself.
	a.h.FreelistHead = a.fp.NextPageID
	if err := a.writeHeader0(); err != nil {
		a.h.FreelistHead = headID
		return 0, fmt.Errorf("allocator pop freelist head %d: %w", headID, err)
	}

	return headID, nil
}

// Free releases an allocated page and recycles it to the freelist.
// Attempting to free any reserved system page (below FirstUserPageID) returns ErrCannotFreeSystemPage.
func (a *Allocator) Free(id ID) error {
	if id < FirstUserPageID {
		return ErrCannotFreeSystemPage
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if id >= a.h.TotalPageCount {
		return fmt.Errorf("page ID %d: %w", id, ErrInvalidPageID)
	}

	return a.freeLocked(id)
}

func (a *Allocator) freeLocked(id ID) error {
	if a.h.FreelistHead == 0 {
		a.fp.Init(0)
		clear(a.buf[:])
		if err := a.fp.Encode(a.buf[:]); err != nil {
			return fmt.Errorf("allocator encode first freelist page: %w", err)
		}
		if err := a.fm.WritePage(id, a.buf[:]); err != nil {
			return fmt.Errorf("allocator write first freelist page %d: %w", id, err)
		}
		a.h.FreelistHead = id
		return a.writeHeader0()
	}

	headID := a.h.FreelistHead
	if err := a.fm.ReadPage(headID, a.buf[:]); err != nil {
		return fmt.Errorf("allocator read freelist head %d: %w", headID, err)
	}
	if err := a.fp.Decode(a.buf[:]); err != nil {
		return fmt.Errorf("allocator decode freelist head %d: %w", headID, err)
	}

	if !a.fp.IsFull() {
		a.fp.Push(id)
		if err := a.fp.Encode(a.buf[:]); err != nil {
			return fmt.Errorf("allocator encode freelist head %d: %w", headID, err)
		}
		return a.fm.WritePage(headID, a.buf[:])
	}

	// Current head freelist page is full. Make id the new freelist head pointing to old head.
	a.fp.Init(headID)
	clear(a.buf[:])
	if err := a.fp.Encode(a.buf[:]); err != nil {
		return fmt.Errorf("allocator encode chained freelist page: %w", err)
	}
	if err := a.fm.WritePage(id, a.buf[:]); err != nil {
		return fmt.Errorf("allocator write chained freelist page %d: %w", id, err)
	}
	a.h.FreelistHead = id
	return a.writeHeader0()
}

// TotalPageCount returns the total number of pages tracked by Page 0.
func (a *Allocator) TotalPageCount() ID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.h.TotalPageCount
}

// FreelistHead returns the current head page ID of the freelist.
func (a *Allocator) FreelistHead() ID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.h.FreelistHead
}

// writeHeader0 serializes and writes the current Header0 to Page 0.
// Caller must hold a.mu.
func (a *Allocator) writeHeader0() error {
	clear(a.buf[:])
	if err := a.h.Encode(a.buf[:]); err != nil {
		return fmt.Errorf("encode header 0: %w", err)
	}
	return a.fm.WritePage(0, a.buf[:])
}
