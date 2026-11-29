package stmt

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Tests for foreign-key ON DELETE enforcement in the DML delete path. The
// catalog carries the constraint; the executor resolves it and applies the
// action (cascade, set null, restrict, or no action) before deleting.

// fkFixture builds a parent/child pair with the given ON DELETE action on the
// child's parent_id column, seeds both tables, and returns the staged executor,
// its workspace, and the provider.
func fkFixture(
	t *testing.T,
	action catalog.DeleteAction,
	nullable bool,
) (*DMLExecutor, *table.Workspace, *MockTableProvider) {
	t.Helper()

	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("playlists", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	}); err != nil {
		t.Fatalf("AddTable playlists: %v", err)
	}
	if _, err := cat.AddTable("playlist_items", 11, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name:       "playlist_id",
			TypeID:     encoding.TypeInt,
			IsNullable: nullable,
			ForeignKey: &catalog.ForeignKey{
				RefTable:  "playlists",
				RefColumn: "id",
				OnDelete:  action,
			},
		},
	}); err != nil {
		t.Fatalf("AddTable playlist_items: %v", err)
	}

	playlists := newSeededTable(
		t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
		[][]any{{int64(1)}, {int64(2)}},
	)
	items := newSeededTable(
		t,
		[]string{"id", "playlist_id"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "playlist_id", TypeID: encoding.TypeInt, IsNullable: nullable},
		},
		[][]any{
			{int64(10), int64(1)},
			{int64(11), int64(1)},
			{int64(12), int64(2)},
		},
	)
	provider := &MockTableProvider{
		tables: map[string]*table.Table{"playlists": playlists, "playlist_items": items},
	}
	dml, ws := stagedDMLWithCatalog(provider, cat)
	return dml, ws, provider
}

// itemIDs returns the sorted ids of the rows in playlist_items.
func itemIDs(t *testing.T, p *MockTableProvider) []int64 {
	t.Helper()
	tbl, err := p.GetPhysical("playlist_items")
	if err != nil {
		t.Fatalf("GetPhysical: %v", err)
	}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.Values[0].(int64))
	}
	return ids
}

func TestForeignKeyCascadeDelete(t *testing.T) {
	dml, ws, provider := fkFixture(t, catalog.DeleteCascade, false)

	stmt := compileDML(t, provider, nil, `from playlists | filter id == 1 | delete`)
	count, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if count != 1 {
		t.Errorf("deleted %d parent rows, want 1", count)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// Items 10 and 11 referenced playlist 1 and cascade away; item 12 remains.
	got := itemIDs(t, provider)
	if len(got) != 1 || got[0] != 12 {
		t.Errorf("playlist_items ids = %v, want [12]", got)
	}
}

func TestForeignKeyRestrictDelete(t *testing.T) {
	for _, action := range []catalog.DeleteAction{catalog.DeleteRestrict, catalog.DeleteNoAction} {
		t.Run(actionName(action), func(t *testing.T) {
			dml, ws, provider := fkFixture(t, action, false)

			stmt := compileDML(t, provider, nil, `from playlists | filter id == 1 | delete`)
			_, err := dml.Execute(stmt)
			if !errors.Is(err, exec.ErrConstraintViolation) {
				t.Fatalf("delete error = %v, want ErrConstraintViolation", err)
			}
			// Nothing is staged, so applying is a no-op and both tables keep
			// their rows.
			if !ws.Empty() {
				t.Error("a rejected delete staged state")
			}
			if got := itemIDs(t, provider); len(got) != 3 {
				t.Errorf("playlist_items ids = %v, want all 3", got)
			}
		})
	}
}

func TestForeignKeySetNullDelete(t *testing.T) {
	dml, ws, provider := fkFixture(t, catalog.DeleteSetNull, true)

	stmt := compileDML(t, provider, nil, `from playlists | filter id == 1 | delete`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	tbl, _ := provider.GetPhysical("playlist_items")
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range rows {
		id := r.Values[0].(int64)
		pid := r.Values[1]
		switch id {
		case 10, 11:
			if pid != nil {
				t.Errorf("item %d playlist_id = %v, want nil", id, pid)
			}
		case 12:
			if pid != int64(2) {
				t.Errorf("item 12 playlist_id = %v, want 2", pid)
			}
		}
	}
}

func TestForeignKeyTwoLevelCascade(t *testing.T) {
	cat := catalog.NewCatalog()
	mustAddTable(t, cat, "grandparent", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	})
	mustAddTable(t, cat, "parent", 11, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name: "gp_id", TypeID: encoding.TypeInt,
			ForeignKey: &catalog.ForeignKey{RefTable: "grandparent", RefColumn: "id", OnDelete: catalog.DeleteCascade},
		},
	})
	mustAddTable(t, cat, "child", 12, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name: "parent_id", TypeID: encoding.TypeInt,
			ForeignKey: &catalog.ForeignKey{RefTable: "parent", RefColumn: "id", OnDelete: catalog.DeleteCascade},
		},
	})

	gp := newSeededTable(t, []string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
		[][]any{{int64(1)}, {int64(2)}})
	parent := newSeededTable(t, []string{"id", "gp_id"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "gp_id", TypeID: encoding.TypeInt},
		},
		[][]any{{int64(100), int64(1)}, {int64(101), int64(1)}, {int64(102), int64(2)}})
	child := newSeededTable(t, []string{"id", "parent_id"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "parent_id", TypeID: encoding.TypeInt},
		},
		[][]any{{int64(1000), int64(100)}, {int64(1001), int64(101)}, {int64(1002), int64(102)}})

	provider := &MockTableProvider{tables: map[string]*table.Table{
		"grandparent": gp, "parent": parent, "child": child,
	}}
	dml, ws := stagedDMLWithCatalog(provider, cat)

	stmt := compileDML(t, provider, nil, `from grandparent | filter id == 1 | delete`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if got := rowIDsOf(t, provider, "parent"); len(got) != 1 || got[0] != 102 {
		t.Errorf("parent ids = %v, want [102]", got)
	}
	if got := rowIDsOf(t, provider, "child"); len(got) != 1 || got[0] != 1002 {
		t.Errorf("child ids = %v, want [1002]", got)
	}
}

func TestForeignKeySelfReferenceCascade(t *testing.T) {
	cat := catalog.NewCatalog()
	mustAddTable(t, cat, "nodes", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name: "parent_id", TypeID: encoding.TypeInt, IsNullable: true,
			ForeignKey: &catalog.ForeignKey{RefTable: "nodes", RefColumn: "id", OnDelete: catalog.DeleteCascade},
		},
	})
	nodes := newSeededTable(t, []string{"id", "parent_id"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "parent_id", TypeID: encoding.TypeInt, IsNullable: true},
		},
		[][]any{
			{int64(1), nil},
			{int64(2), int64(1)},
			{int64(3), int64(2)},
			{int64(4), nil},
		})
	provider := &MockTableProvider{tables: map[string]*table.Table{"nodes": nodes}}
	dml, ws := stagedDMLWithCatalog(provider, cat)

	stmt := compileDML(t, provider, nil, `from nodes | filter id == 1 | delete`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// The whole subtree (1, 2, 3) cascades away; node 4 is untouched.
	if got := rowIDsOf(t, provider, "nodes"); len(got) != 1 || got[0] != 4 {
		t.Errorf("nodes ids = %v, want [4]", got)
	}
}

func TestForeignKeyDeleteAllCascades(t *testing.T) {
	dml, ws, provider := fkFixture(t, catalog.DeleteCascade, false)

	// An unconditional delete still cascades (the fast path is skipped when a
	// foreign key references the table).
	stmt := compileDML(t, provider, nil, `from playlists | delete`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("delete all: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := itemIDs(t, provider); len(got) != 0 {
		t.Errorf("playlist_items ids = %v, want none", got)
	}
}

func mustAddTable(t *testing.T, cat *catalog.Catalog, name string, root uint32, cols []catalog.ColumnDef) {
	t.Helper()
	if _, err := cat.AddTable(name, root, cols); err != nil {
		t.Fatalf("AddTable %s: %v", name, err)
	}
}

func rowIDsOf(t *testing.T, p *MockTableProvider, name string) []int64 {
	t.Helper()
	tbl, err := p.GetPhysical(name)
	if err != nil {
		t.Fatalf("GetPhysical %s: %v", name, err)
	}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll %s: %v", name, err)
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.Values[0].(int64))
	}
	return ids
}

func actionName(a catalog.DeleteAction) string {
	switch a {
	case catalog.DeleteCascade:
		return "cascade"
	case catalog.DeleteRestrict:
		return "restrict"
	case catalog.DeleteSetNull:
		return "set_null"
	default:
		return "no_action"
	}
}

type scanCountingProvider struct {
	inner table.Provider
	scans map[string]int
}

func (p *scanCountingProvider) GetPhysical(name string) (*table.Table, error) {
	return p.inner.GetPhysical(name)
}

func (p *scanCountingProvider) GetTable(name string) (table.View, error) {
	v, err := p.inner.GetTable(name)
	if err != nil {
		return nil, err
	}
	base := scanCountingView{View: v, name: name, scans: p.scans}
	if ov, ok := v.(table.IndexOverlay); ok {
		return scanCountingOverlayView{scanCountingView: base, overlay: ov}, nil
	}
	return base, nil
}

type scanCountingView struct {
	table.View
	name  string
	scans map[string]int
}

func (v scanCountingView) Scan() (table.RowIterator, error) {
	v.scans[v.name]++
	return v.View.Scan()
}

type scanCountingOverlayView struct {
	scanCountingView
	overlay table.IndexOverlay
}

func (v scanCountingOverlayView) StagedIndexCandidates(
	indexName string,
	low, high []byte,
	lowIncl, highIncl bool,
) ([]page.RowID, error) {
	return v.overlay.StagedIndexCandidates(indexName, low, high, lowIncl, highIncl)
}

func (v scanCountingOverlayView) StagedTextCandidates(
	indexName, column, needle string,
) ([]page.RowID, error) {
	return v.overlay.StagedTextCandidates(indexName, column, needle)
}

func buildIndexedIndex(
	t *testing.T,
	cat *catalog.Catalog,
	provider table.Provider,
	idxName, tblName string,
	cols []string,
	unique bool,
	rootPage uint32,
) {
	t.Helper()
	ddl := NewDDLExecutor(cat, nil, nil, rootPage)
	ddl.Provider = provider
	kw := "index"
	if unique {
		kw = "unique index"
	}
	query := fmt.Sprintf("create %s %s on %s { %s }", kw, idxName, tblName, strings.Join(cols, ", "))
	if err := ddl.Execute(compileDDL(t, cat, query)); err != nil {
		t.Fatalf("create index %s: %v", idxName, err)
	}
}

func TestForeignKeyIndexedLookup_NoFullScan(t *testing.T) {
	setup := func(
		t *testing.T,
		action catalog.DeleteAction,
		nullable, compositeChild bool,
	) (*catalog.Catalog, *MockTableProvider, *scanCountingProvider, *table.Workspace, *DMLExecutor) {
		t.Helper()
		cat := catalog.NewCatalog()
		mustAddTable(t, cat, "playlists", 10, []catalog.ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		})
		mustAddTable(t, cat, "playlist_items", 20, []catalog.ColumnDef{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: !compositeChild},
			{
				Name:       "playlist_id",
				TypeID:     encoding.TypeInt,
				IsNullable: nullable,
				ForeignKey: &catalog.ForeignKey{
					RefTable:  "playlists",
					RefColumn: "id",
					OnDelete:  action,
				},
			},
		})
		playlists := newSeededTable(t, []string{"id"},
			[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
			[][]any{{int64(1)}, {int64(2)}, {int64(3)}})
		items := newSeededTable(t, []string{"id", "playlist_id"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt, IsPrimary: !compositeChild},
				{Name: "playlist_id", TypeID: encoding.TypeInt, IsNullable: nullable},
			},
			[][]any{
				{int64(10), int64(1)},
				{int64(11), int64(1)},
				{int64(12), int64(2)},
			})
		base := &MockTableProvider{tables: map[string]*table.Table{
			"playlists":      playlists,
			"playlist_items": items,
		}}
		buildIndexedIndex(t, cat, base, "pk_playlists", "playlists", []string{"id"}, true, 30)
		if compositeChild {
			buildIndexedIndex(t, cat, base, "pk_items", "playlist_items", []string{"playlist_id", "id"}, true, 40)
		} else {
			buildIndexedIndex(t, cat, base, "idx_items_pl", "playlist_items", []string{"playlist_id"}, false, 40)
		}
		scans := map[string]int{}
		ws := table.NewWorkspace(nil)
		counted := &scanCountingProvider{inner: table.StagedProvider(base, ws), scans: scans}
		dml := NewDMLExecutor(counted)
		dml.Catalog = cat
		return cat, base, counted, ws, dml
	}

	t.Run("cascade single-column index avoids child scan", func(t *testing.T) {
		_, base, counted, ws, dml := setup(t, catalog.DeleteCascade, false, false)
		stmt := compileDML(t, base, nil, `from playlists | filter id == 1 | delete`)
		if _, err := dml.Execute(stmt); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := ws.Apply(); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if counted.scans["playlist_items"] != 0 {
			t.Errorf("playlist_items scans = %d, want 0", counted.scans["playlist_items"])
		}
		if got := itemIDs(t, base); len(got) != 1 || got[0] != 12 {
			t.Errorf("remaining items = %v, want [12]", got)
		}
	})

	t.Run("cascade composite leading index avoids child scan", func(t *testing.T) {
		_, base, counted, ws, dml := setup(t, catalog.DeleteCascade, false, true)
		stmt := compileDML(t, base, nil, `from playlists | filter id == 1 | delete`)
		if _, err := dml.Execute(stmt); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := ws.Apply(); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if counted.scans["playlist_items"] != 0 {
			t.Errorf("playlist_items scans = %d, want 0", counted.scans["playlist_items"])
		}
		if got := itemIDs(t, base); len(got) != 1 || got[0] != 12 {
			t.Errorf("remaining items = %v, want [12]", got)
		}
	})

	t.Run("restrict and set null avoid child scan", func(t *testing.T) {
		_, base, counted, _, dml := setup(t, catalog.DeleteRestrict, false, false)
		stmt := compileDML(t, base, nil, `from playlists | filter id == 1 | delete`)
		if _, err := dml.Execute(stmt); !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("restrict delete err = %v, want ErrConstraintViolation", err)
		}
		if counted.scans["playlist_items"] != 0 {
			t.Errorf("restrict playlist_items scans = %d, want 0", counted.scans["playlist_items"])
		}

		_, baseSN, countedSN, wsSN, dmlSN := setup(t, catalog.DeleteSetNull, true, false)
		stmtSN := compileDML(t, baseSN, nil, `from playlists | filter id == 1 | delete`)
		if _, err := dmlSN.Execute(stmtSN); err != nil {
			t.Fatalf("set_null delete: %v", err)
		}
		if _, err := wsSN.Apply(); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if countedSN.scans["playlist_items"] != 0 {
			t.Errorf("set_null playlist_items scans = %d, want 0", countedSN.scans["playlist_items"])
		}
		rows, err := table.ScanAll(baseSN.tables["playlist_items"])
		if err != nil {
			t.Fatalf("ScanAll: %v", err)
		}
		for _, r := range rows {
			if r.Values[0].(int64) != 12 && r.Values[1] != nil {
				t.Errorf("item %v not nulled", r.Values)
			}
		}
	})

	t.Run("child insert FK check avoids parent scan and sees staged parent", func(t *testing.T) {
		_, base, counted, ws, dml := setup(t, catalog.DeleteCascade, false, false)
		if _, err := dml.Execute(compileDML(t, base, nil, `insert playlists [ { id = 99 } ]`)); err != nil {
			t.Fatalf("insert staged parent: %v", err)
		}
		counted.scans["playlists"] = 0
		if _, err := dml.Execute(compileDML(t, base, nil,
			`insert playlist_items [ { id = 50, playlist_id = 1 }, { id = 51, playlist_id = 99 } ]`,
		)); err != nil {
			t.Fatalf("insert valid child rows: %v", err)
		}
		if counted.scans["playlists"] != 0 {
			t.Errorf("parent playlists scans = %d, want 0", counted.scans["playlists"])
		}
		bad := compileDML(t, base, nil, `insert playlist_items [ { id = 52, playlist_id = 999 } ]`)
		if _, err := dml.Execute(bad); !errors.Is(err, exec.ErrConstraintViolation) {
			t.Fatalf("missing parent insert err = %v, want ErrConstraintViolation", err)
		}
		if _, err := ws.Apply(); err != nil {
			t.Fatalf("apply: %v", err)
		}
	})

	t.Run("cascade sees staged child insert and updated child key", func(t *testing.T) {
		_, base, counted, ws, dml := setup(t, catalog.DeleteCascade, false, false)
		// Stage new child pointing to playlist 1, and move committed item 10 from 1 -> 2.
		if _, err := dml.Execute(compileDML(t, base, nil,
			`insert playlist_items [ { id = 60, playlist_id = 1 } ]`,
		)); err != nil {
			t.Fatalf("stage child: %v", err)
		}
		if _, err := dml.Execute(compileDML(t, base, nil,
			`from playlist_items | filter id == 10 | update { playlist_id = 2 }`,
		)); err != nil {
			t.Fatalf("update child: %v", err)
		}
		counted.scans["playlist_items"] = 0
		if _, err := dml.Execute(compileDML(t, base, nil,
			`from playlists | filter id == 1 | delete`,
		)); err != nil {
			t.Fatalf("delete playlist 1: %v", err)
		}
		if _, err := ws.Apply(); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if counted.scans["playlist_items"] != 0 {
			t.Errorf("playlist_items scans = %d, want 0", counted.scans["playlist_items"])
		}
		// Item 10 (moved to 2) and item 12 (on 2) survive; 11 and staged 60 cascaded.
		if got := itemIDs(t, base); len(got) != 2 || got[0] != 10 || got[1] != 12 {
			t.Errorf("remaining items = %v, want [10 12]", got)
		}
	})
}
