package table

import (
	"fmt"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/page"
)

// allocSink keeps the compiler from eliding the key computation in the
// allocation test below.
var allocSink string

// TestPrimaryKeyKeySingleIntAllocs pins the single-column integer fast path. A
// single int64 key is the hot path for an autoincrement primary key, so it must
// not go through the strings.Builder: it allocates at most the one string the
// map key requires.
func TestPrimaryKeyKeySingleIntAllocs(t *testing.T) {
	row := []any{int64(1) << 40}
	cols := []int{0}
	allocs := testing.AllocsPerRun(1000, func() {
		allocSink = PrimaryKeyKey(row, cols)
	})
	if allocs > 1 {
		t.Fatalf("single int64 key allocates %.1f times, want <= 1", allocs)
	}
}

func TestPrimaryKeyKey(t *testing.T) {
	// A single-column string key is the value itself.
	if got := PrimaryKeyKey([]any{"abc"}, []int{0}); got != "abc" {
		t.Fatalf("single string key = %q, want the value", got)
	}

	// Distinct values of every supported type produce distinct keys.
	values := []any{
		nil, int64(1), int64(2), float64(1), "1", "2", true, false,
		[]byte("1"), time.Unix(0, 0).UTC(),
	}
	seen := make(map[string]any, len(values))
	for _, v := range values {
		k := PrimaryKeyKey([]any{v}, []int{0})
		if prev, ok := seen[k]; ok {
			t.Fatalf("values %v and %v share key %q", prev, v, k)
		}
		seen[k] = v
	}

	// A composite key is unambiguous even when a value contains the delimiter.
	cols := []int{0, 1}
	if PrimaryKeyKey([]any{"a", "b"}, cols) == PrimaryKeyKey([]any{"a\x00s1:b", ""}, cols) {
		t.Fatal("composite keys collided across a delimiter-bearing value")
	}
}

// pkLookup is the merged-state primary-key index the workspace view exposes to
// the statement executors.
type pkLookup interface {
	LookupPrimaryKey(row []any) (page.RowID, bool, error)
}

// scanCountingView counts how many times a view's Scan is opened, so a test can
// assert the committed state is walked once rather than once per statement.
type scanCountingView struct {
	View
	scans *int
}

func (c scanCountingView) Scan() (RowIterator, error) {
	*c.scans++
	return c.View.Scan()
}

func TestWorkspace_LookupPrimaryKey(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)
	lk, ok := view.(pkLookup)
	if !ok {
		t.Fatal("workspace view does not implement LookupPrimaryKey")
	}

	// A committed row resolves to its physical RowID.
	committedID, found, err := lk.LookupPrimaryKey([]any{int64(1)})
	if err != nil || !found {
		t.Fatalf("committed lookup: found=%v err=%v", found, err)
	}

	// A missing key does not resolve.
	if _, found, err := lk.LookupPrimaryKey([]any{int64(99)}); err != nil || found {
		t.Fatalf("missing lookup: found=%v err=%v", found, err)
	}

	// A staged insert resolves to its tentative RowID.
	ids, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if id, found, err := lk.LookupPrimaryKey([]any{int64(3)}); err != nil || !found || id != ids[0] {
		t.Fatalf("staged lookup: id=%v found=%v err=%v want %v", id, found, err, ids[0])
	}

	// A patched committed row moves to its new key.
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: committedID, ColIdx: 0, NewVal: int64(10)}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, found, _ := lk.LookupPrimaryKey([]any{int64(1)}); found {
		t.Fatal("old key still resolves after the row's key changed")
	}
	if id, found, _ := lk.LookupPrimaryKey([]any{int64(10)}); !found || id != committedID {
		t.Fatalf("patched lookup: id=%v found=%v want %v", id, found, committedID)
	}

	// A patch that leaves the primary key unchanged keeps the row indexed.
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: committedID, ColIdx: 1, NewVal: "z@x"}},
		nil,
	); err != nil {
		t.Fatalf("staged non-key update: %v", err)
	}
	if id, found, _ := lk.LookupPrimaryKey([]any{int64(10)}); !found || id != committedID {
		t.Fatalf("lookup after non-key update: id=%v found=%v want %v", id, found, committedID)
	}

	// A deleted committed row disappears.
	secondID, found, err := lk.LookupPrimaryKey([]any{int64(2)})
	if err != nil || !found {
		t.Fatalf("lookup row 2: found=%v err=%v", found, err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{secondID}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	if _, found, _ := lk.LookupPrimaryKey([]any{int64(2)}); found {
		t.Fatal("deleted committed row still resolves")
	}

	// A deleted staged row disappears.
	if _, _, err := view.DeleteRows(ids, nil); err != nil {
		t.Fatalf("staged delete of staged row: %v", err)
	}
	if _, found, _ := lk.LookupPrimaryKey([]any{int64(3)}); found {
		t.Fatal("deleted staged row still resolves")
	}
}

func TestWorkspace_LookupPrimaryKeyScansCommittedOnce(t *testing.T) {
	base, _, _ := newWorkspaceFixture(t)

	var scans int
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", scanCountingView{View: base, scans: &scans})
	lk, ok := view.(pkLookup)
	if !ok {
		t.Fatal("workspace view does not implement LookupPrimaryKey")
	}

	for i := range 100 {
		if _, _, err := lk.LookupPrimaryKey([]any{int64(i)}); err != nil {
			t.Fatalf("lookup %d: %v", i, err)
		}
		if _, _, _, err := view.InsertRows([][]any{{int64(1000 + i), fmt.Sprintf("x%d@x", i)}}, nil); err != nil {
			t.Fatalf("staged insert %d: %v", i, err)
		}
	}

	if scans != 1 {
		t.Fatalf("committed scan opened %d times, want 1", scans)
	}
}
