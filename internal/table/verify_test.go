package table

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

func newFullVerifiedTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "code", "tag", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "code", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "tag", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "body", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(100)
	alloc := func() (uint32, error) {
		id := next
		next++
		return id, nil
	}
	tbl.SetHeapAllocator(alloc)

	idxAlloc := func() (uint32, error) {
		id := next
		next++
		return id, nil
	}
	h1, _ := idxAlloc()
	tbl.RegisterIndex(
		IndexMeta{Name: "idx_code_uniq", Columns: []string{"code"}, IsUnique: true},
		index.NewTree(h1, idxAlloc),
	)
	h2, _ := idxAlloc()
	tbl.RegisterIndex(IndexMeta{Name: "idx_code_tag", Columns: []string{"code", "tag"}}, index.NewTree(h2, idxAlloc))
	h3, _ := idxAlloc()
	tbl.RegisterIndex(IndexMeta{Name: "idx_fts", Columns: []string{"body"}, IsText: true}, index.NewTree(h3, idxAlloc))
	return tbl
}

func TestTable_Verify_CleanAndFaults(t *testing.T) {
	t.Run("valid_with_nulls_empty_strings_fts_and_overflow", func(t *testing.T) {
		tbl := newFullVerifiedTable(t)
		big := strings.Repeat("jazz-station-overflow-", 500) // >8 KiB
		rows := [][]any{
			{int64(1), "US", "a", "cool jazz radio"},
			{int64(2), "", nil, "ambient station"},
			{int64(3), nil, "b", big},
		}
		if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
			t.Fatalf("InsertRows: %v", err)
		}

		ov, err := tbl.VerifyOverflowChains()
		if err != nil {
			t.Fatalf("VerifyOverflowChains: %v", err)
		}
		if len(ov) == 0 {
			t.Fatal("expected reachable overflow pages for >8 KiB row")
		}
		if err := tbl.VerifyIndexes(nil); err != nil {
			t.Fatalf("VerifyIndexes: %v", err)
		}
	})

	t.Run("detects_missing_secondary_index_entry", func(t *testing.T) {
		tbl := newFullVerifiedTable(t)
		if _, _, _, err := tbl.InsertRows([][]any{{int64(1), "US", "a", "smooth jazz"}}, nil); err != nil {
			t.Fatalf("InsertRows: %v", err)
		}
		key, _, err := IndexKeyForRow(
			tbl,
			nil,
			IndexMeta{Name: "idx_code_uniq", Columns: []string{"code"}, IsUnique: true},
			[]any{int64(1), "US", "a", "smooth jazz"},
		)
		if err != nil {
			t.Fatalf("IndexKeyForRow: %v", err)
		}
		if err := tbl.IndexTree("idx_code_uniq").Delete(key); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := tbl.VerifyIndexes(nil); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIndexes err = %v, want ErrIntegrityViolation", err)
		}
	})

	t.Run("detects_extra_fts_entry", func(t *testing.T) {
		tbl := newFullVerifiedTable(t)
		if _, _, _, err := tbl.InsertRows([][]any{{int64(1), "US", "a", "blues"}}, nil); err != nil {
			t.Fatalf("InsertRows: %v", err)
		}
		extra := textIndexKey(0, [3]byte{'x', 'y', 'z'}, page.NewRowID(10, 0))
		if err := tbl.IndexTree("idx_fts").Insert(extra, page.NewRowID(10, 0)); err != nil {
			t.Fatalf("Insert extra fts: %v", err)
		}
		if err := tbl.VerifyIndexes(nil); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIndexes err = %v, want ErrIntegrityViolation", err)
		}
	})

	t.Run("detects_corrupt_overflow_cycle", func(t *testing.T) {
		tbl := newFullVerifiedTable(t)
		big := strings.Repeat("cycle-test-", 900)
		if _, _, _, err := tbl.InsertRows([][]any{{int64(1), "US", "a", big}}, nil); err != nil {
			t.Fatalf("InsertRows: %v", err)
		}
		ovIDs := tbl.OverflowPageIDs()
		if len(ovIDs) < 2 {
			t.Fatalf("expected >= 2 overflow pages, got %d", len(ovIDs))
		}
		f, err := tbl.Pool().FetchPage(ovIDs[1])
		if err != nil {
			t.Fatalf("FetchPage: %v", err)
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = tbl.Pool().UnpinPage(ovIDs[1], false)
			t.Fatalf("WrapSlottedPage: %v", err)
		}
		sp.SetNextPageID(ovIDs[0]) // create cycle
		_ = tbl.Pool().UnpinPage(ovIDs[1], true)

		if _, err := tbl.VerifyOverflowChains(); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyOverflowChains err = %v, want ErrIntegrityViolation", err)
		}
	})
}
