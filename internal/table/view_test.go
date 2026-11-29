package table

import (
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the single data path seam:
//
// - *Table satisfies View, the interface through which every logical read and
//   every logical write of row data flows. Query engines and statement
//   executors hold a View, never a concrete table, so the compiler enforces
//   the path.
// - View mutation methods take the table write lock internally: callers never
//   acquire table locks, and concurrent reads and writes through the View are
//   race-free.
// - DeleteAll through the View reports every heap page it touched, so the
//   caller can frame pages for WAL replay without reading table structure.
// - Index structure mutation (RegisterIndex/DropIndex) is atomic under the
//   table lock; DropIndex returns the dropped tree's page IDs.
// - RestoreChain rebuilds a heap chain from the pages resident in the pool and
//   installs it on the table, so startup recovery never wraps slotted pages
//   outside this package.

// The seam contract: the concrete table is usable as a View.
var _ View = (*Table)(nil)

func newSealedHeapTable(t *testing.T, rootID uint32) *Table {
	t.Helper()
	return newSealedHeapTableWithPool(t, rootID, newTestPool(t))
}

func newSealedHeapTableWithPool(t *testing.T, rootID uint32, pool *buffer.Pool) *Table {
	t.Helper()
	tbl := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}})
	tbl.SetRootPageID(rootID)
	tbl.SetPool(pool)
	next := rootID + 1
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	return tbl
}

func TestView_InsertScanRoundTripWithoutExternalLocks(t *testing.T) {
	tbl := newSealedHeapTable(t, 2)
	var v View = tbl

	rowIDs, touched, undo, err := v.InsertRows([][]any{{int64(1)}, {int64(2)}, {int64(3)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if len(rowIDs) != 3 || len(touched) == 0 || len(undo) != 3 {
		t.Fatalf(
			"insert results: rowIDs=%d touched=%d undo=%d, want 3/nonzero/3",
			len(rowIDs),
			len(touched),
			len(undo),
		)
	}
	for i, u := range undo {
		if u.RowID != rowIDs[i] || !u.Inserted || u.Payload != nil {
			t.Fatalf("undo[%d] = %+v, want {RowID: rowIDs[i], Inserted: true, Payload: nil}", i, u)
		}
	}
	if got := v.RowCount(); got != 3 {
		t.Fatalf("RowCount = %d, want 3", got)
	}

	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	for i, row := range rows {
		if row.Values[0] != int64(i+1) {
			t.Fatalf("row %d value = %v, want %d", i, row.Values[0], i+1)
		}
	}

	row, err := v.RowAt(rowIDs[1])
	if err != nil {
		t.Fatalf("RowAt: %v", err)
	}
	if row[0] != int64(2) {
		t.Fatalf("RowAt value = %v, want 2", row[0])
	}
}

func TestView_ConcurrentReadsAndWritesAreRaceFree(t *testing.T) {
	tbl := newSealedHeapTable(t, 2)
	var v View = tbl

	if _, _, _, err := v.InsertRows([][]any{{int64(0)}}, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	const writers = 4
	const perWriter = 25
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			for i := range perWriter {
				val := int64(w*perWriter + i + 1)
				if _, _, _, err := v.InsertRows([][]any{{val}}, nil); err != nil {
					t.Errorf("insert %d: %v", val, err)
					return
				}
			}
		}(w)
		go func() {
			defer wg.Done()
			for range perWriter * 2 {
				iter, err := v.Scan()
				if err != nil {
					t.Errorf("scan: %v", err)
					return
				}
				for {
					if _, err := iter.Next(); err != nil {
						break
					}
				}
				_ = iter.Close()
				_ = v.RowCount()
			}
		}()
	}
	wg.Wait()

	if got := v.RowCount(); got != 1+writers*perWriter {
		t.Fatalf("RowCount = %d, want %d", got, 1+writers*perWriter)
	}
}

func TestView_UpdateDeleteUndoWithoutExternalLocks(t *testing.T) {
	tbl := newSealedHeapTable(t, 2)
	var v View = tbl

	rowIDs, _, _, err := v.InsertRows([][]any{{int64(1)}, {int64(2)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	touched, undo, err := v.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 0, NewVal: int64(99)}},
		nil,
	)
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if len(touched) == 0 || len(undo) != 1 {
		t.Fatalf("update results: touched=%d undo=%d", len(touched), len(undo))
	}
	row, err := v.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt after update: %v", err)
	}
	if row[0] != int64(99) {
		t.Fatalf("updated value = %v, want 99", row[0])
	}

	touched, undo, err = v.DeleteRows(rowIDs[1:], nil)
	if err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if len(touched) == 0 || len(undo) != 1 {
		t.Fatalf("delete results: touched=%d undo=%d", len(touched), len(undo))
	}
	if got := v.RowCount(); got != 1 {
		t.Fatalf("RowCount after delete = %d, want 1", got)
	}

	if err := v.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	if got := v.RowCount(); got != 2 {
		t.Fatalf("RowCount after undo = %d, want 2", got)
	}
}

func TestView_DeleteAllReportsTouchedPages(t *testing.T) {
	pool := newTestPool(t)
	tbl := newSealedHeapTableWithPool(t, 2, pool)
	var v View = tbl

	rows := make([][]any, 0, 1200)
	for i := range 1200 {
		rows = append(rows, []any{int64(i)})
	}
	if _, _, _, err := v.InsertRows(rows, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	heapPages := len(tbl.HeapPageIDs())
	if heapPages < 2 {
		t.Fatalf("expected the heap to span multiple pages, got %d", heapPages)
	}

	touched, undo, err := v.DeleteAll()
	if err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if len(touched) != heapPages {
		t.Fatalf("touched pages = %d, want %d (the whole chain)", len(touched), heapPages)
	}
	if len(undo) != 1200 {
		t.Fatalf("undo entries = %d, want 1200", len(undo))
	}
	if got := v.RowCount(); got != 0 {
		t.Fatalf("RowCount after DeleteAll = %d, want 0", got)
	}
}

func TestView_RegisterAndDropIndex(t *testing.T) {
	tbl := newSealedHeapTable(t, 2)
	var v View = tbl

	tree := index.NewTree(0, nil)
	tbl.RegisterIndex(IndexMeta{Name: "idx_id", Columns: []string{"id"}, IsUnique: true}, tree)

	if got := tbl.IndexTree("idx_id"); got != tree {
		t.Fatalf("IndexTree(idx_id) = %v, want the registered tree", got)
	}
	idxs := v.Indexes()
	if len(idxs) != 1 || idxs[0].Name != "idx_id" || !idxs[0].IsUnique {
		t.Fatalf("Indexes() = %+v, want one unique idx_id entry", idxs)
	}

	wantPages := tree.PageIDs()
	dropped, ok := tbl.DropIndex("idx_id")
	if !ok {
		t.Fatal("DropIndex(idx_id) reported not found")
	}
	if len(dropped) != len(wantPages) {
		t.Fatalf("dropped pages = %v, want %v", dropped, wantPages)
	}
	if got := v.IndexTree("idx_id"); got != nil {
		t.Fatalf("IndexTree(idx_id) after drop = %v, want nil", got)
	}
	if got := v.Indexes(); len(got) != 0 {
		t.Fatalf("Indexes() after drop = %+v, want empty", got)
	}
	if _, ok := tbl.DropIndex("idx_id"); ok {
		t.Fatal("DropIndex of an unknown index reported success")
	}
}

func TestRestoreChain_RebuildsHeapChainFromPool(t *testing.T) {
	pool := newTestPool(t)
	src := newSealedHeapTableWithPool(t, 2, pool)
	var v View = src

	rows := make([][]any, 0, 1200)
	for i := range 1200 {
		rows = append(rows, []any{int64(i)})
	}
	if _, _, _, err := v.InsertRows(rows, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	wantChain := src.HeapPageIDs()
	if len(wantChain) < 2 {
		t.Fatalf("expected a multi-page chain, got %d pages", len(wantChain))
	}

	// A fresh table over the same pool restores its chain from the root page,
	// exactly as startup recovery does, without touching slotted pages itself.
	dst := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}})
	dst.SetPool(pool)
	if _, _, err := dst.RestoreChain(src.RootPageID()); err != nil {
		t.Fatalf("RestoreChain: %v", err)
	}

	gotChain := dst.HeapPageIDs()
	if len(gotChain) != len(wantChain) {
		t.Fatalf("restored chain length = %d, want %d", len(gotChain), len(wantChain))
	}
	for i, id := range wantChain {
		if gotChain[i] != id {
			t.Fatalf("restored chain[%d] = %d, want %d", i, gotChain[i], id)
		}
	}

	srcRows, err := ScanAll(src)
	if err != nil {
		t.Fatalf("scan src: %v", err)
	}
	dstRows, err := ScanAll(dst)
	if err != nil {
		t.Fatalf("scan dst: %v", err)
	}
	if len(srcRows) != len(dstRows) {
		t.Fatalf("restored row count = %d, want %d", len(dstRows), len(srcRows))
	}
	for i := range srcRows {
		if srcRows[i].RowID != dstRows[i].RowID {
			t.Fatalf("row %d RowID = %d, want %d", i, dstRows[i].RowID, srcRows[i].RowID)
		}
		if srcRows[i].Values[0] != dstRows[i].Values[0] {
			t.Fatalf("row %d value = %v, want %v", i, dstRows[i].Values[0], srcRows[i].Values[0])
		}
	}
}

func TestHeap_DeleteAllClearsAndReusesPages(t *testing.T) {
	pool := newTestPool(t)
	tbl := newSealedHeapTableWithPool(t, 2, pool)
	var v View = tbl

	rows := make([][]any, 1200)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	if _, _, _, err := v.InsertRows(rows, nil); err != nil {
		t.Fatalf("initial InsertRows: %v", err)
	}
	initialPages := tbl.HeapPageCount()
	if initialPages < 2 {
		t.Fatalf("expected multi-page heap, got %d pages", initialPages)
	}

	for cycle := range 3 {
		if _, _, err := v.DeleteAll(); err != nil {
			t.Fatalf("DeleteAll cycle %d: %v", cycle, err)
		}
		// Cleared pages have SlotCount == 0 before reuse.
		for _, pid := range tbl.HeapPageIDs() {
			img, err := tbl.PageImage(pid)
			if err != nil {
				t.Fatalf("PageImage(%d): %v", pid, err)
			}
			sp, err := page.WrapSlottedPage(img)
			if err != nil {
				t.Fatalf("WrapSlottedPage(%d): %v", pid, err)
			}
			if sp.SlotCount() != 0 {
				t.Fatalf("cycle %d page %d SlotCount = %d, want 0", cycle, pid, sp.SlotCount())
			}
		}
		if _, _, _, err := v.InsertRows(rows, nil); err != nil {
			t.Fatalf("reinsert cycle %d: %v", cycle, err)
		}
		if got := tbl.HeapPageCount(); got != initialPages {
			t.Fatalf("cycle %d HeapPageCount = %d, want %d (reused)", cycle, got, initialPages)
		}
	}
}

func TestHeap_DeleteAllUndoRestoresExactRows(t *testing.T) {
	pool := newTestPool(t)
	tbl := newSealedHeapTableWithPool(t, 2, pool)
	var v View = tbl

	rows := make([][]any, 1200)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	insertedIDs, _, _, err := v.InsertRows(rows, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	_, undo, err := v.DeleteAll()
	if err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if err := v.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	if got := v.RowCount(); got != 1200 {
		t.Fatalf("RowCount after undo = %d, want 1200", got)
	}
	restored, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(restored) != len(insertedIDs) {
		t.Fatalf("restored len = %d, want %d", len(restored), len(insertedIDs))
	}
	for i, r := range restored {
		if r.RowID != insertedIDs[i] || r.Values[0] != int64(i) {
			t.Fatalf("row %d = (%d, %v), want (%d, %d)", i, r.RowID, r.Values[0], insertedIDs[i], i)
		}
	}
}

func TestHeap_DeleteRowsEarlyPageReuse(t *testing.T) {
	pool := newTestPool(t)
	tbl := newSealedHeapTableWithPool(t, 2, pool)
	var v View = tbl

	rows := make([][]any, 1200)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	ids, _, _, err := v.InsertRows(rows, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	initialPages := tbl.HeapPageCount()
	firstPage := tbl.HeapPageIDs()[0]

	var firstPageIDs []page.RowID
	for _, id := range ids {
		if id.PageID() == firstPage {
			firstPageIDs = append(firstPageIDs, id)
		}
	}
	if _, _, err := v.DeleteRows(firstPageIDs, nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	replacement := make([][]any, len(firstPageIDs)/2)
	for i := range replacement {
		replacement[i] = []any{int64(9000 + i)}
	}
	newIDs, _, _, err := v.InsertRows(replacement, nil)
	if err != nil {
		t.Fatalf("InsertRows replacement: %v", err)
	}
	if newIDs[0].PageID() != firstPage {
		t.Fatalf("replacement landed on page %d, want freed firstPage %d", newIDs[0].PageID(), firstPage)
	}
	if got := tbl.HeapPageCount(); got != initialPages {
		t.Fatalf("HeapPageCount after early delete+insert = %d, want %d", got, initialPages)
	}
}
