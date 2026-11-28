package index

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

func BenchmarkBTreePage_LeafInsertBatch(b *testing.B) {
	const numKeys = 100
	keys := make([][]byte, numKeys)
	for i := range numKeys {
		keys[i] = fmt.Appendf(nil, "benchmark-key-%04d-payload", i)
	}
	rowID := page.NewRowID(1, 0)
	buf := make([]byte, page.PageSize)

	b.ReportAllocs()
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

var (
	benchSink      []page.RowID
	benchSinkTree  *Tree
	benchSinkBytes []byte
)

// benchKeys encodes rows int keys in ascending order.
func benchKeys(b *testing.B, rows int) [][]byte {
	b.Helper()
	meta := KeyMeta{TypeID: encoding.TypeInt}
	keys := make([][]byte, rows)
	for i := range rows {
		k, ok, err := EncodeIndexKey(meta, int64(i))
		if err != nil || !ok {
			b.Fatalf("encode key %d: ok=%v err=%v", i, ok, err)
		}
		keys[i] = k
	}
	return keys
}

func BenchmarkEncodeDoubleKey(b *testing.B) {
	val := 123.456

	b.ReportAllocs()
	for b.Loop() {
		_ = EncodeDoubleKey(val)
	}
}

// benchTree builds a single-column int-key tree populated directly, one entry
// per row in row order — the state DML key maintenance produces.
func benchTree(b *testing.B, rows int) *Tree {
	b.Helper()
	var nextID uint32 = 2
	tree := NewTree(1, func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})
	meta := KeyMeta{TypeID: encoding.TypeInt}
	for i := range rows {
		key, ok, err := EncodeIndexKey(meta, int64(i))
		if err != nil || !ok {
			b.Fatalf("encode key %d: ok=%v err=%v", i, ok, err)
		}
		if err := tree.Insert(key, page.RowID(uint64(i+1))); err != nil {
			b.Fatalf("tree insert %d failed: %v", i, err)
		}
	}
	return tree
}

// BenchmarkIndexTree_LookupRange isolates the tree walk itself — descent,
// backward step, run collection — without row materialization or predicate
// re-verification, so operator-level numbers in exec can be decomposed.
func BenchmarkIndexTree_LookupRange(b *testing.B) {
	const rows = 100_000
	tree := benchTree(b, rows)

	for _, selectivity := range []int{1, 50} {
		threshold := int64(rows) * int64(100-selectivity) / 100
		key, ok, err := EncodeIndexKey(KeyMeta{TypeID: encoding.TypeInt}, threshold)
		if err != nil || !ok {
			b.Fatalf("encode threshold: ok=%v err=%v", ok, err)
		}
		b.Run(fmt.Sprintf("%d%%", selectivity), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ids, err := tree.LookupRange(key, nil, false, false)
				if err != nil {
					b.Fatal(err)
				}
				benchSink = ids
			}
		})
	}
}

// BenchmarkIndexTree_InsertBatch measures building a tree of rows entries from
// scratch, exercising leaf splits and interior growth. ns/op covers the whole
// build; divide by rows for the amortized per-insert cost.
func BenchmarkIndexTree_InsertBatch(b *testing.B) {
	const rows = 10_000
	keys := benchKeys(b, rows)

	b.ReportAllocs()
	for b.Loop() {
		var nextID uint32 = 2
		alloc := func() (uint32, error) {
			nextID++
			return nextID - 1, nil
		}
		tree := NewTree(1, alloc)
		for i := range rows {
			if err := tree.Insert(keys[i], page.RowID(uint64(i+1))); err != nil {
				b.Fatal(err)
			}
		}
		benchSinkTree = tree
	}
}

// BenchmarkIndexTree_LookupAll isolates a point lookup — interior descent plus
// leaf scan — cycling through every key of a populated tree.
func BenchmarkIndexTree_LookupAll(b *testing.B) {
	const rows = 100_000
	tree := benchTree(b, rows)
	keys := benchKeys(b, rows)

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		ids, err := tree.LookupAll(keys[i])
		if err != nil {
			b.Fatal(err)
		}
		benchSink = ids
		i++
		if i == rows {
			i = 0
		}
	}
}

// BenchmarkIndexTree_LastAtOrBefore isolates the predecessor seek over a
// populated tree.
func BenchmarkIndexTree_LastAtOrBefore(b *testing.B) {
	const rows = 100_000
	tree := benchTree(b, rows)
	probe, ok, err := EncodeIndexKey(KeyMeta{TypeID: encoding.TypeInt}, int64(rows*3/4))
	if err != nil || !ok {
		b.Fatalf("encode probe: ok=%v err=%v", ok, err)
	}

	b.ReportAllocs()
	for b.Loop() {
		k, found, err := tree.LastAtOrBefore(probe)
		if err != nil {
			b.Fatal(err)
		}
		benchSinkBytes = k
		_ = found
	}
}

// BenchmarkIndexTree_Flush measures serializing every page in the chain.
func BenchmarkIndexTree_Flush(b *testing.B) {
	const rows = 10_000
	tree := benchTree(b, rows)

	b.ReportAllocs()
	for b.Loop() {
		if err := tree.Flush(func(_ uint32, buf []byte) error {
			benchSinkBytes = buf
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkIndexTree_LoadTree measures reconstructing a tree from its flushed
// page images.
func BenchmarkIndexTree_LoadTree(b *testing.B) {
	const rows = 10_000
	tree := benchTree(b, rows)
	images := make(map[uint32][]byte)
	if err := tree.Flush(func(pageID uint32, buf []byte) error {
		images[pageID] = append([]byte(nil), buf...)
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	read := func(pageID uint32, buf []byte) error {
		img, ok := images[pageID]
		if !ok {
			return fmt.Errorf("missing page %d", pageID)
		}
		copy(buf, img)
		return nil
	}

	b.ReportAllocs()
	for b.Loop() {
		loaded, err := LoadTree(tree.HeadID(), read, nil)
		if err != nil {
			b.Fatal(err)
		}
		benchSinkTree = loaded
	}
}
