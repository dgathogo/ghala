package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for index catalog entries:
//
// - AddIndex stores a column list (one path per column, in key order) and
//   IndexColumns reads it back.
// - The joined column list survives a serialize/deserialize round-trip.
// - An empty column list and a NUL-bearing path are rejected.

func TestAddIndex_MultiColumnRoundTrip(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("playlist_items", 10, []ColumnDef{
		{Name: "playlist_id", TypeID: encoding.TypeInt},
		{Name: "position", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	idx, err := c.AddIndex("idx_pl_pos", tbl.TableID, 20, true, false, []string{"playlist_id", "position"})
	if err != nil {
		t.Fatalf("AddIndex: %v", err)
	}
	assertColumns(t, c.IndexColumns(idx), []string{"playlist_id", "position"})

	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages: %v", err)
	}
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog: %v", err)
	}
	idxes := loaded.GetIndexesByTableID(tbl.TableID)
	if len(idxes) != 1 {
		t.Fatalf("loaded %d indexes, want 1", len(idxes))
	}
	if !idxes[0].IsUnique {
		t.Fatal("IsUnique not preserved across round-trip")
	}
	assertColumns(t, loaded.IndexColumns(&idxes[0]), []string{"playlist_id", "position"})
}

func TestAddIndex_TextFlagRoundTrip(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("stations", 10, []ColumnDef{
		{Name: "name", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if _, err := c.AddIndex("idx_name", tbl.TableID, 20, false, true, []string{"name"}); err != nil {
		t.Fatalf("AddIndex: %v", err)
	}

	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages: %v", err)
	}
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog: %v", err)
	}
	idxes := loaded.GetIndexesByTableID(tbl.TableID)
	if len(idxes) != 1 || !idxes[0].IsText {
		t.Fatalf("IsText not preserved across round-trip: %#v", idxes)
	}
}

func TestAddIndex_SingleColumn(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "email", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	idx, err := c.AddIndex("idx_email", tbl.TableID, 20, false, false, []string{"email"})
	if err != nil {
		t.Fatalf("AddIndex: %v", err)
	}
	assertColumns(t, c.IndexColumns(idx), []string{"email"})
}

func TestAddIndex_RejectsEmptyColumns(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "email", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if _, err := c.AddIndex("idx", tbl.TableID, 20, false, false, nil); !errors.Is(err, ErrEmptyIndexColumns) {
		t.Fatalf("expected ErrEmptyIndexColumns, got %v", err)
	}
}

func TestAddIndex_RejectsNULColumn(t *testing.T) {
	c := NewCatalog()
	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "email", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if _, err := c.AddIndex("idx", tbl.TableID, 20, false, false, []string{"a\x00b"}); !errors.Is(
		err,
		ErrInvalidIndexColumn,
	) {
		t.Fatalf("expected ErrInvalidIndexColumn, got %v", err)
	}
}

func assertColumns(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("columns = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("columns[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
