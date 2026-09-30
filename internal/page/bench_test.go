package page

import (
	"fmt"
	"testing"
)

func BenchmarkBTreePage_LeafInsert(b *testing.B) {
	const numKeys = 100
	keys := make([][]byte, numKeys)
	for i := range numKeys {
		keys[i] = fmt.Appendf(nil, "benchmark-key-%04d-payload", i)
	}
	rowID := NewRowID(1, 0)
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Reuse a preallocated buffer rather than allocating a fresh page each
		// iteration: per-iteration StopTimer/StartTimer (to exclude the
		// allocation) costs ~40µs and makes the benchmark run ~50x longer.
		sp, _ := InitSlottedPage(buf, PageTypeBTreeLeaf)
		bp, _ := WrapBTreePage(sp)

		for i := range numKeys {
			_, err := bp.InsertLeaf(keys[i], rowID)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkBTreePage_LeafLookup(b *testing.B) {
	bp := NewBTreePage(PageTypeBTreeLeaf)
	for i := range 100 {
		key := make([]byte, 4)
		key[0] = 0
		key[1] = 0
		key[2] = 0
		key[3] = byte(i)
		_, _ = bp.InsertLeaf(key, NewRowID(ID(i), 0))
	}
	target := make([]byte, 4)
	target[3] = 50

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := bp.LookupLeaf(target)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBTreePage_Split(b *testing.B) {
	bpTemplate := NewBTreePage(PageTypeBTreeLeaf)
	for i := range 60 {
		key := fmt.Appendf(nil, "key-%04d", i)
		_, _ = bpTemplate.InsertLeaf(key, NewRowID(ID(i), 0))
	}
	buf := make([]byte, PageSize)
	_ = bpTemplate.Encode(buf)

	leftBuf := make([]byte, PageSize)
	rightBuf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// See BenchmarkBTreePage_LeafInsert: preallocated buffers avoid the
		// per-iteration allocation and the expensive StopTimer that would
		// otherwise be needed to exclude it.
		sp, _ := InitSlottedPage(leftBuf, PageTypeBTreeLeaf)
		bp, _ := WrapBTreePage(sp)
		_ = bp.Decode(buf)
		rsp, _ := InitSlottedPage(rightBuf, PageTypeBTreeLeaf)
		right, _ := WrapBTreePage(rsp)

		_, err := bp.Split(right)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPageDirectory_LockFreeRead(b *testing.B) {
	reclaimer := NewEpochReclaimer(16)
	defer reclaimer.Close()

	pd := NewDirectory(100, reclaimer)
	buf := reclaimer.Allocate()
	pd.Store(1, buf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p := pd.Load(1)
		if p == nil {
			b.Fatal("load failed")
		}
	}
}

func BenchmarkCoW_UpdateAndSwap(b *testing.B) {
	reclaimer := NewEpochReclaimer(16)
	defer reclaimer.Close()

	pd := NewDirectory(100, reclaimer)
	cow := NewCoWManager(pd, reclaimer)

	initBuf := reclaimer.Allocate()
	pd.Store(1, initBuf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		oldBuf, newBuf, err := cow.BeginCoW(1)
		if err != nil {
			b.Fatal(err)
		}
		newBuf[0] = 0x42
		if !cow.CommitCoW(1, oldBuf, newBuf) {
			b.Fatal("commit failed")
		}
		reclaimer.Reclaim()
	}
}

func BenchmarkForwarding_BackPointer(b *testing.B) {
	f := NewForwarding(NewRowID(1, 0), NewRowID(2, 5))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = f.BackPointer()
	}
}

func BenchmarkForwarding_RedirectTo(b *testing.B) {
	f := NewForwarding(NewRowID(1, 0), NewRowID(2, 5))
	target := NewRowID(3, 9)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f.RedirectTo(target)
	}
}

func BenchmarkForwarding_EncodeRedirect(b *testing.B) {
	target := NewRowID(7, 3)
	buf := make([]byte, RowIDSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeRedirect(buf, target); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComputeHeaderOffsets(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = ComputeHeaderOffsets(FlagForwardingTarget, 100, 10)
	}
}

func BenchmarkNullBitmap_IsNull(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(50)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = nb.IsNull(50)
	}
}

func BenchmarkNullBitmap_Encode(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(10)
	nb.SetNull(99)
	buf := make([]byte, nb.ByteCount())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := nb.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNullBitmap_Decode(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(10)
	nb.SetNull(99)
	buf := make([]byte, nb.ByteCount())
	_ = nb.Encode(buf)

	var decoded NullBitmap
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf, 100, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateRowSize_WithinLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateRowSize_AtLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(MaxRowSize); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateRowSize_OverLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(MaxRowSize + 1); err == nil {
			b.Fatal("expected ErrRowTooLarge")
		}
	}
}

func BenchmarkRowID_Encode(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, RowIDSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := r.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_Decode(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, RowIDSize)
	_ = r.Encode(buf)

	var decoded RowID
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_EncodeBackPointer(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, BackPointerSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := r.EncodeBackPointer(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_DecodeBackPointer(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, BackPointerSize)
	_ = r.EncodeBackPointer(buf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := DecodeBackPointer(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSlottedPage_Insert(b *testing.B) {
	payload := []byte("zenithdb benchmark row payload of reasonable length")
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		for range 10 {
			_, _ = sp.Insert(payload)
		}
	}
}

func BenchmarkSlottedPage_Get(b *testing.B) {
	sp := NewSlottedPage(PageTypeHeap)
	payload := []byte("zenithdb benchmark row payload for zero allocation reads")
	slot, _ := sp.Insert(payload)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := sp.Get(slot)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSlottedPage_Compact(b *testing.B) {
	payload := []byte("zenithdb benchmark compact payload")
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		s0, _ := sp.Insert(payload)
		s1, _ := sp.Insert(payload)
		_, _ = sp.Insert(payload)
		_ = sp.Delete(s0)
		_ = sp.Delete(s1)

		if err := sp.Compact(); err != nil {
			b.Fatal(err)
		}
	}
}
