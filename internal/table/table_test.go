package table

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func TestNewTableWithMeta(t *testing.T) {
	meta := []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}}
	tbl := NewTableWithMeta([]string{"id"}, meta)

	if len(tbl.Schema()) != 1 || tbl.Schema()[0] != "id" {
		t.Fatalf("schema = %v, want [id]", tbl.Schema())
	}
	if len(tbl.ColumnMeta()) != 1 || tbl.ColumnMeta()[0].Name != "id" {
		t.Fatalf("column meta = %+v, want one id column", tbl.ColumnMeta())
	}
	if tbl.indexTrees == nil {
		t.Fatal("IndexTrees must be initialized")
	}
}

func TestNewTableInitializesIndexTrees(t *testing.T) {
	tbl := NewTable([]string{"id"})
	if tbl.indexTrees == nil {
		t.Fatal("IndexTrees must be initialized")
	}
}

func TestTable_Locks(t *testing.T) {
	tbl := NewTable([]string{"id"})

	// Read and write locks must be acquirable and releasable without deadlock.
	tbl.ReadLock()
	tbl.ReadUnlock()
	tbl.WriteLock()
	tbl.WriteUnlock()

	// A nil table's lock helpers are no-ops rather than panics.
	var nilTbl *Table
	nilTbl.ReadLock()
	nilTbl.ReadUnlock()
	nilTbl.WriteLock()
	nilTbl.WriteUnlock()
}

func TestColumnMeta_KeyMeta(t *testing.T) {
	cm := ColumnMeta{
		Name:       "status",
		TypeID:     encoding.TypeEnum,
		EnumValues: []string{"active", "inactive"},
	}
	km := cm.KeyMeta()

	if km.Name != "status" {
		t.Fatalf("key meta name = %q, want status", km.Name)
	}
	if km.TypeID != encoding.TypeEnum {
		t.Fatalf("key meta type = %d, want %d", km.TypeID, encoding.TypeEnum)
	}
	if len(km.EnumValues) != 2 {
		t.Fatalf("key meta enum values = %v, want 2 entries", km.EnumValues)
	}
}

func TestHeapChain_AllocatorErrorPropagates(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := NewTable([]string{"id"})
	td.SetRootPageID(1)
	td.SetPool(newTestPool(t))
	td.SetHeapAllocator(func() (uint32, error) {
		return 0, errors.New("allocator exhausted")
	})

	payloads := make([][]byte, capacity+1)
	for i := range payloads {
		payloads[i] = payload
	}
	if _, _, err := td.AppendPayloads(payloads); err == nil {
		t.Fatal("expected allocator error to propagate")
	}
}
