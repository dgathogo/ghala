package pager

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"ghala.dev/internal/page"
)

func mustAssertPanicsWith(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic %q, got none", want)
		}
		if r != want {
			t.Fatalf("panic = %v, want %q", r, want)
		}
	}()
	fn()
}

func TestZeroValuePageViewsPanicOnUseAndSafeRelease(t *testing.T) {
	var rv PageView
	rv.Release() // idempotent no-op
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.ID() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.Kind() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.Flags() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.PageLSN() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.TypeHeader() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.Payload() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = rv.RawUsable() })

	var wv WritablePage
	wv.Release() // idempotent no-op
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.ID() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.Kind() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.SetKind(page.KindTableLeaf) })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.Flags() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { wv.SetFlags(1) })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.PageLSN() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.TypeHeader() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.Payload() })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = wv.RawUsable() })
}

func TestPageViewCopySafetyGenerationAndCapacityClamping(t *testing.T) {
	const usableSize = page.PageSize - page.MinEncryptedReserve // 8164
	pool, err := newBufferPool(MinCacheFrames*page.PageSize, usableSize, nil, nil, nil)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	slot := &pool.slots[0]
	if err := page.InitEnvelope(&slot.data, usableSize, page.KindTableLeaf, 0x05); err != nil {
		t.Fatalf("InitEnvelope failed: %v", err)
	}
	binary.LittleEndian.PutUint64(slot.data[8:16], 42)
	slot.pageID = 7
	pool.incPinLocked(slot)

	var pins pinTable
	pins.init(pool)
	idx, gen := pins.acquire(0, 7, false)
	v1 := PageView{
		h: pageHandle{
			pins:       &pins,
			buf:        &slot.data,
			pageID:     7,
			ticketIdx:  idx,
			ticketGen:  gen,
			usableSize: usableSize,
		},
	}

	if v1.ID() != 7 || v1.Kind() != page.KindTableLeaf || v1.Flags() != 0x05 || v1.PageLSN() != 42 {
		t.Fatalf(
			"unexpected PageView metadata: id=%d kind=%d flags=%d lsn=%d",
			v1.ID(), v1.Kind(), v1.Flags(), v1.PageLSN(),
		)
	}

	th := v1.TypeHeader()
	pl := v1.Payload()
	ru := v1.RawUsable()
	if len(th) != page.TypeHeaderSize || cap(th) != page.TypeHeaderSize {
		t.Fatalf("TypeHeader len/cap = %d/%d, want %d/%d", len(th), cap(th), page.TypeHeaderSize, page.TypeHeaderSize)
	}
	if len(pl) != usableSize-page.EnvelopeSize || cap(pl) != usableSize-page.EnvelopeSize {
		t.Fatalf(
			"Payload len/cap = %d/%d, want %d/%d",
			len(pl), cap(pl), usableSize-page.EnvelopeSize, usableSize-page.EnvelopeSize,
		)
	}
	if len(ru) != usableSize || cap(ru) != usableSize {
		t.Fatalf("RawUsable len/cap = %d/%d, want %d/%d", len(ru), cap(ru), usableSize, usableSize)
	}

	// Copy-safe idempotent Release and generation invalidation.
	v2 := v1
	v1.Release()
	if pins.pinnedCount != 0 || slot.currentPinCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("after first release: pinnedCount=%d slot.pinCount=%d pool.pinnedFrames=%d",
			pins.pinnedCount, slot.currentPinCount(), pool.pinnedFrames.Load())
	}
	v2.Release() // Must NOT underflow or double-unpin.
	if pins.pinnedCount != 0 || slot.currentPinCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("after copy release: pinnedCount=%d slot.pinCount=%d pool.pinnedFrames=%d",
			pins.pinnedCount, slot.currentPinCount(), pool.pinnedFrames.Load())
	}

	// Re-acquiring the freed ticket slot increments generation; stale v2 must still panic & no-op Release.
	pool.incPinLocked(slot)
	idx2, gen2 := pins.acquire(0, 7, false)
	v3 := PageView{
		h: pageHandle{
			pins:       &pins,
			buf:        &slot.data,
			pageID:     7,
			ticketIdx:  idx2,
			ticketGen:  gen2,
			usableSize: usableSize,
		},
	}
	v2.Release() // Must NOT release v3.
	if pins.pinnedCount != 1 || slot.currentPinCount() != 1 {
		t.Fatalf(
			"stale copy Release affected live v3: pinnedCount=%d slot.pinCount=%d",
			pins.pinnedCount,
			slot.currentPinCount(),
		)
	}
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = v2.Payload() })
	v3.Release()
}

func TestWritablePageMutationsAndZeroAllocTickets(t *testing.T) {
	const usableSize = page.PageSize - page.MinEncryptedReserve
	pool, err := newBufferPool(MinCacheFrames*page.PageSize, usableSize, nil, nil, nil)
	if err != nil {
		t.Fatalf("newBufferPool failed: %v", err)
	}

	slot := &pool.slots[0]
	if err := page.InitEnvelope(&slot.data, usableSize, page.KindTableLeaf, 0); err != nil {
		t.Fatalf("InitEnvelope failed: %v", err)
	}
	slot.pageID = 3
	slot.data[usableSize] = 0xEE // sentinel in encrypted tail
	pool.incPinLocked(slot)

	var pins pinTable
	pins.init(pool)
	idx, gen := pins.acquire(0, 3, true)
	w1 := WritablePage{
		h: pageHandle{
			pins:       &pins,
			buf:        &slot.data,
			pageID:     3,
			ticketIdx:  idx,
			ticketGen:  gen,
			usableSize: usableSize,
		},
	}

	if err := w1.SetKind(page.KindInvalid); !errors.Is(err, page.ErrInvalidPageKind) {
		t.Fatalf("SetKind(KindInvalid) = %v, want ErrInvalidPageKind", err)
	}
	if err := w1.SetKind(page.KindTableInterior); err != nil {
		t.Fatalf("SetKind(KindTableInterior) failed: %v", err)
	}
	w1.SetFlags(0x7A)
	if w1.Kind() != page.KindTableInterior || w1.Flags() != 0x7A {
		t.Fatalf("unexpected Kind/Flags: %d / 0x%x", w1.Kind(), w1.Flags())
	}

	// Verify 3-index clamping prevents append from overwriting adjacent regions.
	th := w1.TypeHeader()
	pl := w1.Payload()
	ru := w1.RawUsable()
	th[0] = 0x11
	pl[0] = 0x22
	_ = append(th, 0x99)
	_ = append(pl, 0x88)
	_ = append(ru, 0x77)
	if pl[0] != 0x22 || slot.data[usableSize] != 0xEE {
		t.Fatalf("append escaped 3-index capacity clamp: pl[0]=0x%x tail=0x%x", pl[0], slot.data[usableSize])
	}
	if !bytes.Equal(ru[32:33], []byte{0x22}) {
		t.Fatalf("RawUsable mismatch")
	}

	w2 := w1
	w1.Release()
	w2.Release()
	mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = w2.SetKind(page.KindTableLeaf) })
	mustAssertPanicsWith(t, errUseAfterRelease, func() { w2.SetFlags(0) })

	// Zero-alloc ticket acquire + access + release within inline 8-entry table.
	allocs := testing.AllocsPerRun(100, func() {
		pool.incPinLocked(slot)
		ti, tg := pins.acquire(0, 3, true)
		w := WritablePage{
			h: pageHandle{
				pins:       &pins,
				buf:        &slot.data,
				pageID:     3,
				ticketIdx:  ti,
				ticketGen:  tg,
				usableSize: usableSize,
			},
		}
		_ = w.ID()
		_ = w.Kind()
		_ = w.Flags()
		_ = w.PageLSN()
		_ = w.TypeHeader()
		_ = w.Payload()
		_ = w.RawUsable()
		w.Release()
	})
	if allocs != 0 {
		t.Fatalf("ticket acquire/use/release allocs = %v, want 0", allocs)
	}

	// Growth beyond inline 8 entries and releaseAll.
	var views []PageView
	for range 12 {
		pool.incPinLocked(slot)
		ti, tg := pins.acquire(0, 3, false)
		views = append(views, PageView{
			h: pageHandle{
				pins:       &pins,
				buf:        &slot.data,
				pageID:     3,
				ticketIdx:  ti,
				ticketGen:  tg,
				usableSize: usableSize,
			},
		})
	}
	if pins.pinnedCount != 12 || slot.currentPinCount() != 12 {
		t.Fatalf("pinnedCount/slot.pinCount = %d/%d, want 12/12", pins.pinnedCount, slot.currentPinCount())
	}
	pins.releaseAll()
	if pins.pinnedCount != 0 || slot.currentPinCount() != 0 || pool.pinnedFrames.Load() != 0 {
		t.Fatalf("after releaseAll: pinnedCount=%d slot.pinCount=%d pool.pinnedFrames=%d",
			pins.pinnedCount, slot.currentPinCount(), pool.pinnedFrames.Load())
	}
	for i, v := range views {
		mustAssertPanicsWith(t, errUseAfterRelease, func() { _ = v.ID() })
		_ = i
	}
}
