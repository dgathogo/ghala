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
}

func TestIndexMeta_KeyUnique(t *testing.T) {
	singlePK := []ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}}
	compositePK := []ColumnMeta{
		{Name: "user_id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "region", TypeID: encoding.TypeVarchar, IsPrimary: true},
		{Name: "note", TypeID: encoding.TypeVarchar},
	}
	noPK := []ColumnMeta{
		{Name: "email", TypeID: encoding.TypeVarchar},
		{Name: "age", TypeID: encoding.TypeInt},
	}

	cases := []struct {
		name string
		idx  IndexMeta
		cols []ColumnMeta
		want bool
	}{
		{
			"tree-enforced unique index",
			IndexMeta{Name: "u", Columns: []string{"email"}, IsUnique: true},
			noPK, true,
		},
		{
			"implicit pk index matches single-column pk",
			IndexMeta{Name: "pk_t", Columns: []string{"id"}},
			singlePK, true,
		},
		{
			"implicit pk index matches composite pk",
			IndexMeta{Name: "pk_t", Columns: []string{"user_id", "region"}},
			compositePK, true,
		},
		{
			"pk columns in a different order",
			IndexMeta{Name: "pk_t", Columns: []string{"region", "user_id"}},
			compositePK, true,
		},
		{
			"pk column name case-folded",
			IndexMeta{Name: "pk_t", Columns: []string{"ID"}},
			singlePK, true,
		},
		{
			"proper prefix of a composite pk",
			IndexMeta{Name: "i", Columns: []string{"user_id"}},
			compositePK, false,
		},
		{
			"superset of a composite pk",
			IndexMeta{Name: "i", Columns: []string{"user_id", "region", "note"}},
			compositePK, false,
		},
		{
			"pk arity but a non-key column",
			IndexMeta{Name: "i", Columns: []string{"user_id", "note"}},
			compositePK, false,
		},
		{
			"plain non-unique index",
			IndexMeta{Name: "i", Columns: []string{"age"}},
			noPK, false,
		},
		{
			"table without a primary key",
			IndexMeta{Name: "i", Columns: []string{"email"}},
			noPK, false,
		},
		{
			"text index is never a unique key",
			IndexMeta{Name: "i", Columns: []string{"id"}, IsText: true},
			singlePK, false,
		},
		{
			"index without columns",
			IndexMeta{Name: "i"},
			singlePK, false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.idx.KeyUnique(tc.cols); got != tc.want {
				t.Fatalf("KeyUnique() = %v, want %v", got, tc.want)
			}
		})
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
