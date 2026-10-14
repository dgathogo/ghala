package buffer

import "github.com/dgathogo/zenithdb/internal/page"

// Frame is a single in-memory page slot in the buffer pool. It owns a fixed
// page-sized byte buffer together with the metadata needed to manage it: the
// page ID it currently caches, a pin count, a dirty flag, and the log sequence
// number of the last change to its data.
//
// A frame is not safe for concurrent use on its own; the buffer pool
// serializes access to frames through its own lock.
type Frame struct {
	data     [page.PageSize]byte
	pageID   page.ID
	pinCount int
	dirty    bool
	lsn      uint32
}

// NewFrame allocates a zeroed, unpinned, clean frame.
func NewFrame() *Frame {
	return &Frame{}
}

// Data returns the frame's page-sized byte buffer. Callers must not retain the
// slice beyond the lifetime of the frame's current page.
func (f *Frame) Data() []byte {
	return f.data[:]
}

// PageID returns the ID of the page currently cached in the frame.
func (f *Frame) PageID() page.ID {
	return f.pageID
}

// SetPageID records which page the frame caches.
func (f *Frame) SetPageID(id page.ID) {
	f.pageID = id
}

// PinCount returns the number of outstanding pins on the frame.
func (f *Frame) PinCount() int {
	return f.pinCount
}

// IsPinned reports whether the frame has at least one outstanding pin.
func (f *Frame) IsPinned() bool {
	return f.pinCount > 0
}

// Pin marks the frame as in use, preventing eviction.
func (f *Frame) Pin() {
	f.pinCount++
}

// Unpin releases one pin. It returns ErrNotPinned if the frame is not pinned.
func (f *Frame) Unpin() error {
	if f.pinCount == 0 {
		return ErrNotPinned
	}
	f.pinCount--
	return nil
}

// IsDirty reports whether the frame holds changes not yet written to disk.
func (f *Frame) IsDirty() bool {
	return f.dirty
}

// SetDirty records whether the frame holds unwritten changes.
func (f *Frame) SetDirty(dirty bool) {
	f.dirty = dirty
}

// LSN returns the log sequence number of the last change to the frame's data.
func (f *Frame) LSN() uint32 {
	return f.lsn
}

// SetLSN records the log sequence number of the last change to the frame's data.
func (f *Frame) SetLSN(lsn uint32) {
	f.lsn = lsn
}

// Reset returns the frame to its freshly created state so it can be reused for
// a different page: zeroed data, no page ID, unpinned, clean, LSN 0.
func (f *Frame) Reset() {
	clear(f.data[:])
	f.pageID = 0
	f.pinCount = 0
	f.dirty = false
	f.lsn = 0
}
