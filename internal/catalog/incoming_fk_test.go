package catalog

import (
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql/ir"
)

func TestCatalog_IncomingFKs(t *testing.T) {
	b := NewBuilder(1, page.ID(1))
	if err := b.AddTable(TableDef{
		Name:       "parents",
		RootPageID: 10,
		Columns: []ColumnDef{
			{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
			{Name: "code", ColumnID: 2, Type: ir.TypeText, Unique: true},
		},
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Indexes: []IndexDef{
			{
				Name:       "idx_parents_code",
				TableName:  "parents",
				RootPageID: 20,
				Unique:     true,
				Keys:       []IndexKeyDef{{ColumnName: "code"}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTable(TableDef{
		Name:       "children",
		RootPageID: 11,
		Columns: []ColumnDef{
			{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
			{Name: "pid", ColumnID: 2, Type: ir.TypeInt},
			{Name: "pcode", ColumnID: 3, Type: ir.TypeText},
		},
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		ForeignKeys: []ForeignKeyDef{
			{
				ColumnName:       "pid",
				ReferencedTable:  "parents",
				ReferencedColumn: "id",
				OnDelete:         "cascade",
			},
			{
				ColumnName:       "pcode",
				ReferencedTable:  "parents",
				ReferencedColumn: "code",
				OnDelete:         "restrict",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTable(TableDef{
		Name:       "nodes",
		RootPageID: 12,
		Columns: []ColumnDef{
			{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
			{Name: "parent_id", ColumnID: 2, Type: ir.TypeInt, Nullable: true},
		},
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		ForeignKeys: []ForeignKeyDef{
			{
				ColumnName:       "parent_id",
				ReferencedTable:  "nodes",
				ReferencedColumn: "id",
				OnDelete:         "set null",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Case-insensitive lookup, deterministic order, clipped capacity, and self-referencing FK.
	inc := cat.IncomingFKs("PARENTS")
	if len(inc) != 2 || cap(inc) != len(inc) {
		t.Fatalf("unexpected IncomingFKs(PARENTS) len=%d cap=%d: %+v", len(inc), cap(inc), inc)
	}
	if inc[0].ChildTable == nil || inc[0].ChildTable.Name != "children" ||
		inc[0].ChildColIdx != 1 || inc[0].RefColIdx != 0 || inc[0].FK.OnDelete != "cascade" {
		t.Fatalf("unexpected inc[0]: %+v", inc[0])
	}
	if inc[1].ChildTable == nil || inc[1].ChildTable.Name != "children" ||
		inc[1].ChildColIdx != 2 || inc[1].RefColIdx != 1 || inc[1].FK.OnDelete != "restrict" {
		t.Fatalf("unexpected inc[1]: %+v", inc[1])
	}
	selfInc := cat.IncomingFKs("nodes")
	if len(selfInc) != 1 || selfInc[0].ChildTable.Name != "nodes" ||
		selfInc[0].ChildColIdx != 1 || selfInc[0].RefColIdx != 0 {
		t.Fatalf("unexpected self-ref IncomingFKs(nodes): %+v", selfInc)
	}
	if got := cat.IncomingFKs("children"); len(got) != 0 {
		t.Fatalf("expected no incoming FKs for children, got %+v", got)
	}
	var nilCat *Catalog
	if got := nilCat.IncomingFKs("parents"); len(got) != 0 {
		t.Fatalf("expected nil for nil Catalog, got %+v", got)
	}

	// withRootAndKeys preserves incomingFKs with fresh cloned ChildTable pointers.
	cloned := cat.withRootAndKeys(page.ID(99), cat.sysKeys, cat.maxSysKey)
	clonedChild, _ := cloned.Table("children")
	clonedInc := cloned.IncomingFKs("parents")
	if len(clonedInc) != 2 || clonedInc[0].ChildTable != clonedChild {
		t.Fatalf("withRootAndKeys left stale ChildTable pointer: got=%p want=%p",
			clonedInc[0].ChildTable, clonedChild)
	}

	// withSequenceUpdates refreshes ChildTable pointers to the sequence-updated clone.
	seqCat := cat.withSequenceUpdates([]flushedSeq{{lowerName: "children", val: 42}}, 100)
	seqChild, _ := seqCat.Table("children")
	seqInc := seqCat.IncomingFKs("parents")
	if len(seqInc) != 2 || seqInc[0].ChildTable != seqChild || seqInc[0].ChildTable.SequenceVal != 42 {
		t.Fatalf("withSequenceUpdates stale ChildTable: got=%p want=%p seq=%d",
			seqInc[0].ChildTable, seqChild, seqInc[0].ChildTable.SequenceVal)
	}

	// DDL rebuild (rename parent table, rename referenced column, add child column, drop child table).
	b2 := NewBuilder(2, page.ID(1))
	if err := copyCatalogToBuilder(b2, cat, catalogCopyOpts{
		mapTable: func(tbl *TableDef) error {
			switch tbl.Name {
			case "parents":
				tbl.Name = "owners"
				tbl.Columns[0].Name = "owner_id"
				tbl.PKColumns = []string{"owner_id"}
				tbl.Indexes[0].TableName = "owners"
			case "children":
				tbl.Columns = append([]ColumnDef{
					{Name: "tenant", ColumnID: 4, Type: ir.TypeInt},
				}, tbl.Columns...)
				tbl.ForeignKeys[0].ReferencedTable = "owners"
				tbl.ForeignKeys[0].ReferencedColumn = "owner_id"
				tbl.ForeignKeys[1].ReferencedTable = "owners"
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("copyCatalogToBuilder: %v", err)
	}
	rebuilt, err := b2.Build()
	if err != nil {
		t.Fatalf("rebuild after rename/add: %v", err)
	}
	if len(rebuilt.IncomingFKs("parents")) != 0 {
		t.Fatalf("old parent key 'parents' still present: %+v", rebuilt.IncomingFKs("parents"))
	}
	rebInc := rebuilt.IncomingFKs("owners")
	if len(rebInc) != 2 || rebInc[0].ChildColIdx != 2 || rebInc[0].RefColIdx != 0 ||
		rebInc[0].FK.ReferencedColumn != "owner_id" {
		t.Fatalf("unexpected rebuilt IncomingFKs(owners): %+v", rebInc)
	}

	b3 := NewBuilder(3, page.ID(1))
	if err := copyCatalogToBuilder(b3, rebuilt, catalogCopyOpts{skipTable: "children"}); err != nil {
		t.Fatalf("copyCatalogToBuilder skip children: %v", err)
	}
	dropped, err := b3.Build()
	if err != nil {
		t.Fatalf("rebuild after drop child: %v", err)
	}
	if len(dropped.IncomingFKs("owners")) != 0 {
		t.Fatalf("expected no incoming FKs after dropping children, got %+v", dropped.IncomingFKs("owners"))
	}
}
