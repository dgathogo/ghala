package table

import "testing"

// TestUpdateRows_NoOpSkipsPage pins the no-op detection: an update that encodes
// the row identically to its stored form touches no page and moves no index
// key, so a commit can skip its WAL frame and barrier.
func TestUpdateRows_NoOpSkipsPage(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), "a@x.com"}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	touched, undo, err := tbl.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "a@x.com"}},
		nil,
	)
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if len(touched) != 0 {
		t.Errorf("no-op update touched %d pages, want 0", len(touched))
	}
	if len(undo) != 0 {
		t.Errorf("no-op update produced %d undo entries, want 0", len(undo))
	}
	ids, err := tree.LookupAll(emailKey(t, "a@x.com"))
	if err != nil {
		t.Fatalf("LookupAll: %v", err)
	}
	if len(ids) != 1 || ids[0] != rowIDs[0] {
		t.Errorf("index entry = %v, want [%v]", ids, rowIDs[0])
	}
}

// TestUpdateRows_RealChangeTouchesPage is the complement: a genuine change still
// dirties the page and moves the index key.
func TestUpdateRows_RealChangeTouchesPage(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), "a@x.com"}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	touched, undo, err := tbl.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "b@x.com"}},
		nil,
	)
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if len(touched) == 0 {
		t.Error("real update touched no page, want at least one")
	}
	if len(undo) != 1 {
		t.Errorf("real update produced %d undo entries, want 1", len(undo))
	}
	if ids, _ := tree.LookupAll(emailKey(t, "a@x.com")); len(ids) != 0 {
		t.Errorf("stale index entry for the old key: %v", ids)
	}
	if ids, _ := tree.LookupAll(emailKey(t, "b@x.com")); len(ids) != 1 {
		t.Errorf("missing index entry for the new key: %v", ids)
	}
}
