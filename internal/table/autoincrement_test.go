package table

import (
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// newAutoIncrementTable builds a committed table with an identity primary key
// and a value column, seeded with the given identity values.
func newAutoIncrementTable(t *testing.T, ids ...int64) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "name"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsAutoIncrement: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	if len(ids) > 0 {
		rows := make([][]any, len(ids))
		for i, id := range ids {
			rows[i] = []any{id, "seed"}
		}
		if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
			t.Fatalf("seed insert: %v", err)
		}
	}
	return tbl
}

// maxAutoIncrementView is the merged-state identity counter the workspace view
// exposes to the statement executors.
type maxAutoIncrementView interface {
	MaxAutoIncrement(colIdx int) (int64, error)
}

// TestWorkspace_MaxAutoIncrement checks the merged-state identity counter: it
// seeds from the committed maximum, advances on a staged insert and on an
// update that touches the identity column, and never lowers on a delete.
func TestWorkspace_MaxAutoIncrement(t *testing.T) {
	base := newAutoIncrementTable(t, 1, 2)
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", base)
	ai, ok := view.(maxAutoIncrementView)
	if !ok {
		t.Fatal("workspace view does not implement MaxAutoIncrement")
	}

	if got, err := ai.MaxAutoIncrement(0); err != nil || got != 2 {
		t.Fatalf("seed max = %d err=%v, want 2", got, err)
	}

	// A staged insert advances the counter.
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "a"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if got, _ := ai.MaxAutoIncrement(0); got != 3 {
		t.Fatalf("after insert max = %d, want 3", got)
	}

	// An explicit higher value advances it; a lower one does not lower it.
	if _, _, _, err := view.InsertRows([][]any{{int64(10), "b"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(5), "c"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if got, _ := ai.MaxAutoIncrement(0); got != 10 {
		t.Fatalf("after explicit inserts max = %d, want 10", got)
	}

	// An update that raises the identity column advances it.
	committedID, found, err := view.(pkLookup).LookupPrimaryKey([]any{int64(1)})
	if err != nil || !found {
		t.Fatalf("lookup committed row: found=%v err=%v", found, err)
	}
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: committedID, ColIdx: 0, NewVal: int64(20)}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if got, _ := ai.MaxAutoIncrement(0); got != 20 {
		t.Fatalf("after update max = %d, want 20", got)
	}

	// A delete does not lower the counter.
	if _, _, err := view.DeleteRows([]page.RowID{committedID}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	if got, _ := ai.MaxAutoIncrement(0); got != 20 {
		t.Fatalf("after delete max = %d, want 20", got)
	}
}

// TestWorkspace_MaxAutoIncrementScansCommittedOnce guards the O(N²) regression:
// a transaction of N inserts must seed the identity counter from the committed
// state at most once, not once per insert.
func TestWorkspace_MaxAutoIncrementScansCommittedOnce(t *testing.T) {
	base := newAutoIncrementTable(t, 1, 2)

	var scans int
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", scanCountingView{View: base, scans: &scans})
	ai, ok := view.(maxAutoIncrementView)
	if !ok {
		t.Fatal("workspace view does not implement MaxAutoIncrement")
	}

	for i := range 100 {
		next, err := ai.MaxAutoIncrement(0)
		if err != nil {
			t.Fatalf("max %d: %v", i, err)
		}
		if _, _, _, err := view.InsertRows([][]any{{next + 1, "x"}}, nil); err != nil {
			t.Fatalf("staged insert %d: %v", i, err)
		}
	}

	if scans != 1 {
		t.Fatalf("committed scan opened %d times, want 1", scans)
	}
}

// TestTable_MaxAutoIncrementCache checks the base table's identity cache: it
// seeds from the heap once, advances on insert, and advances on an update that
// raises the identity column.
func TestTable_MaxAutoIncrementCache(t *testing.T) {
	base := newAutoIncrementTable(t, 1, 2, 3)
	if got, err := base.maxAutoIncrement(0); err != nil || got != 3 {
		t.Fatalf("seed max = %d err=%v, want 3", got, err)
	}
	if _, ok := base.autoIncMax[0]; !ok {
		t.Fatal("cache not seeded after maxAutoIncrement")
	}

	// An insert advances the cache.
	if _, _, _, err := base.InsertRows([][]any{{int64(9), "x"}}, nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got, _ := base.maxAutoIncrement(0); got != 9 {
		t.Fatalf("max after insert = %d, want 9", got)
	}

	// An update that raises the identity column advances the cache.
	ids, _, _, err := base.InsertRows([][]any{{int64(4), "y"}}, nil)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, _, err := base.UpdateRows(
		[]CellUpdate{{RowID: ids[0], ColIdx: 0, NewVal: int64(50)}},
		nil,
	); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, _ := base.maxAutoIncrement(0); got != 50 {
		t.Fatalf("max after update = %d, want 50", got)
	}
}

// TestTable_MaxAutoIncrementConcurrent exercises the cache's double-checked
// locking under the race detector: concurrent seeding and inserts must not race
// on the cache map.
func TestTable_MaxAutoIncrementConcurrent(t *testing.T) {
	base := newAutoIncrementTable(t)
	const goroutines = 8
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range 50 {
				if _, err := base.maxAutoIncrement(0); err != nil {
					t.Errorf("maxAutoIncrement: %v", err)
					return
				}
				if _, _, _, err := base.InsertRows([][]any{{int64(g*1000 + i + 1), "x"}}, nil); err != nil {
					t.Errorf("insert: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}
