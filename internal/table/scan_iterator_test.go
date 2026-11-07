package table

// Tests for the row-iterator surface and slot-mutation error branches:
//
//   - A virtual table's Scan iterates its in-memory rows with synthetic
//     RowIDs and reports io.EOF at exhaustion; Close is a no-op.
//   - A physical table's Scan drains the heap chain in insertion order, and
//     closing mid-scan releases the scan's read lock so writers proceed.
//   - MetaFromCatalog hydrates enum members and composite fields from the
//     catalog's type registry; a nil catalog yields bare metadata.
//   - Slot mutation fails loudly on a table without a pool, an unknown page,
//     or an out-of-range slot instead of corrupting state.

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

func TestVirtualTableScanIterator(t *testing.T) {
	tbl := NewVirtualTable([]string{"a"}, [][]any{{int64(1)}, {int64(2)}})

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	first, err := iter.Next()
	if err != nil {
		t.Fatalf("first Next: %v", err)
	}
	if first.Values[0] != int64(1) {
		t.Errorf("first row = %v, want [1]", first.Values)
	}
	if first.RowID == 0 {
		t.Error("virtual rows carry a non-zero synthetic RowID")
	}

	second, err := iter.Next()
	if err != nil {
		t.Fatalf("second Next: %v", err)
	}
	if second.Values[0] != int64(2) {
		t.Errorf("second row = %v, want [2]", second.Values)
	}
	if second.RowID == first.RowID {
		t.Error("successive virtual rows must carry distinct RowIDs")
	}

	if _, err := iter.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("exhausted Next = %v, want io.EOF", err)
	}
	if err := iter.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestPhysicalScanDrainAndMidScanClose(t *testing.T) {
	tbl := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}})
	tbl.SetRootPageID(1)
	tbl.SetPool(newTestPool(t))
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})

	var payloads [][]byte
	for i := 1; i <= 3; i++ {
		p, err := SerializeRow(tbl, []any{int64(i)})
		if err != nil {
			t.Fatalf("serialize row %d: %v", i, err)
		}
		payloads = append(payloads, p)
	}
	if _, _, err := tbl.AppendPayloads(payloads); err != nil {
		t.Fatalf("AppendPayloads: %v", err)
	}

	// Full drain returns the rows in insertion order.
	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("row count = %d, want 3", len(rows))
	}
	for i, row := range rows {
		if row.Values[0] != int64(i+1) {
			t.Errorf("row %d = %v, want [%d]", i, row.Values, i+1)
		}
	}

	// Closing mid-scan releases the scan's read lock: a writer must be able
	// to proceed without blocking.
	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if _, err := iter.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := iter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	done := make(chan struct{})
	go func() {
		tbl.WriteLock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("write lock blocked after mid-scan Close: the scan's read lock leaked")
	}
	tbl.WriteUnlock()
}

func TestMetaFromCatalog(t *testing.T) {
	cat := catalog.NewCatalog()
	role, err := cat.AddEnumType("Role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}
	addr, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}

	enumMeta := MetaFromCatalog(cat, "role", role.TypeID, false, true, false, catalog.ColumnDefault{}, "")
	if enumMeta.Name != "role" || enumMeta.TypeID != role.TypeID || enumMeta.IsNullable || !enumMeta.IsPrimary {
		t.Errorf("enum meta = %+v, want name/type/nullability preserved", enumMeta)
	}
	if len(enumMeta.EnumValues) != 2 || enumMeta.EnumValues[0] != "admin" || enumMeta.EnumValues[1] != "member" {
		t.Errorf("EnumValues = %v, want declared labels", enumMeta.EnumValues)
	}
	if len(enumMeta.EnumMemberValues) != 2 || enumMeta.EnumMemberValues[0] != 0 || enumMeta.EnumMemberValues[1] != 1 {
		t.Errorf("EnumMemberValues = %v, want declared values", enumMeta.EnumMemberValues)
	}

	compMeta := MetaFromCatalog(cat, "location", addr.TypeID, true, false, false, catalog.ColumnDefault{}, "")
	if len(compMeta.CompositeFields) != 2 {
		t.Fatalf("CompositeFields = %d entries, want 2", len(compMeta.CompositeFields))
	}
	for i, want := range addr.Fields {
		if compMeta.CompositeFields[i].Name != want.Name || compMeta.CompositeFields[i].ID != want.ID {
			t.Errorf("field %d = %+v, want %+v", i, compMeta.CompositeFields[i], want)
		}
	}

	bare := MetaFromCatalog(nil, "x", encoding.TypeInt, true, false, false, catalog.ColumnDefault{}, "")
	if len(bare.EnumValues) != 0 || len(bare.EnumMemberValues) != 0 || len(bare.CompositeFields) != 0 {
		t.Errorf("nil catalog must yield bare metadata, got %+v", bare)
	}

	idMeta := MetaFromCatalog(cat, "id", encoding.TypeInt, false, true, true, catalog.ColumnDefault{}, "")
	if !idMeta.IsAutoIncrement {
		t.Errorf("id meta = %+v, want IsAutoIncrement", idMeta)
	}
}

func TestSetColumnMeta(t *testing.T) {
	tbl := NewTable([]string{"id"})
	if got := tbl.ColumnMeta(); len(got) != 0 {
		t.Fatalf("fresh table meta = %v, want empty", got)
	}
	want := []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}}
	tbl.SetColumnMeta(want)
	got := tbl.ColumnMeta()
	if len(got) != 1 || got[0].Name != "id" || got[0].TypeID != encoding.TypeInt || !got[0].IsPrimary {
		t.Errorf("ColumnMeta after SetColumnMeta = %+v, want the set metadata", got)
	}
}

func TestSlotMutationErrorBranches(t *testing.T) {
	// A table without a pool refuses slot mutation with the no-pool sentinel.
	bare := NewTable([]string{"id"})
	id := page.NewRowID(1, 0)
	if err := bare.UpdateSlot(id, nil); !errors.Is(err, ErrNoPool) {
		t.Errorf("UpdateSlot without pool = %v, want ErrNoPool", err)
	}
	if err := bare.RestoreSlot(id, nil); !errors.Is(err, ErrNoPool) {
		t.Errorf("RestoreSlot without pool = %v, want ErrNoPool", err)
	}
	if err := bare.DeleteSlot(id); !errors.Is(err, ErrNoPool) {
		t.Errorf("DeleteSlot without pool = %v, want ErrNoPool", err)
	}

	tbl := NewTableWithMeta([]string{"id"}, []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}})
	tbl.SetRootPageID(1)
	tbl.SetPool(newTestPool(t))
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})

	payload, err := SerializeRow(tbl, []any{int64(1)})
	if err != nil {
		t.Fatalf("SerializeRow: %v", err)
	}
	rowIDs, _, err := tbl.AppendPayloads([][]byte{payload})
	if err != nil {
		t.Fatalf("AppendPayloads: %v", err)
	}

	// An unknown page fails the fetch for every slot mutation.
	unknown := page.NewRowID(9999, 0)
	if err := tbl.UpdateSlot(unknown, payload); err == nil {
		t.Error("UpdateSlot on an unknown page must fail")
	}
	if err := tbl.RestoreSlot(unknown, payload); err == nil {
		t.Error("RestoreSlot on an unknown page must fail")
	}
	if err := tbl.DeleteSlot(unknown); err == nil {
		t.Error("DeleteSlot on an unknown page must fail")
	}

	// An out-of-range slot index fails the page operation for every mutation.
	overflow := page.NewRowID(rowIDs[0].PageID(), 9999)
	if err := tbl.UpdateSlot(overflow, payload); err == nil {
		t.Error("UpdateSlot with an out-of-range slot must fail")
	}
	if err := tbl.RestoreSlot(overflow, payload); err == nil {
		t.Error("RestoreSlot with an out-of-range slot must fail")
	}
	if err := tbl.DeleteSlot(overflow); err == nil {
		t.Error("DeleteSlot with an out-of-range slot must fail")
	}

	// The failed mutations left the real row intact.
	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll after failed mutations: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[0] != int64(1) {
		t.Errorf("rows after failed mutations = %v, want the original row intact", rows)
	}
}
