package index

import (
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// DistinctKeys counts the distinct keys in the leaf chain. Keys are stored
// sorted, so equal keys are adjacent; the count is the number of runs. It is the
// equality selectivity denominator (rowCount / distinctKeys) the planner reads,
// so it must be exact and must survive splits and duplicates that span pages.

func TestIndexTree_DistinctKeysEmpty(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	got, ok := tree.DistinctKeys()
	if !ok {
		t.Fatal("DistinctKeys on an empty tree reported no count")
	}
	if got != 0 {
		t.Errorf("DistinctKeys = %d, want 0", got)
	}
}

func TestIndexTree_DistinctKeysAllDistinct(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	const n = 40
	for i := range n {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	got, ok := tree.DistinctKeys()
	if !ok {
		t.Fatal("DistinctKeys reported no count")
	}
	if got != n {
		t.Errorf("DistinctKeys = %d, want %d", got, n)
	}
}

// TestIndexTree_DistinctKeysDuplicatesSpanningPages forces a split with a small
// key set repeated many times, so duplicates straddle page boundaries; the count
// must still be the number of distinct keys, not the entry count.
func TestIndexTree_DistinctKeysDuplicatesSpanningPages(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	const distinct = 3
	const copies = 60 // well past one leaf's capacity
	for i := range copies {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i%distinct))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if tree.Count() != copies {
		t.Fatalf("Count = %d, want %d", tree.Count(), copies)
	}
	got, ok := tree.DistinctKeys()
	if !ok {
		t.Fatal("DistinctKeys reported no count")
	}
	if got != distinct {
		t.Errorf("DistinctKeys = %d, want %d", got, distinct)
	}
}

// TestIndexTree_DistinctKeysCacheInvalidates pins that the cached count tracks
// mutations: a duplicate insert leaves it unchanged, a new key advances it, and
// Clear resets it.
func TestIndexTree_DistinctKeysCacheInvalidates(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	key := func(v int64) []byte { return EncodeInt64KeyBytes(make([]byte, 8), v) }

	if err := tree.Insert(key(1), page.RowID(1)); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := tree.Insert(key(2), page.RowID(2)); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got, _ := tree.DistinctKeys(); got != 2 {
		t.Fatalf("DistinctKeys = %d, want 2", got)
	}

	// A duplicate key must not change the count.
	if err := tree.Insert(key(1), page.RowID(3)); err != nil {
		t.Fatalf("insert dup: %v", err)
	}
	if got, _ := tree.DistinctKeys(); got != 2 {
		t.Errorf("after duplicate insert DistinctKeys = %d, want 2", got)
	}

	// A new key advances the count.
	if err := tree.Insert(key(3), page.RowID(4)); err != nil {
		t.Fatalf("insert new: %v", err)
	}
	if got, _ := tree.DistinctKeys(); got != 3 {
		t.Errorf("after new insert DistinctKeys = %d, want 3", got)
	}

	// Clear empties the tree.
	if err := tree.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got, _ := tree.DistinctKeys(); got != 0 {
		t.Errorf("after Clear DistinctKeys = %d, want 0", got)
	}
}

// TestIndexTree_DistinctKeysAfterDelete pins that a delete invalidates the cache
// and the recount reflects the removed key.
func TestIndexTree_DistinctKeysAfterDelete(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	key := func(v int64) []byte { return EncodeInt64KeyBytes(make([]byte, 8), v) }
	for i := int64(1); i <= 3; i++ {
		if err := tree.Insert(key(i), page.RowID(i)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if got, _ := tree.DistinctKeys(); got != 3 {
		t.Fatalf("DistinctKeys = %d, want 3", got)
	}
	if err := tree.Delete(key(2)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, _ := tree.DistinctKeys(); got != 2 {
		t.Errorf("after delete DistinctKeys = %d, want 2", got)
	}
}

// TestIndexTree_DistinctKeysConcurrentReaders pins that concurrent readers
// warming an invalidated cache do not race on the cached count. Run under -race.
func TestIndexTree_DistinctKeysConcurrentReaders(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	const distinct = 30
	for i := range distinct {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	const readers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(readers)
	for range readers {
		go func() {
			defer wg.Done()
			<-start
			got, ok := tree.DistinctKeys()
			if !ok || got != distinct {
				t.Errorf("DistinctKeys = %d ok=%v, want %d true", got, ok, distinct)
			}
		}()
	}
	close(start)
	wg.Wait()
}
