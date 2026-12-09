package plan

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
)

func TestViewStackCycleAndAlignEdgeCases(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "email", Type: prql.TypeText, Nullable: false},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org_a",
		TableName:  "users",
		RootPageID: page.ID(3),
		Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
	}); err != nil {
		t.Fatalf("AddIndex a: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org_cov",
		TableName:  "users",
		RootPageID: page.ID(4),
		Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
		Include:    []string{"email"},
	}); err != nil {
		t.Fatalf("AddIndex cov: %v", err)
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "V_Users",
		CanonicalQuery: "from users | select { id, email }",
	}); err != nil {
		t.Fatalf("AddView: %v", err)
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "v_scan_only",
		CanonicalQuery: "from users",
	}); err != nil {
		t.Fatalf("AddView scan_only: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Case-insensitive cycle detection via viewStack.
	v, _ := cat.View("V_Users")
	_, err = expandViewSource(v, "", OptimizeOptions{Catalog: cat}, lowerState{
		visited:   make(map[*prql.Pipeline]bool),
		viewStack: []string{"v_users"},
		viewDepth: 1,
	})
	if !errors.Is(err, ErrCyclicPlan) {
		t.Fatalf("cycle err = %v, want ErrCyclicPlan", err)
	}

	// Schema length mismatch guard in alignExpandedViewNode.
	scanOnlyNode, err := expandViewSource(v, "u_alias", OptimizeOptions{Catalog: cat}, lowerState{
		visited: make(map[*prql.Pipeline]bool),
	})
	if err != nil {
		t.Fatalf("expandViewSource: %v", err)
	}
	if _, err := alignExpandedViewNode(scanOnlyNode, &catalog.ViewDef{
		Name:    "bad",
		Columns: []prql.Column{{Name: "only_one", Type: prql.TypeInt}},
	}, ""); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("schema mismatch err = %v, want ErrInvalidPlan", err)
	}

	// Alignment of renamed columns on both Project and non-Project nodes.
	vRenamed := &catalog.ViewDef{
		Name: "v_ren",
		Columns: []prql.Column{
			{Name: "uid", Type: prql.TypeInt},
			{Name: "mail", Type: prql.TypeText},
		},
	}
	alignedProj, err := alignExpandedViewNode(scanOnlyNode, vRenamed, "")
	if err != nil {
		t.Fatalf("align proj: %v", err)
	}
	if alignedProj.Schema()[0].Name != "uid" || alignedProj.Schema()[1].Name != "mail" {
		t.Fatalf("aligned proj schema = %+v", alignedProj.Schema())
	}

	vScan, _ := cat.View("v_scan_only")
	scanNode, err := expandViewSource(vScan, "v_alias", OptimizeOptions{Catalog: cat}, lowerState{
		visited: make(map[*prql.Pipeline]bool),
	})
	if err != nil {
		t.Fatalf("expand scan_only: %v", err)
	}
	if ls, ok := scanNode.(*LogicalScan); !ok || ls.Alias != "v_alias" {
		t.Fatalf("expected LogicalScan with Alias v_alias, got %#v", scanNode)
	}
	vScanRenamed := &catalog.ViewDef{
		Name: "v_scan_ren",
		Columns: []prql.Column{
			{Name: "a", Type: prql.TypeInt},
			{Name: "b", Type: prql.TypeText},
			{Name: "c", Type: prql.TypeInt},
			{Name: "d", Type: prql.TypeText},
		},
	}
	wrapped, err := alignExpandedViewNode(scanNode, vScanRenamed, "")
	if err != nil {
		t.Fatalf("align scan: %v", err)
	}
	if _, ok := wrapped.(*LogicalProject); !ok || wrapped.Schema()[0].Name != "a" {
		t.Fatalf("expected LogicalProject wrapping renamed scan, got %T %+v", wrapped, wrapped.Schema())
	}

	// INLJ prefers covering index on right side and marks Right as IndexOnlyScan.
	pJoin, err := prql.CompileQuery(
		`from users | join r = users (users.id == r.org_id) | select { users.id, r.email }`,
		cat,
	)
	if err != nil {
		t.Fatalf("CompileQuery join: %v", err)
	}
	physJoin, err := OptimizeQuery(pJoin, OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("OptimizeQuery join: %v", err)
	}
	if !strings.Contains(physJoin.Explain(), "IndexOnlyScan(users via idx_users_org_cov") {
		t.Fatalf("expected INLJ right IndexOnlyScan via idx_users_org_cov, got:\n%s", physJoin.Explain())
	}
}
