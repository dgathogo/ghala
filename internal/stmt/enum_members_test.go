package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
)

// Contract: a CREATE ENUM flows its declared member values into the catalog
// unchanged — non-contiguous and negative values survive the executor, instead
// of being flattened to positional labels. The declaration order of members is
// preserved because the physical value index is the declaration ordinal.

func TestDDLExecutor_CreateEnumPreservesMemberValues(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	stmt := compileDDL(t, cat, `create enum tier { bronze = 3, silver = -2, gold = 300 }`)
	if err := ddl.Execute(stmt); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	et, ok := cat.GetEnumTypeByName("tier")
	if !ok {
		t.Fatal("enum missing from catalog")
	}
	want := []catalog.EnumMember{
		{Name: "bronze", Value: 3},
		{Name: "silver", Value: -2},
		{Name: "gold", Value: 300},
	}
	if len(et.Members) != len(want) {
		t.Fatalf("member count = %d, want %d", len(et.Members), len(want))
	}
	for i, m := range want {
		if et.Members[i] != m {
			t.Fatalf("member %d = %+v, want %+v", i, et.Members[i], m)
		}
	}

	// The declaration ordinal, not the declared value, is the physical index.
	names := et.Values()
	if names[0] != "bronze" || names[2] != "gold" {
		t.Fatalf("ordered labels = %v, want [bronze silver gold]", names)
	}
}
