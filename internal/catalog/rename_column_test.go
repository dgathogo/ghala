package catalog

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// TestRenameColumn covers renaming a column: the name changes, index column
// lists and foreign-key references follow, CHECK text is rewritten, and the
// change survives a round trip.
func TestRenameColumn(t *testing.T) {
	c := NewCatalog()
	users, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "age", TypeID: encoding.TypeInt, Check: "age >= 0"},
	})
	if err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if _, err := c.AddIndex("idx_age", users.TableID, 20, false, false, []string{"age"}); err != nil {
		t.Fatalf("AddIndex: %v", err)
	}
	posts, err := c.AddTable("posts", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name:       "user_age",
			TypeID:     encoding.TypeInt,
			ForeignKey: &ForeignKey{RefTable: "users", RefColumn: "age"},
		},
	})
	if err != nil {
		t.Fatalf("AddTable posts: %v", err)
	}

	rewrite := func(text string) (string, error) {
		return strings.ReplaceAll(text, "age", "years"), nil
	}
	if err := c.RenameColumn(users.TableID, "age", "years", rewrite); err != nil {
		t.Fatalf("RenameColumn: %v", err)
	}

	cols, _ := c.GetColumnsByTableID(users.TableID)
	if got := c.ColumnName(&cols[1]); got != "years" {
		t.Errorf("column name = %q, want years", got)
	}
	if cols[1].Check != "years >= 0" {
		t.Errorf("check = %q, want %q", cols[1].Check, "years >= 0")
	}
	idxes := c.GetIndexesByTableID(users.TableID)
	if len(idxes) != 1 {
		t.Fatalf("indexes = %d, want 1", len(idxes))
	}
	if idxCols := c.IndexColumns(&idxes[0]); len(idxCols) != 1 || idxCols[0] != "years" {
		t.Errorf("index columns = %v, want [years]", idxCols)
	}
	pcols, _ := c.GetColumnsByTableID(posts.TableID)
	if pcols[1].ForeignKey == nil || pcols[1].ForeignKey.RefColumn != "years" {
		t.Errorf("fk RefColumn = %+v, want years", pcols[1].ForeignKey)
	}

	// The rename survives a round trip.
	pages, err := c.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages: %v", err)
	}
	loaded, err := DeserializeCatalog(pages)
	if err != nil {
		t.Fatalf("DeserializeCatalog: %v", err)
	}
	lcols, _ := loaded.GetColumnsByTableID(users.TableID)
	if got := loaded.ColumnName(&lcols[1]); got != "years" {
		t.Errorf("reloaded column name = %q, want years", got)
	}
}

// TestRenameColumn_Rejects covers the rename guards.
func TestRenameColumn_Rejects(t *testing.T) {
	c := NewCatalog()
	users, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "age", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	if err := c.RenameColumn(users.TableID, "age", "id", nil); !errors.Is(err, ErrDuplicateColumnName) {
		t.Errorf("rename to an existing name = %v, want ErrDuplicateColumnName", err)
	}
	if err := c.RenameColumn(users.TableID, "bogus", "x", nil); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("rename an unknown column = %v, want ErrColumnNotFound", err)
	}
	if err := c.RenameColumn(SysTablesTableID, "x", "y", nil); !errors.Is(err, ErrSystemTableLocked) {
		t.Errorf("rename a system column = %v, want ErrSystemTableLocked", err)
	}
}
