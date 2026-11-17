package table

import (
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract tests for the batch transport seam (Phase 2):
//
//   - A cursor is a BatchRowIterator: NextBatch yields a whole heap page's live
//     rows in one call, and draining a scan in batches yields exactly the rows
//     Next would, in the same order, with the same RowIDs.
//   - The batch is borrowed and its backing arrays are reused across pages, so a
//     scan pays one allocation per page, not one per row. A consumer that
//     retains a row must copy it.
//   - A table with composite columns does not fit the flat batch buffer, so its
//     scan yields one row per batch — still a BatchRowIterator, just not batched.
//   - A virtual table's sliceIterator batches its in-memory rows.

// drainBatchRows collects every row a batch iterator yields, cloning each row so
// the iterator may reuse its batch buffer. It returns the RowIDs and values in
// order and asserts the batch invariants hold on every call.
func drainBatchRows(t *testing.T, iter BatchRowIterator) ([]page.RowID, [][]any) {
	t.Helper()
	var (
		ids  []page.RowID
		rows [][]any
	)
	for {
		b, err := iter.NextBatch()
		if errors.Is(err, io.EOF) {
			return ids, rows
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		if b == nil {
			t.Fatal("NextBatch returned a nil batch without io.EOF")
		}
		if len(b.RowIDs) != len(b.Rows) {
			t.Fatalf("batch RowIDs=%d Rows=%d, want equal", len(b.RowIDs), len(b.Rows))
		}
		for i := range b.Rows {
			ids = append(ids, b.RowIDs[i])
			rows = append(rows, append([]any(nil), b.Rows[i]...))
		}
	}
}

// drainRows collects every row an iterator yields, cloning each row.
func drainRows(t *testing.T, iter RowIterator) ([]page.RowID, [][]any) {
	t.Helper()
	var (
		ids  []page.RowID
		rows [][]any
	)
	for {
		r, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return ids, rows
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		ids = append(ids, r.RowID)
		rows = append(rows, append([]any(nil), r.Values...))
	}
}

// TestCursor_NextBatchMatchesNext pins that draining a multi-page heap scan in
// batches returns exactly the rows Next returns: same order, same RowIDs, same
// values.
func TestCursor_NextBatchMatchesNext(t *testing.T) {
	tbl := newMultiPageTable(t)

	rowIter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	wantIDs, wantVals := drainRows(t, rowIter)
	_ = rowIter.Close()

	batchIter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = batchIter.Close() }()
	bi, ok := batchIter.(BatchRowIterator)
	if !ok {
		t.Fatal("cursor does not implement BatchRowIterator")
	}
	gotIDs, gotVals := drainBatchRows(t, bi)

	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("batch rows = %d, want %d", len(gotIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("row %d: RowID %v, want %v", i, gotIDs[i], wantIDs[i])
		}
		if !reflect.DeepEqual(gotVals[i], wantVals[i]) {
			t.Errorf("row %d: values %v, want %v", i, gotVals[i], wantVals[i])
		}
	}
}

// TestCursor_NextBatchGroupsByPage pins that a batch never spans a page: every
// row in one batch shares a page ID, and a multi-page heap needs more than one
// batch.
func TestCursor_NextBatchGroupsByPage(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi := iter.(BatchRowIterator)

	batches := 0
	for {
		b, err := bi.NextBatch()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		if len(b.Rows) == 0 {
			t.Fatal("empty batch returned without io.EOF")
		}
		batches++
		pid := b.RowIDs[0].PageID()
		for i := range b.RowIDs {
			if b.RowIDs[i].PageID() != pid {
				t.Fatalf("batch %d spans pages %d and %d", batches, pid, b.RowIDs[i].PageID())
			}
		}
	}
	if batches < 2 {
		t.Fatalf("batches = %d, want >= 2 for a multi-page heap", batches)
	}
}

// TestCursor_NextBatchReusesBuffer pins the reuse contract: the batch and its
// RowIDs backing array are the same across calls, so a scan does not allocate a
// fresh batch per page.
func TestCursor_NextBatchReusesBuffer(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi := iter.(BatchRowIterator)

	first, err := bi.NextBatch()
	if err != nil {
		t.Fatalf("NextBatch: %v", err)
	}
	firstBatch := first
	firstID := &first.RowIDs[0]

	for {
		b, err := bi.NextBatch()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		if b != firstBatch {
			t.Fatal("NextBatch returned a different *Batch across calls")
		}
		if &b.RowIDs[0] != firstID {
			t.Fatal("NextBatch reallocated the RowIDs backing array")
		}
	}
}

// TestCursor_NextBatchProjected pins that a projected batch decodes only the
// selected columns, exactly like a projected Next.
func TestCursor_NextBatchProjected(t *testing.T) {
	tbl := newProjectedTable(t)

	iter, err := tbl.ScanProjected([]bool{false, true, false})
	if err != nil {
		t.Fatalf("ScanProjected: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi, ok := iter.(BatchRowIterator)
	if !ok {
		t.Fatal("cursor does not implement BatchRowIterator")
	}

	_, rows := drainBatchRows(t, bi)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for i, row := range rows {
		if row[0] != nil || row[2] != nil {
			t.Errorf("row %d: unprojected columns not nil: %v", i, row)
		}
	}
	if rows[0][1] != "Alice" || rows[1][1] != "Bob" {
		t.Errorf("projected column wrong: %v", rows)
	}
}

// TestCursor_NextBatchEmptyTable pins that an empty table's batch scan reports
// io.EOF without yielding a batch.
func TestCursor_NextBatchEmptyTable(t *testing.T) {
	tbl := newSealedHeapTable(t, 2)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi := iter.(BatchRowIterator)

	if _, err := bi.NextBatch(); !errors.Is(err, io.EOF) {
		t.Fatalf("NextBatch on empty table: err = %v, want io.EOF", err)
	}
}

// TestCursor_NextBatchCompositeFallsBackToOneRow pins that a table with
// composite columns — whose rows reassemble into fresh records — still drains
// correctly through NextBatch, one row per batch.
func TestCursor_NextBatchCompositeFallsBackToOneRow(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}
	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
	)
	tbl.SetRootPageID(1)
	p, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(p)
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	rows := [][]any{
		{int64(1), nil},
		{int64(2), nil},
	}
	if _, _, _, err := tbl.InsertRows(rows, cat); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rowIter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	wantIDs, wantVals := drainRows(t, rowIter)
	_ = rowIter.Close()

	batchIter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = batchIter.Close() }()
	bi := batchIter.(BatchRowIterator)

	gotIDs, gotVals := drainBatchRows(t, bi)
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("batch rows = %d, want %d", len(gotIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("row %d: RowID %v, want %v", i, gotIDs[i], wantIDs[i])
		}
		if !reflect.DeepEqual(gotVals[i], wantVals[i]) {
			t.Errorf("row %d: values %v, want %v", i, gotVals[i], wantVals[i])
		}
	}
}

// TestCursor_NextBatchMixedWithNext pins that Next and NextBatch share cursor
// state: interleaving them yields every row exactly once.
func TestCursor_NextBatchMixedWithNext(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi := iter.(BatchRowIterator)

	total := 0
	expect := 0
	for {
		// One row through Next, then the rest of the page through NextBatch.
		r, err := bi.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if got := int(r.Values[0].(int64)); got != expect {
			t.Fatalf("Next row = %d, want %d", got, expect)
		}
		expect++
		total++

		b, err := bi.NextBatch()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		for i := range b.Rows {
			if got := int(b.Rows[i][0].(int64)); got != expect {
				t.Fatalf("batch row = %d, want %d", got, expect)
			}
			expect++
			total++
		}
	}
	if total != 1200 {
		t.Fatalf("total rows = %d, want 1200", total)
	}
}

// TestCursor_NextBatchConcurrentReaders pins that two cursors on the same table
// drain batches concurrently without a data race.
func TestCursor_NextBatchConcurrentReaders(t *testing.T) {
	tbl := newMultiPageTable(t)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			iter, err := tbl.Scan()
			if err != nil {
				t.Errorf("Scan: %v", err)
				return
			}
			defer func() { _ = iter.Close() }()
			bi := iter.(BatchRowIterator)
			ids, _ := drainBatchRows(t, bi)
			if len(ids) != 1200 {
				t.Errorf("rows = %d, want 1200", len(ids))
			}
		})
	}
	wg.Wait()
}

// TestSliceIterator_NextBatch pins that a virtual table's scan batches its
// in-memory rows in one call.
func TestSliceIterator_NextBatch(t *testing.T) {
	tbl := NewVirtualTable([]string{"a"}, [][]any{{int64(1)}, {int64(2)}})

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	bi, ok := iter.(BatchRowIterator)
	if !ok {
		t.Fatal("virtual scan does not implement BatchRowIterator")
	}

	b, err := bi.NextBatch()
	if err != nil {
		t.Fatalf("NextBatch: %v", err)
	}
	if len(b.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(b.Rows))
	}
	if _, err := bi.NextBatch(); !errors.Is(err, io.EOF) {
		t.Fatalf("second NextBatch: err = %v, want io.EOF", err)
	}
}

// TestMergedIterator_NextBatchMatchesNext pins that a workspace view's merged
// scan drains identically through NextBatch and Next: committed rows with staged
// patches applied, then staged inserts.
func TestMergedIterator_NextBatchMatchesNext(t *testing.T) {
	tbl := newProjectedTable(t)
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "Carol", int64(40)}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	rowIter, err := view.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	wantIDs, wantVals := drainRows(t, rowIter)
	_ = rowIter.Close()

	batchIter, err := view.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = batchIter.Close() }()
	bi, ok := batchIter.(BatchRowIterator)
	if !ok {
		t.Fatal("merged scan does not implement BatchRowIterator")
	}
	gotIDs, gotVals := drainBatchRows(t, bi)

	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("batch rows = %d, want %d", len(gotIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("row %d: RowID %v, want %v", i, gotIDs[i], wantIDs[i])
		}
		if !reflect.DeepEqual(gotVals[i], wantVals[i]) {
			t.Errorf("row %d: values %v, want %v", i, gotVals[i], wantVals[i])
		}
	}
}
