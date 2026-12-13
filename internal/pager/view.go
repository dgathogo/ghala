package pager

import (
	"encoding/binary"

	"ghala.dev/internal/page"
)

const errUseAfterRelease = "pager: use of released page view"

type pinEntry struct {
	gen             uint64
	preVerified     uint64
	pendingVerified uint64
	snapWriteSeq    uint64
	slotIdx         int32
	pageID          page.ID
	writable        bool
	active          bool
	nextFree        int32
}

// pinTable is owned exclusively by a single transaction instance and is never pooled across transactions;
// nextGen also increments monotonically so stale tickets can never collide.
type pinTable struct {
	pool         *bufferPool
	inline       [8]pinEntry
	entries      []pinEntry
	freeHead     int32
	nextGen      uint64
	pinnedCount  int
	writablePins int
}

func (pt *pinTable) init(pool *bufferPool) {
	pt.pool = pool
	pt.entries = pt.inline[:0]
	pt.freeHead = -1
	pt.pinnedCount = 0
	pt.writablePins = 0
}

func (pt *pinTable) acquire(slotIdx int32, pageID page.ID, writable bool) (int32, uint64) {
	pt.nextGen++
	gen := pt.nextGen
	var idx int32
	if pt.freeHead >= 0 {
		idx = pt.freeHead
		e := &pt.entries[idx]
		pt.freeHead = e.nextFree
		e.gen = gen
		e.preVerified = 0
		e.pendingVerified = 0
		e.snapWriteSeq = 0
		e.slotIdx = slotIdx
		e.pageID = pageID
		e.writable = writable
		e.active = true
		e.nextFree = -1
	} else {
		idx = int32(len(pt.entries))
		pt.entries = append(pt.entries, pinEntry{
			gen:      gen,
			slotIdx:  slotIdx,
			pageID:   pageID,
			writable: writable,
			active:   true,
			nextFree: -1,
		})
	}
	pt.pinnedCount++
	if writable {
		pt.writablePins++
	}
	return idx, pt.entries[idx].gen
}

func (pt *pinTable) release(idx int32, gen uint64) {
	if pt == nil || idx < 0 || int(idx) >= len(pt.entries) {
		return
	}
	e := &pt.entries[idx]
	if !e.active || e.gen != gen {
		return
	}
	e.active = false
	e.gen++
	slotIdx := e.slotIdx
	pending := e.pendingVerified
	e.preVerified = 0
	e.pendingVerified = 0
	e.snapWriteSeq = 0
	if e.writable {
		pt.writablePins--
	}
	pt.pinnedCount--
	e.nextFree = pt.freeHead
	pt.freeHead = idx
	if pt.pool != nil {
		if e.writable {
			pt.pool.unpinWritableSlot(slotIdx, pending)
		} else {
			pt.pool.unpinSlot(slotIdx)
		}
	}
}

func (pt *pinTable) releaseAll() {
	if pt == nil || pt.pinnedCount == 0 {
		return
	}
	for i := range pt.entries {
		if pt.entries[i].active {
			pt.entries[i].pendingVerified = 0
			pt.release(int32(i), pt.entries[i].gen)
		}
	}
}

func (pt *pinTable) isLive(idx int32, gen uint64) bool {
	return pt != nil && idx >= 0 && int(idx) < len(pt.entries) &&
		pt.entries[idx].active && pt.entries[idx].gen == gen
}

func (pt *pinTable) hasAnyPin(id page.ID) bool {
	if pt == nil || pt.pinnedCount == 0 {
		return false
	}
	for i := range pt.entries {
		if pt.entries[i].active && pt.entries[i].pageID == id {
			return true
		}
	}
	return false
}

func (pt *pinTable) hasWritablePin(id page.ID) bool {
	if pt == nil || pt.writablePins == 0 {
		return false
	}
	for i := range pt.entries {
		if pt.entries[i].active && pt.entries[i].writable && pt.entries[i].pageID == id {
			return true
		}
	}
	return false
}

type pageHandle struct {
	pins       *pinTable
	buf        *page.Buffer
	pageID     page.ID
	ticketIdx  int32
	ticketGen  uint64
	usableSize int
}

func (h pageHandle) requireLive() {
	if !h.pins.isLive(h.ticketIdx, h.ticketGen) || h.buf == nil {
		panic(errUseAfterRelease)
	}
}

func (h pageHandle) id() page.ID {
	h.requireLive()
	return h.pageID
}

func (h pageHandle) kind() page.Kind {
	h.requireLive()
	return page.Kind(h.buf[0])
}

func (h pageHandle) flags() uint8 {
	h.requireLive()
	return h.buf[1]
}

func (h pageHandle) pageLSN() uint64 {
	h.requireLive()
	return binary.LittleEndian.Uint64(h.buf[8:16])
}

func (h pageHandle) typeHeader() []byte {
	h.requireLive()
	return h.buf[16:32:32]
}

func (h pageHandle) payload() []byte {
	h.requireLive()
	return h.buf[page.EnvelopeSize:h.usableSize:h.usableSize]
}

func (h pageHandle) rawUsable() []byte {
	h.requireLive()
	return h.buf[0:h.usableSize:h.usableSize]
}

func (h pageHandle) release() {
	if h.pins != nil {
		h.pins.release(h.ticketIdx, h.ticketGen)
	}
}

// PageView is a copy-safe, liveness-checked read-only ticketed view of a pinned buffer pool page.
type PageView struct {
	h pageHandle
}

// ID returns the page ID of the pinned page.
func (v PageView) ID() page.ID { return v.h.id() }

// Kind returns the page kind stored in the 32-byte envelope.
func (v PageView) Kind() page.Kind { return v.h.kind() }

// Flags returns the envelope flags byte.
func (v PageView) Flags() uint8 { return v.h.flags() }

// PageLSN returns the LSN stored in the 32-byte envelope.
func (v PageView) PageLSN() uint64 { return v.h.pageLSN() }

// TypeHeader returns a 3-index capacity-clamped slice over the 16-byte TypeHeader.
func (v PageView) TypeHeader() []byte { return v.h.typeHeader() }

// Payload returns a 3-index capacity-clamped slice over the page payload [32:UsableSize].
func (v PageView) Payload() []byte { return v.h.payload() }

// RawUsable returns a 3-index capacity-clamped slice over [0:UsableSize].
func (v PageView) RawUsable() []byte { return v.h.rawUsable() }

// Release releases the page pin idempotently.
func (v PageView) Release() { v.h.release() }

// Verified reports whether the underlying frame holds a cached verification stamp for tag.
// Stamps validate envelope/payload layout and must not depend on PageLSN.
func (v PageView) Verified(tag uint32) (uint32, bool) {
	v.h.requireLive()
	pt := v.h.pins
	if tag == 0 || pt.pool == nil {
		return 0, false
	}
	e := &pt.entries[v.h.ticketIdx]
	packed := pt.pool.slots[e.slotIdx].verified.Load()
	if uint32(packed>>32) != tag {
		return 0, false
	}
	return uint32(packed), true
}

// MarkVerified stores a cached verification stamp on the frame if no write intervened.
func (v PageView) MarkVerified(tag, val uint32) {
	v.h.requireLive()
	pt := v.h.pins
	if tag == 0 || pt.pool == nil || pt.hasWritablePin(v.h.pageID) {
		return
	}
	e := &pt.entries[v.h.ticketIdx]
	s := &pt.pool.slots[e.slotIdx]
	if s.writeSeq.Load() != e.snapWriteSeq {
		return
	}
	s.verified.Store((uint64(tag) << 32) | uint64(val))
}

// WritablePage is a copy-safe, liveness-checked mutable ticketed view of a pinned buffer pool page.
type WritablePage struct {
	h pageHandle
}

// ID returns the page ID of the pinned page.
func (w WritablePage) ID() page.ID { return w.h.id() }

// Kind returns the page kind stored in the 32-byte envelope.
func (w WritablePage) Kind() page.Kind { return w.h.kind() }

// SetKind validates and updates the envelope page kind in place.
func (w WritablePage) SetKind(kind page.Kind) error {
	w.h.requireLive()
	if !kind.ValidEnvelopeKind() {
		return page.ErrInvalidPageKind
	}
	w.h.buf[0] = byte(kind)
	if w.h.pins != nil {
		e := &w.h.pins.entries[w.h.ticketIdx]
		e.preVerified = 0
		e.pendingVerified = 0
	}
	return nil
}

// Flags returns the envelope flags byte.
func (w WritablePage) Flags() uint8 { return w.h.flags() }

// SetFlags updates the envelope flags byte.
func (w WritablePage) SetFlags(flags uint8) {
	w.h.requireLive()
	w.h.buf[1] = flags
	if w.h.pins != nil {
		e := &w.h.pins.entries[w.h.ticketIdx]
		e.preVerified = 0
		e.pendingVerified = 0
	}
}

// PageLSN returns the LSN stored in the 32-byte envelope.
func (w WritablePage) PageLSN() uint64 { return w.h.pageLSN() }

// TypeHeader returns a 3-index capacity-clamped mutable slice over the 16-byte TypeHeader.
func (w WritablePage) TypeHeader() []byte { return w.h.typeHeader() }

// Payload returns a 3-index capacity-clamped mutable slice over the page payload [32:UsableSize].
func (w WritablePage) Payload() []byte { return w.h.payload() }

// RawUsable returns a 3-index capacity-clamped mutable slice over [0:UsableSize].
func (w WritablePage) RawUsable() []byte { return w.h.rawUsable() }

// Verified reports whether the frame held a cached verification stamp when opened for writing.
// Stamps validate envelope/payload layout and must not depend on PageLSN.
func (w WritablePage) Verified(tag uint32) (uint32, bool) {
	w.h.requireLive()
	if tag == 0 || w.h.pins == nil {
		return 0, false
	}
	pre := w.h.pins.entries[w.h.ticketIdx].preVerified
	if uint32(pre>>32) != tag {
		return 0, false
	}
	return uint32(pre), true
}

// MarkVerified records a verification stamp to apply when this sole writable pin releases cleanly.
func (w WritablePage) MarkVerified(tag, val uint32) {
	w.h.requireLive()
	if tag == 0 || w.h.pins == nil {
		return
	}
	e := &w.h.pins.entries[w.h.ticketIdx]
	e.pendingVerified = (uint64(tag) << 32) | uint64(val)
}

// Release releases the page pin idempotently.
func (w WritablePage) Release() { w.h.release() }
