package catalog

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for persisting a column CHECK predicate: the source text
// survives a serialize/deserialize round trip, and a column without a check
// stays check-free.

func TestCatalogPersistence_CheckRoundTrip(t *testing.T) {
	c := NewCatalog()
	if _, err := c.AddTable("t", 100, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "age", TypeID: encoding.TypeInt, Check: "age >= 0 and age <= 150"},
		{Name: "name", TypeID: encoding.TypeVarchar},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages: %v", err)
	}
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog: %v", err)
	}

	tbl, ok := loaded.GetTableByName("t")
	if !ok {
		t.Fatal("table t not found after round trip")
	}
	cols, _ := loaded.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 3 {
		t.Fatalf("columns = %d, want 3", len(cols))
	}
	if got, want := cols[1].Check, "age >= 0 and age <= 150"; got != want {
		t.Errorf("age check = %q, want %q", got, want)
	}
	if cols[0].Check != "" || cols[2].Check != "" {
		t.Errorf("unexpected check on a column without one: %q / %q", cols[0].Check, cols[2].Check)
	}
}

func TestCatalogPersistence_CheckCorruptLengthRejected(t *testing.T) {
	// A check blob whose length runs past the row must be rejected, not sliced.
	row := []byte{
		sysRowTagV2, sysColKindLogical,
		1, 0, 0, 0, // tableID
		1, 0, // columnID
		0, 0, // parent
		1, 0, // typeID (int)
		sysColFlagHasCheck,
		0, 0, // fieldOffset
		0,    // pathLen
		0, 0, // ordinal
		1, 0, // nameLen
		'x',
		0xFF, 0xFF, 0xFF, 0xFF, // check length far past the row
	}
	if _, err := decodeSysColumnRowV2(row); err == nil {
		t.Fatal("decode accepted a check length past the row")
	}
}
