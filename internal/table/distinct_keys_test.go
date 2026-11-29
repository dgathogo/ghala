package table

import (
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
)

// newDistinctTable builds a one-column table with a live non-unique index on k,
// so DistinctKeys has a tree to count.
func newDistinctTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"k"},
		[]ColumnMeta{{Name: "k", TypeID: encoding.TypeInt}},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	var treeID uint32 = 100
	tbl.RegisterIndex(
		IndexMeta{Name: "idx_k", Columns: []string{"k"}},
		index.NewTree(treeID, func() (uint32, error) {
			treeID++
			return treeID, nil
		}),
	)
	return tbl
}

// TestTable_DistinctKeys pins the count and the missing-tree fallback.
func TestTable_DistinctKeys(t *testing.T) {
	tbl := newDistinctTable(t)
	if _, ok := tbl.DistinctKeys("idx_k"); !ok {
		t.Fatal("DistinctKeys on an empty tree reported no count")
	}
	if got, _ := tbl.DistinctKeys("idx_k"); got != 0 {
		t.Errorf("DistinctKeys = %d, want 0", got)
	}

	// Three rows, two distinct keys.
	rows := [][]any{{int64(1)}, {int64(1)}, {int64(2)}}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got, ok := tbl.DistinctKeys("idx_k"); !ok || got != 2 {
		t.Errorf("DistinctKeys = %d ok=%v, want 2 true", got, ok)
	}

	if _, ok := tbl.DistinctKeys("missing"); ok {
		t.Error("DistinctKeys on a missing index reported a count")
	}
}

// TestTable_DistinctKeysConcurrentWithInsert pins that a plan-time distinct-key
// read takes the table's read lock, so it does not race a concurrent writer's
// index maintenance. Run under -race.
func TestTable_DistinctKeysConcurrentWithInsert(t *testing.T) {
	tbl := newDistinctTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(0)}}, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const iters = 300
	const readers = 4
	var wg sync.WaitGroup
	wg.Add(1 + readers)
	go func() {
		defer wg.Done()
		for i := range iters {
			row := [][]any{{int64(i + 1)}}
			if _, _, _, err := tbl.InsertRows(row, nil); err != nil {
				t.Errorf("insert: %v", err)
				return
			}
		}
	}()
	for range readers {
		go func() {
			defer wg.Done()
			for range iters {
				if _, ok := tbl.DistinctKeys("idx_k"); !ok {
					t.Error("DistinctKeys reported no count")
					return
				}
			}
		}()
	}
	wg.Wait()

	// Every inserted key is distinct, so the count is the row count.
	if got, _ := tbl.DistinctKeys("idx_k"); got != iters+1 {
		t.Errorf("DistinctKeys = %d, want %d", got, iters+1)
	}
}

// TestSessionView_DistinctKeys pins that a session-bound view reads the count
// through its reader (the session holds the table's read lock).
func TestSessionView_DistinctKeys(t *testing.T) {
	tbl := newDistinctTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1)}, {int64(1)}, {int64(2)}}, nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	set := NewSessionSet()
	defer set.Close()
	bound := set.Bind(tbl)
	if got, ok := bound.DistinctKeys("idx_k"); !ok || got != 2 {
		t.Errorf("sessionView.DistinctKeys = %d ok=%v, want 2 true", got, ok)
	}
}

// TestWorkspaceView_DistinctKeys pins the workspace view's count, both unbound
// and session-bound (through the workspace reader).
func TestWorkspaceView_DistinctKeys(t *testing.T) {
	tbl := newDistinctTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1)}, {int64(2)}}, nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	ws := NewWorkspace(nil)
	v := ws.ViewFor("t", tbl)
	if got, ok := v.DistinctKeys("idx_k"); !ok || got != 2 {
		t.Errorf("workspaceView.DistinctKeys = %d ok=%v, want 2 true", got, ok)
	}
	set := NewSessionSet()
	defer set.Close()
	bound := set.Bind(v)
	if got, ok := bound.DistinctKeys("idx_k"); !ok || got != 2 {
		t.Errorf("session-bound workspaceView.DistinctKeys = %d ok=%v, want 2 true", got, ok)
	}
}

func TestTable_CountRange(t *testing.T) {
	tbl := newDistinctTable(t)
	if _, ok := tbl.CountRange("missing", nil, nil, true, true); ok {
		t.Fatal("CountRange on missing index reported ok=true")
	}
	rows := [][]any{{int64(1)}, {int64(1)}, {int64(2)}, {int64(5)}, {int64(9)}}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	lo, _, err := index.EncodeIndexKey(tbl.ColumnMeta()[0].KeyMeta(), int64(2))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if got, ok := tbl.CountRange("idx_k", lo, nil, true, false); !ok || got != 3 {
		t.Fatalf("Table.CountRange = (%d, %v), want (3, true)", got, ok)
	}
	set := NewSessionSet()
	defer set.Close()
	if got, ok := set.Bind(tbl).CountRange("idx_k", lo, nil, false, false); !ok || got != 2 {
		t.Fatalf("sessionView.CountRange = (%d, %v), want (2, true)", got, ok)
	}
	ws := NewWorkspace(nil)
	wv := ws.ViewFor("t", tbl)
	if got, ok := wv.CountRange("idx_k", lo, nil, true, false); !ok || got != 3 {
		t.Fatalf("workspaceView.CountRange = (%d, %v), want (3, true)", got, ok)
	}
	if got, ok := set.Bind(wv).CountRange("idx_k", lo, nil, false, false); !ok || got != 2 {
		t.Fatalf("session workspaceView.CountRange = (%d, %v), want (2, true)", got, ok)
	}
}
