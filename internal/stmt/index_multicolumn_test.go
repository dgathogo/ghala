package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for multi-column indexes at the executor level:
//
// - executeCreateIndex builds one composite entry per row over a column list.
// - A unique multi-column index rejects duplicate tuples at build time.
// - DML maintains composite keys: inserts add, updates replace, deletes rebuild.
// - A bare `on conflict do nothing` covers a multi-column unique index.

func newPlaylistItems(t *testing.T, rows [][]any) (*catalog.Catalog, *table.Table, *MockTableProvider) {
	t.Helper()
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("playlist_items", 10, []catalog.ColumnDef{
		{Name: "playlist_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "position", TypeID: encoding.TypeInt, IsNullable: false},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	tableData := newSeededTable(t,
		[]string{"playlist_id", "position"},
		[]table.ColumnMeta{
			{Name: "playlist_id", TypeID: encoding.TypeInt},
			{Name: "position", TypeID: encoding.TypeInt},
		},
		rows,
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"playlist_items": tableData}}
	return cat, tableData, provider
}

func TestDDLExecutor_CreateMultiColumnIndexBuildsOverRows(t *testing.T) {
	cat, tableData, provider := newPlaylistItems(t, [][]any{
		{int64(1), int64(0)},
		{int64(1), int64(1)},
		{int64(2), int64(0)},
	})

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt := compileDDL(t, cat,
		`create index idx_pl_pos on playlist_items { playlist_id, position }`)
	if err := ddl.Execute(stmt); err != nil {
		t.Fatalf("create index failed: %v", err)
	}
	tree := tableData.IndexTree("idx_pl_pos")
	if tree == nil {
		t.Fatal("index tree not registered")
	}
	if got := tree.Count(); got != 3 {
		t.Fatalf("tree holds %d entries, want 3", got)
	}

	idx, ok := cat.GetIndexByName("idx_pl_pos")
	if !ok {
		t.Fatal("index not registered in catalog")
	}
	cols := cat.IndexColumns(idx)
	if len(cols) != 2 || cols[0] != "playlist_id" || cols[1] != "position" {
		t.Fatalf("catalog columns = %v, want [playlist_id position]", cols)
	}
}

func TestDDLExecutor_CreateIndexRejectsEmptyColumns(t *testing.T) {
	cat, _, provider := newPlaylistItems(t, nil)

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt := compileDDL(t, cat, `create index idx_empty on playlist_items { }`)
	if err := ddl.Execute(stmt); !errors.Is(err, exec.ErrInvalidOperation) {
		t.Fatalf("expected ErrInvalidOperation for empty column list, got %v", err)
	}
}

func TestDDLExecutor_MultiColumnUniqueBuildFailsOnDuplicates(t *testing.T) {
	cat, tableData, provider := newPlaylistItems(t, [][]any{
		{int64(1), int64(0)},
		{int64(1), int64(0)},
	})

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt := compileDDL(t, cat,
		`create unique index idx_pl_pos on playlist_items { playlist_id, position }`)
	if err := ddl.Execute(stmt); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected constraint violation, got %v", err)
	}
	if tableData.IndexTree("idx_pl_pos") != nil {
		t.Fatal("failed build left a runtime tree behind")
	}
	if _, ok := cat.GetIndexByName("idx_pl_pos"); ok {
		t.Fatal("failed build left a catalog entry behind")
	}
}

func TestDMLExecutor_MultiColumnIndexMaintenance(t *testing.T) {
	cat, tableData, provider := newPlaylistItems(t, [][]any{
		{int64(1), int64(0)},
		{int64(2), int64(0)},
		{int64(3), int64(0)},
	})

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider
	if err := ddl.Execute(compileDDL(t, cat,
		`create unique index idx_pl_pos on playlist_items { playlist_id, position }`)); err != nil {
		t.Fatalf("create index failed: %v", err)
	}
	if got := tableData.IndexTree("idx_pl_pos").Count(); got != 3 {
		t.Fatalf("tree holds %d entries, want 3", got)
	}

	dml, ws := stagedDML(provider)
	dml.Catalog = cat

	// A duplicate tuple violates.
	dup := compileDML(t, provider, cat,
		`insert playlist_items [ { playlist_id = 1, position = 0 } ]`)
	if _, err := dml.Execute(dup); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected duplicate tuple violation, got %v", err)
	}

	// A fresh tuple inserts.
	fresh := compileDML(t, provider, cat,
		`insert playlist_items [ { playlist_id = 4, position = 0 } ]`)
	if _, err := dml.Execute(fresh); err != nil {
		t.Fatalf("insert of fresh tuple failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.IndexTree("idx_pl_pos").Count(); got != 4 {
		t.Fatalf("tree holds %d entries after insert, want 4", got)
	}

	// Update moves the composite key: a conflicting target violates.
	conflict := compileDML(t, provider, cat,
		`from playlist_items | filter playlist_id == 4 | update { playlist_id = 1 }`)
	if _, err := dml.Execute(conflict); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected conflicting update violation, got %v", err)
	}

	// Free the target by deleting (1,0), then the update succeeds.
	del := compileDML(t, provider, cat,
		`from playlist_items | filter playlist_id == 1 | delete`)
	if _, err := dml.Execute(del); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply after delete: %v", err)
	}
	if _, err := dml.Execute(conflict); err != nil {
		t.Fatalf("update onto freed key failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply after update: %v", err)
	}
	if got := tableData.IndexTree("idx_pl_pos").Count(); got != 3 {
		t.Fatalf("tree holds %d entries after delete+update, want 3", got)
	}
}

func TestDMLExecutor_MultiColumnUniqueConflict(t *testing.T) {
	cat, tableData, provider := newPlaylistItems(t, [][]any{
		{int64(1), int64(0)},
	})

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider
	if err := ddl.Execute(compileDDL(t, cat,
		`create unique index idx_pl_pos on playlist_items { playlist_id, position }`)); err != nil {
		t.Fatalf("create index failed: %v", err)
	}

	dml, ws := stagedDML(provider)
	dml.Catalog = cat

	// A bare `on conflict do nothing` covers the multi-column unique index.
	skip := compileDML(t, provider, cat,
		`insert playlist_items [ { playlist_id = 1, position = 0 } ] on conflict do nothing`)
	n, err := dml.Execute(skip)
	if err != nil {
		t.Fatalf("on conflict do nothing failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("affected = %d, want 0 (tuple collides)", n)
	}

	// A distinct tuple inserts.
	fresh := compileDML(t, provider, cat,
		`insert playlist_items [ { playlist_id = 1, position = 1 } ] on conflict do nothing`)
	n, err = dml.Execute(fresh)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("affected = %d, want 1", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.RowCount(); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}
}
