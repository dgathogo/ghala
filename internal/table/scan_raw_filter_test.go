package table

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func newRawFilterTestTable(t *testing.T) (*Table, []page.RowID) {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "name", "tag"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "tag", TypeID: encoding.TypeVarchar},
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
		{int64(1), "Smooth Jazz FM", "a"},
		{int64(2), "Rock Radio One", "b"},
		{int64(3), "Café Kel\u212A", "c"},
		{int64(4), nil, "d"},
		{int64(5), strings.Repeat("z", 6000) + "jazz", "overflow"},
		{int64(6), "Delete Me Jazz", "del"},
	}
	ids, _, _, err := tbl.InsertRows(rows, catalog.NewCatalog())
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if _, _, err := tbl.DeleteRows([]page.RowID{ids[5]}, catalog.NewCatalog()); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	return tbl, ids
}

func TestScanProjectedFiltered_NextAndBatchParity(t *testing.T) {
	tbl, _ := newRawFilterTestTable(t)
	project := []bool{true, false, true}
	spec := &encoding.RawFilterSpec{
		ColIdx:    1,
		Op:        encoding.RawOpContainsFold,
		StrVal:    "jazz",
		ASCIIOnly: true,
	}

	nextIter, err := tbl.ScanProjectedFiltered(project, spec)
	if err != nil {
		t.Fatalf("ScanProjectedFiltered(next): %v", err)
	}
	defer func() { _ = nextIter.Close() }()
	var gotNext []int64
	for {
		r, nerr := nextIter.Next()
		if errors.Is(nerr, io.EOF) {
			break
		}
		if nerr != nil {
			t.Fatalf("Next: %v", nerr)
		}
		gotNext = append(gotNext, r.Values[0].(int64))
	}

	// Row 3 ("Café KelK") contains non-ASCII runes so raw pre-filter defers it
	// to the caller; rows 1 and 5 match directly; rows 2 and 4 are skipped.
	wantIDs := []int64{1, 3, 5}
	if len(gotNext) != len(wantIDs) {
		t.Fatalf("Next got IDs %v, want %v", gotNext, wantIDs)
	}
	for i, w := range wantIDs {
		if gotNext[i] != w {
			t.Fatalf("Next[%d] = %d, want %d (all=%v)", i, gotNext[i], w, gotNext)
		}
	}

	batchIter, err := tbl.ScanProjectedFiltered(project, spec)
	if err != nil {
		t.Fatalf("ScanProjectedFiltered(batch): %v", err)
	}
	defer func() { _ = batchIter.Close() }()
	bi := batchIter.(BatchRowIterator)
	var gotBatch []int64
	for {
		b, berr := bi.NextBatch()
		if errors.Is(berr, io.EOF) {
			break
		}
		if berr != nil {
			t.Fatalf("NextBatch: %v", berr)
		}
		for _, row := range b.Rows {
			gotBatch = append(gotBatch, row[0].(int64))
		}
	}
	if len(gotBatch) != len(wantIDs) {
		t.Fatalf("NextBatch got IDs %v, want %v", gotBatch, wantIDs)
	}
	for i, w := range wantIDs {
		if gotBatch[i] != w {
			t.Fatalf("NextBatch[%d] = %d, want %d (all=%v)", i, gotBatch[i], w, gotBatch)
		}
	}
}
