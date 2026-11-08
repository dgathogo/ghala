package index

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// BenchmarkBTreePage_LeafInsertBatch measures inserting 100 keys into a fresh
// leaf page per iteration, not a single insert.
func BenchmarkBTreePage_LeafInsertBatch(b *testing.B) {
	const numKeys = 100
	keys := make([][]byte, numKeys)
	for i := range numKeys {
		keys[i] = fmt.Appendf(nil, "benchmark-key-%04d-payload", i)
	}
	rowID := page.NewRowID(1, 0)
	buf := make([]byte, page.PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Reuse a preallocated buffer rather than allocating a fresh page each
		// iteration: per-iteration StopTimer/StartTimer (to exclude the
		// allocation) costs ~40µs and makes the benchmark run ~50x longer.
		sp, _ := page.InitSlottedPage(buf, page.PageTypeBTreeLeaf)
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
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := range 100 {
		key := make([]byte, 4)
		key[0] = 0
		key[1] = 0
		key[2] = 0
		key[3] = byte(i)
		_, _ = bp.InsertLeaf(key, page.NewRowID(page.ID(i), 0))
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
	bpTemplate := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := range 60 {
		key := fmt.Appendf(nil, "key-%04d", i)
		_, _ = bpTemplate.InsertLeaf(key, page.NewRowID(page.ID(i), 0))
	}
	buf := make([]byte, page.PageSize)
	_ = bpTemplate.Encode(buf)

	leftBuf := make([]byte, page.PageSize)
	rightBuf := make([]byte, page.PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// See BenchmarkBTreePage_LeafInsertBatch: preallocated buffers avoid the
		// per-iteration allocation and the expensive StopTimer that would
		// otherwise be needed to exclude it.
		sp, _ := page.InitSlottedPage(leftBuf, page.PageTypeBTreeLeaf)
		bp, _ := WrapBTreePage(sp)
		_ = bp.Decode(buf)
		rsp, _ := page.InitSlottedPage(rightBuf, page.PageTypeBTreeLeaf)
		right, _ := WrapBTreePage(rsp)

		_, err := bp.Split(right)
		if err != nil {
			b.Fatal(err)
		}
	}
}
