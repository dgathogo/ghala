package table

import (
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the staged index overlay:
//
// - StagedIndexCandidates proposes the RowIDs whose CURRENT key for the named
//   index falls within encoded-key bounds (nil bound = open): staged inserts
//   under their tentative IDs, and committed rows this transaction re-keyed
//   under their physical IDs. Rows the transaction deleted are never
//   proposed.
// - The overlay is independent of the committed tree: it proposes staged
//   candidates even when the tree is declared-but-not-loaded. The tree
//   remains the source of committed candidates; the index scan merges both.
// - Keys are encoded with the same encoder the tree uses, so overlay and
//   tree candidates are byte-comparable and bounds are consistent.

func overlayCandidates(t *testing.T, v View, name string, low, high []byte, lowIncl, highIncl bool) []page.RowID {
	t.Helper()
	ov, ok := v.(IndexOverlay)
	if !ok {
		t.Fatal("workspace view does not implement IndexOverlay")
	}
	ids, err := ov.StagedIndexCandidates(name, low, high, lowIncl, highIncl)
	if err != nil {
		t.Fatalf("StagedIndexCandidates: %v", err)
	}
	return ids
}

func emailKeyOf(t *testing.T, v View, email string) []byte {
	t.Helper()
	key, ok, err := index.EncodeIndexKey(
		ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(),
		email,
	)
	_ = v
	if err != nil || !ok {
		t.Fatalf("encode email key %q: ok=%v err=%v", email, ok, err)
	}
	return key
}

func TestWorkspaceOverlay_EqualityProposesStagedInserts(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	ids, _, _, err := view.InsertRows([][]any{
		{int64(3), "c@x"},
		{int64(4), "d@x"},
	}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	key := emailKeyOf(t, view, "c@x")
	got := overlayCandidates(t, view, "idx_email", key, key, true, true)
	if !slices.Equal(got, []page.RowID{ids[0]}) {
		t.Fatalf("equality candidates = %v, want [%v]", got, ids[0])
	}

	missing := emailKeyOf(t, view, "missing@x")
	if got := overlayCandidates(t, view, "idx_email", missing, missing, true, true); len(got) != 0 {
		t.Fatalf("candidates for absent key = %v, want none", got)
	}
}

func TestWorkspaceOverlay_PatchedRowProposedUnderNewKeyOnly(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	mover := baseRows[0].RowID // the a@x row

	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: mover, ColIdx: 1, NewVal: "moved@x"}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}

	newKey := emailKeyOf(t, view, "moved@x")
	got := overlayCandidates(t, view, "idx_email", newKey, newKey, true, true)
	if !slices.Equal(got, []page.RowID{mover}) {
		t.Fatalf("new-key candidates = %v, want the patched row %v", got, mover)
	}

	oldKey := emailKeyOf(t, view, "a@x")
	if got := overlayCandidates(t, view, "idx_email", oldKey, oldKey, true, true); len(got) != 0 {
		t.Fatalf("old-key candidates = %v, want none (the row moved away)", got)
	}
}

func TestWorkspaceOverlay_DeletedAndDeadRowsExcluded(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	victim := baseRows[0].RowID

	// A staged insert that is then deleted must not be proposed.
	ids, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{ids[0]}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	// A committed row deleted by the transaction must not be proposed.
	if _, _, err := view.DeleteRows([]page.RowID{victim}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}

	key := emailKeyOf(t, view, "c@x")
	if got := overlayCandidates(t, view, "idx_email", key, key, true, true); len(got) != 0 {
		t.Fatalf("deleted staged row proposed: %v", got)
	}
	aKey := emailKeyOf(t, view, "a@x")
	if got := overlayCandidates(t, view, "idx_email", aKey, aKey, true, true); len(got) != 0 {
		t.Fatalf("deleted committed row proposed: %v", got)
	}
}

func TestWorkspaceOverlay_RangeBounds(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	// Staged emails c@x, e@x, g@x sort between the committed a@x and b@x.
	if _, _, _, err := view.InsertRows([][]any{
		{int64(3), "c@x"},
		{int64(4), "e@x"},
		{int64(5), "g@x"},
	}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	low := emailKeyOf(t, view, "c@x")
	high := emailKeyOf(t, view, "g@x")

	// (low, high) open: only e@x.
	got := overlayCandidates(t, view, "idx_email", low, high, false, false)
	if len(got) != 1 {
		t.Fatalf("open range candidates = %v, want one row", got)
	}
	// [low, high] inclusive: c@x, e@x, g@x.
	got = overlayCandidates(t, view, "idx_email", low, high, true, true)
	if len(got) != 3 {
		t.Fatalf("inclusive range candidates = %v, want three rows", got)
	}
	// [low, ∞): c@x, e@x, g@x.
	got = overlayCandidates(t, view, "idx_email", low, nil, true, false)
	if len(got) != 3 {
		t.Fatalf("lower-bounded candidates = %v, want three rows", got)
	}
	// (∞, low): none of the staged rows.
	got = overlayCandidates(t, view, "idx_email", nil, low, false, false)
	if len(got) != 0 {
		t.Fatalf("upper-bounded candidates = %v, want none", got)
	}
}

func TestWorkspaceOverlay_IndependentOfCommittedTree(t *testing.T) {
	// A declared-but-not-loaded index has no tree; the overlay must still
	// propose the staged candidates (the index scan falls back to a merged
	// full scan when the tree is missing, but the overlay contract does not
	// depend on tree presence).
	tbl := NewTableWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "email", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) { id := next; next++; return id, nil })
	tbl.RegisterIndex(IndexMeta{Name: "idx_email", Columns: []string{"email"}, IsUnique: true}, nil)

	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	ids, _, _, err := view.InsertRows([][]any{{int64(1), "s@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	key := emailKeyOf(t, view, "s@x")
	got := overlayCandidates(t, view, "idx_email", key, key, true, true)
	if !slices.Equal(got, []page.RowID{ids[0]}) {
		t.Fatalf("candidates = %v, want [%v]", got, ids[0])
	}
}
