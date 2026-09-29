package index

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

var benchSink []page.RowID

func BenchmarkEncodeDoubleKey(b *testing.B) {
	val := 123.456

	b.ReportAllocs()
	b.ResetTimer()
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
