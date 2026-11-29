package table

import (
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the staged-write workspace:
//
// - A workspace stages a transaction's row changes without touching the
//   committed table: staged inserts carry tentative RowIDs (nonzero flags,
//   a space physical RowIDs never use), updates are patches over committed
//   rows, deletes hide rows, and delete-all hides the whole committed state.
// - The workspace view merges committed and staged state for the writer: a
//   scan yields committed rows (patched, minus deletes) in physical order
//   followed by staged inserts in stage order; RowAt resolves tentative and
//   patched rows; RowCount counts the merged state.
// - Unique-index constraints are enforced over committed + staged state at
//   stage time: a duplicate against either state is rejected, a key freed by
//   a staged delete or freed by a staged update can be reused, and a row may
//   keep its own key.
// - Apply replays the staged operations through the committed view in
//   delete-all, delete, update, insert order, so a key freed by a staged
//   delete is free for a staged insert at apply time; a failed apply reports
//   the tables already applied so the caller can revert them.
// - Reset discards all staged state; the staged-row limit is a hard error.

// newWorkspaceFixture returns a committed pool-backed table with a unique
// index on email, seeded with two rows, plus a workspace view over it.
func newWorkspaceFixture(t *testing.T) (*Table, *Workspace, View) {
	t.Helper()
	base, _ := newIndexedTable(t)
	if _, _, _, err := base.InsertRows([][]any{
		{int64(1), "a@x"},
		{int64(2), "b@x"},
	}, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	ws := NewWorkspace(nil)
	return base, ws, ws.ViewFor("t", base)
}

// collectViewRows drains a view's scan into value slices and row IDs.
func collectViewRows(t *testing.T, v View) ([]Row, error) {
	t.Helper()
	iter, err := v.Scan()
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()
	var rows []Row
	for {
		r, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, r.Clone())
	}
}

func TestWorkspaceView_StagedInsertMergesIntoScan(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	ids, touched, undo, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("rowIDs = %v, want one tentative ID", ids)
	}
	if ids[0].Flags() == 0 {
		t.Fatalf("staged insert returned physical-looking RowID %v", ids[0])
	}
	if len(touched) != 0 || len(undo) != 0 {
		t.Fatalf("staging must not touch pages or produce undo entries: touched=%v undo=%v", touched, undo)
	}

	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("merged scan has %d rows, want 3: %v", len(rows), rows)
	}
	// Committed rows first in physical order, then staged inserts in stage
	// order.
	if rows[2].RowID != ids[0] || rows[2].Values[1] != "c@x" {
		t.Fatalf("staged row not last in merged scan: %v", rows[2])
	}

	// The committed table is untouched by staging.
	if base.RowCount() != 2 {
		t.Fatalf("committed row count = %d after staging, want 2", base.RowCount())
	}

	// RowAt resolves the tentative ID to the staged values.
	row, err := view.RowAt(ids[0])
	if err != nil {
		t.Fatalf("RowAt(tentative): %v", err)
	}
	if row[0] != int64(3) || row[1] != "c@x" {
		t.Fatalf("staged row = %v, want [3 c@x]", row)
	}

	if got := view.RowCount(); got != 3 {
		t.Fatalf("merged RowCount = %d, want 3", got)
	}
}

func TestWorkspaceView_StagedUpdatePatchesCommittedRow(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	// Find the committed RowID of the "a@x" row through the base table.
	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	target := baseRows[0].RowID

	if _, undo, err := view.UpdateRows(
		[]CellUpdate{{RowID: target, ColIdx: 1, NewVal: "patched@x"}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	} else if len(undo) != 0 {
		t.Fatalf("staged update produced undo entries: %v", undo)
	}

	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("merged scan has %d rows, want 2", len(rows))
	}
	if rows[0].Values[1] != "patched@x" {
		t.Fatalf("patch not visible in merged scan: %v", rows[0])
	}
	if rows[0].RowID != target {
		t.Fatalf("patched row kept RowID %v, want %v", rows[0].RowID, target)
	}

	// The committed payload is untouched.
	baseRow, err := base.RowAt(target)
	if err != nil {
		t.Fatalf("base RowAt: %v", err)
	}
	if baseRow[1] != "a@x" {
		t.Fatalf("committed row mutated by staging: %v", baseRow)
	}

	// RowAt through the view shows the patch.
	row, err := view.RowAt(target)
	if err != nil {
		t.Fatalf("view RowAt: %v", err)
	}
	if row[1] != "patched@x" {
		t.Fatalf("view RowAt = %v, want patched value", row)
	}
}

func TestWorkspaceView_StagedDeleteHidesRow(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	target := baseRows[1].RowID

	if _, undo, err := view.DeleteRows([]page.RowID{target}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	} else if len(undo) != 0 {
		t.Fatalf("staged delete produced undo entries: %v", undo)
	}

	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	if len(rows) != 1 || rows[0].RowID != baseRows[0].RowID {
		t.Fatalf("merged scan = %v, want only the surviving committed row", rows)
	}
	if got := view.RowCount(); got != 1 {
		t.Fatalf("merged RowCount = %d, want 1", got)
	}
	if _, err := view.RowAt(target); !errors.Is(err, page.ErrSlotDeleted) {
		t.Fatalf("deleted row RowAt = %v, want ErrSlotDeleted", err)
	}
	// The committed row still exists.
	if base.RowCount() != 2 {
		t.Fatalf("committed row count = %d after staged delete, want 2", base.RowCount())
	}
}

func TestWorkspaceView_DeleteAllThenInsert(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	if _, undo, err := view.DeleteAll(); err != nil {
		t.Fatalf("staged delete-all: %v", err)
	} else if len(undo) != 0 {
		t.Fatalf("staged delete-all produced undo entries: %v", undo)
	}

	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan after delete-all: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("merged scan = %v, want empty", rows)
	}

	// Rows inserted after the delete-all are visible.
	ids, _, _, err := view.InsertRows([][]any{{int64(9), "z@x"}}, nil)
	if err != nil {
		t.Fatalf("post-delete-all insert: %v", err)
	}
	rows, err = collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	if len(rows) != 1 || rows[0].RowID != ids[0] {
		t.Fatalf("merged scan = %v, want only the post-delete-all insert", rows)
	}
	if got := view.RowCount(); got != 1 {
		t.Fatalf("merged RowCount = %d, want 1", got)
	}
}

func TestWorkspaceView_TentativeIdentity(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	ids, _, _, err := view.InsertRows([][]any{{int64(5), "e@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	tentative := ids[0]

	// Update the staged row through its tentative identity.
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: tentative, ColIdx: 1, NewVal: "e2@x"}},
		nil,
	); err != nil {
		t.Fatalf("staged update of staged row: %v", err)
	}
	row, err := view.RowAt(tentative)
	if err != nil {
		t.Fatalf("RowAt after staged update: %v", err)
	}
	if row[1] != "e2@x" {
		t.Fatalf("staged row after update = %v, want e2@x", row)
	}

	// Delete the staged row through its tentative identity.
	if _, _, err := view.DeleteRows([]page.RowID{tentative}, nil); err != nil {
		t.Fatalf("staged delete of staged row: %v", err)
	}
	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("merged scan has %d rows, want 2 after deleting the staged row", len(rows))
	}
	if _, err := view.RowAt(tentative); !errors.Is(err, page.ErrSlotDeleted) {
		t.Fatalf("deleted staged row RowAt = %v, want ErrSlotDeleted", err)
	}
}

func TestWorkspaceView_UniquenessAcrossCommittedAndStaged(t *testing.T) {
	t.Run("duplicate of committed key rejected", func(t *testing.T) {
		_, _, view := newWorkspaceFixture(t)
		_, _, _, err := view.InsertRows([][]any{{int64(3), "a@x"}}, nil)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("err = %v, want ErrConstraintViolation", err)
		}
	})

	t.Run("duplicate of staged key rejected", func(t *testing.T) {
		_, _, view := newWorkspaceFixture(t)
		if _, _, _, err := view.InsertRows([][]any{{int64(3), "new@x"}}, nil); err != nil {
			t.Fatalf("first staged insert: %v", err)
		}
		_, _, _, err := view.InsertRows([][]any{{int64(4), "new@x"}}, nil)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("err = %v, want ErrConstraintViolation", err)
		}
	})

	t.Run("key freed by staged delete is reusable", func(t *testing.T) {
		base, _, view := newWorkspaceFixture(t)
		baseRows, err := ScanAll(base)
		if err != nil {
			t.Fatalf("base scan: %v", err)
		}
		var freed page.RowID
		for _, r := range baseRows {
			if r.Values[1] == "a@x" {
				freed = r.RowID
			}
		}
		if _, _, err := view.DeleteRows([]page.RowID{freed}, nil); err != nil {
			t.Fatalf("staged delete: %v", err)
		}
		if _, _, _, err := view.InsertRows([][]any{{int64(7), "a@x"}}, nil); err != nil {
			t.Fatalf("reinsert of freed key: %v", err)
		}
	})

	t.Run("key freed by staged update is reusable", func(t *testing.T) {
		base, _, view := newWorkspaceFixture(t)
		baseRows, err := ScanAll(base)
		if err != nil {
			t.Fatalf("base scan: %v", err)
		}
		var mover page.RowID
		for _, r := range baseRows {
			if r.Values[1] == "a@x" {
				mover = r.RowID
			}
		}
		// Move a@x out of the way, then insert into the freed key.
		if _, _, err := view.UpdateRows(
			[]CellUpdate{{RowID: mover, ColIdx: 1, NewVal: "moved@x"}},
			nil,
		); err != nil {
			t.Fatalf("staged update: %v", err)
		}
		if _, _, _, err := view.InsertRows([][]any{{int64(7), "a@x"}}, nil); err != nil {
			t.Fatalf("insert into key freed by staged update: %v", err)
		}
	})

	t.Run("update onto another row's key rejected", func(t *testing.T) {
		base, _, view := newWorkspaceFixture(t)
		baseRows, err := ScanAll(base)
		if err != nil {
			t.Fatalf("base scan: %v", err)
		}
		if _, _, err := view.UpdateRows(
			[]CellUpdate{{RowID: baseRows[0].RowID, ColIdx: 1, NewVal: "b@x"}},
			nil,
		); !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("err = %v, want ErrConstraintViolation", err)
		}
	})

	t.Run("update keeping own key accepted", func(t *testing.T) {
		base, _, view := newWorkspaceFixture(t)
		baseRows, err := ScanAll(base)
		if err != nil {
			t.Fatalf("base scan: %v", err)
		}
		if _, _, err := view.UpdateRows(
			[]CellUpdate{{RowID: baseRows[0].RowID, ColIdx: 0, NewVal: int64(11)}},
			nil,
		); err != nil {
			t.Fatalf("update keeping own key: %v", err)
		}
	})

	t.Run("update of staged row onto another staged key rejected", func(t *testing.T) {
		_, _, view := newWorkspaceFixture(t)
		ids, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil)
		if err != nil {
			t.Fatalf("staged insert: %v", err)
		}
		if _, _, _, err := view.InsertRows([][]any{{int64(4), "d@x"}}, nil); err != nil {
			t.Fatalf("second staged insert: %v", err)
		}
		_, _, err = view.UpdateRows(
			[]CellUpdate{{RowID: ids[0], ColIdx: 1, NewVal: "d@x"}},
			nil,
		)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("err = %v, want ErrConstraintViolation", err)
		}
	})
}

func TestWorkspaceView_NonUniqueIndexAllowsDuplicates(t *testing.T) {
	base, ws := func() (*Table, *Workspace) {
		tbl := NewTableWithMeta(
			[]string{"id", "tag"},
			[]ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
				{Name: "tag", TypeID: encoding.TypeVarchar},
			},
		)
		tbl.SetRootPageID(10)
		tbl.SetPool(newTestPool(t))
		next := uint32(11)
		tbl.SetHeapAllocator(func() (uint32, error) { id := next; next++; return id, nil })
		tbl.RegisterIndex(IndexMeta{Name: "idx_tag", Columns: []string{"tag"}, IsUnique: false},
			index.NewTree(1, func() (uint32, error) { return 2, nil }))
		return tbl, NewWorkspace(nil)
	}()
	if _, _, _, err := base.InsertRows([][]any{{int64(1), "x"}}, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	view := ws.ViewFor("t", base)
	if _, _, _, err := view.InsertRows([][]any{{int64(2), "x"}}, nil); err != nil {
		t.Fatalf("duplicate tag on non-unique index: %v", err)
	}
}

func TestWorkspace_ApplyReplaysInConstraintSafeOrder(t *testing.T) {
	base, ws, view := newWorkspaceFixture(t)

	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	var freed page.RowID
	for _, r := range baseRows {
		if r.Values[1] == "a@x" {
			freed = r.RowID
		}
	}

	// Stage, in order: update the b@x row, delete the a@x row (freeing its
	// unique key), then insert a new row reusing that key. Apply must run
	// deletes before inserts or the reinsert would collide.
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: baseRows[1].RowID, ColIdx: 0, NewVal: int64(10)}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{freed}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	stagedIDs, _, _, err := view.InsertRows([][]any{{int64(7), "a@x"}}, nil)
	if err != nil {
		t.Fatalf("staged reinsert: %v", err)
	}

	applied, err := ws.Apply()
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(applied) != 1 || applied[0].Name != "t" {
		t.Fatalf("applied = %+v, want one entry for t", applied)
	}
	if len(applied[0].Touched) == 0 {
		t.Fatal("apply reported no touched pages")
	}
	if len(applied[0].Undo) == 0 {
		t.Fatal("apply reported no undo entries")
	}

	// The committed table now holds the merged state with physical RowIDs.
	rows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("post-apply scan: %v", err)
	}
	// The b@x row's id was updated to 10; the a@x row was deleted and
	// reinserted with id 7. Two committed rows survive the apply.
	found := map[string]int64{}
	for _, r := range rows {
		found[r.Values[1].(string)] = r.Values[0].(int64)
	}
	if found["b@x"] != 10 || found["a@x"] != 7 {
		t.Fatalf("post-apply state = %v, want b@x=10 and a@x=7", found)
	}
	if len(rows) != 2 {
		t.Fatalf("post-apply row count = %d, want 2", len(rows))
	}

	// The workspace is consumed by a successful apply.
	if !ws.Empty() {
		t.Fatal("workspace not empty after apply")
	}
	_ = stagedIDs
}

func TestWorkspace_ApplyFailureReportsAppliedTables(t *testing.T) {
	baseA := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}})
	baseA.SetRootPageID(10)
	baseA.SetPool(newTestPool(t))
	nextA := uint32(11)
	baseA.SetHeapAllocator(func() (uint32, error) { id := nextA; nextA++; return id, nil })

	baseB := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}})
	baseB.SetRootPageID(20)
	baseB.SetPool(newTestPool(t))
	nextB := uint32(21)
	baseB.SetHeapAllocator(func() (uint32, error) { id := nextB; nextB++; return id, nil })

	ws := NewWorkspace(nil)
	viewA := ws.ViewFor("a", baseA)
	viewB := ws.ViewFor("b", baseB)

	if _, _, _, err := viewA.InsertRows([][]any{{int64(1)}}, nil); err != nil {
		t.Fatalf("stage insert into a: %v", err)
	}
	// Stage an update on b, then remove the target row behind the workspace's
	// back so the apply fails mid-replay.
	baseRows, err := ScanAll(baseB)
	if err != nil {
		t.Fatalf("seed b: %v", err)
	}
	_ = baseRows
	if _, _, _, err := baseB.InsertRows([][]any{{int64(1)}}, nil); err != nil {
		t.Fatalf("seed b: %v", err)
	}
	bRows, err := ScanAll(baseB)
	if err != nil {
		t.Fatalf("scan b: %v", err)
	}
	if _, _, err := viewB.UpdateRows(
		[]CellUpdate{{RowID: bRows[0].RowID, ColIdx: 0, NewVal: int64(2)}},
		nil,
	); err != nil {
		t.Fatalf("stage update on b: %v", err)
	}
	if _, _, err := baseB.DeleteRows([]page.RowID{bRows[0].RowID}, nil); err != nil {
		t.Fatalf("external delete on b: %v", err)
	}

	applied, err := ws.Apply()
	if err == nil {
		t.Fatal("expected apply failure for the removed target row")
	}
	// Table a applied cleanly; table b failed before mutating anything, so its
	// entry carries no undo entries.
	if len(applied) != 2 || applied[0].Name != "a" || applied[1].Name != "b" {
		t.Fatalf("applied = %+v, want [a b] in registration order", applied)
	}
	if len(applied[0].Undo) == 0 {
		t.Fatal("table a reported no undo entries")
	}
	if len(applied[1].Undo) != 0 || len(applied[1].Touched) != 0 {
		t.Fatalf("failed table b reported work: %+v", applied[1])
	}

	// Reverting the applied table through its committed view restores the
	// committed state.
	if err := applied[0].View.UndoRows(applied[0].Undo); err != nil {
		t.Fatalf("revert a: %v", err)
	}
	if baseA.RowCount() != 0 {
		t.Fatalf("table a row count = %d after revert, want 0", baseA.RowCount())
	}
}

func TestWorkspace_ResetDiscardsStagedState(t *testing.T) {
	base, ws, view := newWorkspaceFixture(t)

	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	ws.Reset()

	if !ws.Empty() {
		t.Fatal("workspace not empty after reset")
	}
	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("scan after reset: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("scan after reset has %d rows, want the 2 committed rows", len(rows))
	}
	if base.RowCount() != 2 {
		t.Fatalf("committed rows = %d after reset, want 2", base.RowCount())
	}
}

func TestWorkspace_StagedRowLimit(t *testing.T) {
	base, _ := newIndexedTable(t)
	ws := NewWorkspaceWithLimit(nil, 2)
	view := ws.ViewFor("t", base)

	for i := 1; i <= 2; i++ {
		email := string(rune('a'+i-1)) + "@x"
		if _, _, _, err := view.InsertRows([][]any{{int64(i), email}}, nil); err != nil {
			t.Fatalf("staged insert %d: %v", i, err)
		}
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); !errors.Is(err, ErrWorkspaceFull) {
		t.Fatalf("err = %v, want ErrWorkspaceFull", err)
	}

	// Deleting a staged row frees budget.
	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{rows[1].RowID}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert after freeing budget: %v", err)
	}
}

// assertMergedRows drains a view and checks its rows by the (id, email) pair
// the workspace fixture uses.
func assertMergedRows(t *testing.T, v View, want map[string]int64) {
	t.Helper()
	rows, err := collectViewRows(t, v)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d (%v)", len(rows), len(want), want)
	}
	for _, r := range rows {
		email, _ := r.Values[1].(string)
		id, _ := r.Values[0].(int64)
		if want[email] != id {
			t.Fatalf("row %q id = %d, want %d", email, id, want[email])
		}
	}
}

// TestWorkspace_SavepointRollback covers the undo-log savepoint: RollbackTo
// reverses every staging operation made since the savepoint — inserts, patches
// on committed rows, in-place updates of staged rows, deletes of both — while
// keeping earlier work.
func TestWorkspace_SavepointRollback(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)

	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	sp := ws.Savepoint()

	if _, _, _, err := view.InsertRows([][]any{{int64(4), "d@x"}}, nil); err != nil {
		t.Fatalf("staged insert after savepoint: %v", err)
	}
	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var id1, id4 page.RowID
	for _, r := range rows {
		switch r.Values[1] {
		case "a@x":
			id1 = r.RowID
		case "d@x":
			id4 = r.RowID
		}
	}
	// Patch a committed row and update a staged row in one call.
	if _, _, err := view.UpdateRows([]CellUpdate{
		{RowID: id1, ColIdx: 0, NewVal: int64(100)},
		{RowID: id4, ColIdx: 0, NewVal: int64(400)},
	}, nil); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	// Delete the patched committed row and the updated staged row.
	if _, _, err := view.DeleteRows([]page.RowID{id1, id4}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}

	ws.RollbackTo(sp)

	assertMergedRows(t, view, map[string]int64{"a@x": 1, "b@x": 2, "c@x": 3})
}

// TestWorkspace_SavepointRollbackDeleteAll covers undoing a delete-all: the
// committed rows and the staged state before it must be restored.
func TestWorkspace_SavepointRollbackDeleteAll(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)

	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	sp := ws.Savepoint()

	if _, _, err := view.DeleteAll(); err != nil {
		t.Fatalf("delete all: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(5), "e@x"}}, nil); err != nil {
		t.Fatalf("staged insert after delete-all: %v", err)
	}

	ws.RollbackTo(sp)

	assertMergedRows(t, view, map[string]int64{"a@x": 1, "b@x": 2, "c@x": 3})
}

// TestWorkspace_SavepointNested covers nested savepoints: rolling back to an
// inner savepoint keeps the outer one's work, and the outer savepoint stays
// usable afterwards.
func TestWorkspace_SavepointNested(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)

	sp1 := ws.Savepoint()
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	sp2 := ws.Savepoint()
	if _, _, _, err := view.InsertRows([][]any{{int64(4), "d@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	ws.RollbackTo(sp2)
	assertMergedRows(t, view, map[string]int64{"a@x": 1, "b@x": 2, "c@x": 3})

	ws.RollbackTo(sp1)
	assertMergedRows(t, view, map[string]int64{"a@x": 1, "b@x": 2})
}

// TestWorkspace_SavepointRollbackTableRegistration covers undoing a table
// registration: a table first seen after the savepoint is dropped from the
// workspace and its apply order.
func TestWorkspace_SavepointRollbackTableRegistration(t *testing.T) {
	base, ws, _ := newWorkspaceFixture(t)

	sp := ws.Savepoint()
	view2 := ws.ViewFor("t2", base)
	if _, _, _, err := view2.InsertRows([][]any{{int64(9), "z@x"}}, nil); err != nil {
		t.Fatalf("staged insert into t2: %v", err)
	}

	ws.RollbackTo(sp)

	if len(ws.tables) != 1 {
		t.Fatalf("tables after rollback = %d, want 1", len(ws.tables))
	}
	if len(ws.order) != 1 {
		t.Fatalf("order after rollback = %d, want 1", len(ws.order))
	}
	if _, ok := ws.tables["t2"]; ok {
		t.Fatal("t2 still registered after rollback")
	}
}

// The default staged-row limit is sized so a bulk sync of a large catalog fits
// in one transaction. It is a memory bound (staged rows live in the Go heap, no
// spill), so it is pinned here to make a change deliberate.
func TestDefaultStagedRowLimit(t *testing.T) {
	if DefaultStagedRowLimit != 10_000_000 {
		t.Fatalf("DefaultStagedRowLimit = %d, want 10_000_000", DefaultStagedRowLimit)
	}
	if ws := NewWorkspace(nil); ws.limit != DefaultStagedRowLimit {
		t.Fatalf("NewWorkspace limit = %d, want %d", ws.limit, DefaultStagedRowLimit)
	}
}

func TestWorkspace_Empty(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)
	if !ws.Empty() {
		t.Fatal("fresh workspace is not empty")
	}
	// A read-only pass through the view must not stage anything.
	if _, err := collectViewRows(t, view); err != nil {
		t.Fatalf("read-only scan: %v", err)
	}
	if !ws.Empty() {
		t.Fatal("read-only scan staged state")
	}
}

// TestWorkspaceView_DelegatesMetadataAndDurability pins the pass-through
// surface: schema, column metadata, index metadata, the committed index tree,
// indexed-value resolution, and the durability methods all read committed
// state; UndoRows is a no-op because staging produces no undo entries.
func TestWorkspaceView_DelegatesMetadataAndDurability(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)

	if got, want := view.Schema(), base.Schema(); !slices.Equal(got, want) {
		t.Fatalf("Schema = %v, want %v", got, want)
	}
	if got, want := view.ColumnMeta(), base.ColumnMeta(); len(got) != len(want) {
		t.Fatalf("ColumnMeta length = %d, want %d", len(got), len(want))
	}
	if got, want := view.Indexes(), base.Indexes(); len(got) != len(want) {
		t.Fatalf("Indexes length = %d, want %d", len(got), len(want))
	}
	if view.IndexTree("idx_email") == nil {
		t.Fatal("IndexTree lost the committed tree")
	}
	if view.IndexTree("missing") != nil {
		t.Fatal("IndexTree invented a tree")
	}
	val, meta, err := view.ResolveIndexedValue([]any{int64(1), "a@x"}, "email", nil)
	if err != nil || val != "a@x" || meta.TypeID != encoding.TypeVarchar {
		t.Fatalf("ResolveIndexedValue = %v, %v, %v", val, meta, err)
	}
	if err := view.UndoRows(nil); err != nil {
		t.Fatalf("UndoRows on a workspace view must be a no-op: %v", err)
	}
	img, err := view.PageImage(base.HeapPageIDs()[0])
	if err != nil || len(img) == 0 {
		t.Fatalf("PageImage = %d bytes, %v", len(img), err)
	}
	if err := view.SetPageLSN(base.HeapPageIDs()[0], 7); err != nil {
		t.Fatalf("SetPageLSN: %v", err)
	}
}

// TestStagedProvider_Surface pins the provider wrapper: GetTable returns the
// workspace-aware view (mutations stage), GetPhysical returns the concrete
// committed table, and a missing table keeps the inner provider's error.
func TestStagedProvider_Surface(t *testing.T) {
	base, _ := newIndexedTable(t)
	provider := &mapProvider{tables: map[string]*Table{"t": base}}
	ws := NewWorkspaceWithLimit(nil, 0) // clamps to the minimum limit of 1
	staged := StagedProvider(provider, ws)

	view, err := staged.GetTable("t")
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	if _, ok := view.(*workspaceView); !ok {
		t.Fatalf("GetTable returned %T, want a workspace view", view)
	}
	phys, err := staged.GetPhysical("t")
	if err != nil || phys != base {
		t.Fatalf("GetPhysical = %v, %v; want the concrete table", phys, err)
	}
	if _, err := staged.GetTable("missing"); err == nil {
		t.Fatal("GetTable accepted a missing table")
	}

	// The clamped limit still stages one row.
	if _, _, _, err := view.InsertRows([][]any{{int64(1), "a@x"}}, nil); err != nil {
		t.Fatalf("staged insert under clamped limit: %v", err)
	}
}

type mapProvider struct {
	tables map[string]*Table
}

func (p *mapProvider) GetTable(name string) (View, error) {
	t, ok := p.tables[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return t, nil
}

func (p *mapProvider) GetPhysical(name string) (*Table, error) {
	t, ok := p.tables[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return t, nil
}

// TestWorkspaceView_ScanOrderIsDeterministic pins the merged scan order:
// committed rows in physical order, then staged inserts in stage order.
func TestWorkspaceView_ScanOrderIsDeterministic(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	ids, _, _, err := view.InsertRows([][]any{
		{int64(3), "c@x"},
		{int64(4), "d@x"},
	}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	rows, err := collectViewRows(t, view)
	if err != nil {
		t.Fatalf("merged scan: %v", err)
	}
	gotIDs := []page.RowID{rows[0].RowID, rows[1].RowID, rows[2].RowID, rows[3].RowID}
	wantIDs := []page.RowID{rows[0].RowID, rows[1].RowID, ids[0], ids[1]}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("scan order = %v, want committed rows then staged order %v", gotIDs, wantIDs)
	}
}

func TestWorkspace_SavepointRollbackStagedUpdateRebuildsOverlay(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)

	ids, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	sp := ws.Savepoint()
	if _, _, err := view.UpdateRows([]CellUpdate{{RowID: ids[0], ColIdx: 1, NewVal: "updated@x"}}, nil); err != nil {
		t.Fatalf("staged update: %v", err)
	}

	ov := view.(IndexOverlay)
	keyOrig, _, _ := index.EncodeIndexKey(ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(), "c@x")
	keyUpd, _, _ := index.EncodeIndexKey(ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(), "updated@x")

	// Populate the cached overlay with the post-update key before rolling back.
	gotUpd, err := ov.StagedIndexCandidates("idx_email", keyUpd, keyUpd, true, true)
	if err != nil || !slices.Equal(gotUpd, ids) {
		t.Fatalf("pre-rollback overlay lookup(updated@x) = %v, %v; want %v", gotUpd, err, ids)
	}

	ws.RollbackTo(sp)

	gotOrig, err := ov.StagedIndexCandidates("idx_email", keyOrig, keyOrig, true, true)
	if err != nil || !slices.Equal(gotOrig, ids) {
		t.Fatalf("post-rollback overlay lookup(c@x) = %v, %v; want %v", gotOrig, err, ids)
	}
	gotStale, err := ov.StagedIndexCandidates("idx_email", keyUpd, keyUpd, true, true)
	if err != nil || len(gotStale) != 0 {
		t.Fatalf("post-rollback stale lookup(updated@x) = %v, %v; want empty", gotStale, err)
	}
}

func TestWorkspace_NonUniqueUpdateKeepsCommittedUniqueCheckAndRowExists(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)
	rows, err := collectViewRows(t, base)
	if err != nil {
		t.Fatalf("collectViewRows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("base rows = %d, want 2", len(rows))
	}
	id0 := rows[0].RowID

	if err := base.RowExists(id0); err != nil {
		t.Fatalf("RowExists(live): %v", err)
	}
	if err := base.RowExists(page.NewRowID(999, 1)); err == nil {
		t.Fatal("RowExists(missing page) expected error")
	}

	// Update non-unique column 0 (id) on committed row 0.
	if _, _, err := view.UpdateRows([]CellUpdate{{RowID: id0, ColIdx: 0, NewVal: int64(99)}}, nil); err != nil {
		t.Fatalf("UpdateRows(non-unique): %v", err)
	}

	// Committed unique key "a@x" on row 0 must still block duplicate staged insert.
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "a@x"}}, nil); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("duplicate insert after non-unique update err = %v, want ErrConstraintViolation", err)
	}

	// Verify RowExists rejects deleted slots.
	if _, _, err := base.DeleteRows([]page.RowID{id0}, nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if err := base.RowExists(id0); !errors.Is(err, page.ErrSlotDeleted) {
		t.Fatalf("RowExists(deleted) = %v, want ErrSlotDeleted", err)
	}
}

func TestWorkspaceView_ScanProjectedFiltered(t *testing.T) {
	base, _, view := newWorkspaceFixture(t)
	if _, _, _, err := base.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("seed InsertRows: %v", err)
	}
	allRows, err := ScanAll(base)
	if err != nil || len(allRows) != 3 {
		t.Fatalf("ScanAll: rows=%d err=%v", len(allRows), err)
	}

	filter := &encoding.RawFilterSpec{
		ColIdx: 1,
		Op:     encoding.RawOpEqString,
		StrVal: "b@x",
	}
	project := []bool{true, true}

	collectEmails := func(it RowIterator) []string {
		t.Helper()
		defer func() { _ = it.Close() }()
		var out []string
		for {
			r, err := it.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("iter.Next: %v", err)
			}
			out = append(out, r.Values[1].(string))
		}
		return out
	}

	// 1. Clean workspace delegates raw filter directly to base.
	rfv, ok := view.(RawFilterableView)
	if !ok {
		t.Fatal("expected workspaceView to implement RawFilterableView")
	}
	iter, err := rfv.ScanProjectedFiltered(project, filter)
	if err != nil {
		t.Fatalf("ScanProjectedFiltered(clean): %v", err)
	}
	if got := collectEmails(iter); !slices.Equal(got, []string{"b@x"}) {
		t.Fatalf("clean filtered = %v, want [b@x]", got)
	}

	// 2. Staged inserts and deletes with no patches: committed matching + staged inserts.
	if _, _, _, err := view.InsertRows([][]any{{int64(4), "d@x"}}, nil); err != nil {
		t.Fatalf("staged InsertRows: %v", err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{allRows[1].RowID}, nil); err != nil {
		t.Fatalf("staged DeleteRows: %v", err)
	}
	iter2, err := rfv.ScanProjectedFiltered(project, filter)
	if err != nil {
		t.Fatalf("ScanProjectedFiltered(staged): %v", err)
	}
	if got := collectEmails(iter2); !slices.Equal(got, []string{"d@x"}) {
		t.Fatalf("staged filtered = %v, want [d@x]", got)
	}

	// 3. Patched committed row whose base value did NOT match filter ("a@x")
	// is updated to "b@x": must still be yielded by ScanProjectedFiltered.
	if _, _, err := view.UpdateRows(
		[]CellUpdate{{RowID: allRows[0].RowID, ColIdx: 1, NewVal: "b@x"}}, nil,
	); err != nil {
		t.Fatalf("staged UpdateRows: %v", err)
	}
	iter3, err := rfv.ScanProjectedFiltered(project, filter)
	if err != nil {
		t.Fatalf("ScanProjectedFiltered(patched): %v", err)
	}
	if got := collectEmails(iter3); !slices.Equal(got, []string{"b@x", "c@x", "d@x"}) {
		t.Fatalf("patched filtered = %v, want [b@x c@x d@x]", got)
	}
}
