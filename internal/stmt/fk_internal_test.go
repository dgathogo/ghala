package stmt

import (
	"errors"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestOnDeleteSetNullTargetNotNullColumnRollback(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "setnull_nn.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}

	var customCat *catalog.Catalog
	var parentBT, childBT btree.Table
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		// Verify DDL layer rejects ON DELETE SET NULL on NOT NULL column.
		_, ddlErr := wcat.CreateTable(ctx, &ir.CreateTableStmt{
			Name: "bad_nn_parent",
			Columns: []ir.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			},
		})
		if ddlErr != nil {
			return ddlErr
		}
		_, ddlErr = wcat.CreateTable(ctx, &ir.CreateTableStmt{
			Name: "bad_nn_child",
			Columns: []ir.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{
					Name:    "pid",
					Type:    ir.TypeInt,
					NotNull: true,
					References: &ir.ForeignKey{
						Table:    "bad_nn_parent",
						Column:   "id",
						OnDelete: "set null",
					},
				},
			},
		})
		if !errors.Is(ddlErr, catalog.ErrInvalidSchema) {
			t.Fatalf("expected catalog.ErrInvalidSchema for SET NULL on NOT NULL, got %v", ddlErr)
		}

		parentBT, err = btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		childBT, err = btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		b := catalog.NewBuilder(1, 0)
		if err := b.AddTable(catalog.TableDef{
			Name:       "p_nn",
			RootPageID: parentBT.Root,
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			},
		}); err != nil {
			return err
		}
		if err := b.AddTable(catalog.TableDef{
			Name:       "c_nn",
			RootPageID: childBT.Root,
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "pid", Type: ir.TypeInt, Nullable: false},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{
					Name:             "fk_c_nn_pid",
					TableName:        "c_nn",
					ColumnName:       "pid",
					ReferencedTable:  "p_nn",
					ReferencedColumn: "id",
					OnDelete:         "set null",
				},
			},
		}); err != nil {
			return err
		}
		if _, err := b.Build(); !errors.Is(err, catalog.ErrInvalidSchema) {
			t.Fatalf("expected Builder.Build() to reject SET NULL on NOT NULL column, got %v", err)
		}

		bSafe := catalog.NewBuilder(1, 0)
		if err := bSafe.AddTable(catalog.TableDef{
			Name:       "p_nn",
			RootPageID: parentBT.Root,
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			},
		}); err != nil {
			return err
		}
		if err := bSafe.AddTable(catalog.TableDef{
			Name:       "c_nn",
			RootPageID: childBT.Root,
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "pid", Type: ir.TypeInt, Nullable: false},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{
					Name:             "fk_c_nn_pid",
					TableName:        "c_nn",
					ColumnName:       "pid",
					ReferencedTable:  "p_nn",
					ReferencedColumn: "id",
					OnDelete:         "restrict",
				},
			},
		}); err != nil {
			return err
		}
		customCat, err = bSafe.Build()
		if err != nil {
			return err
		}
		pTbl, _ := customCat.Table("p_nn")
		cTbl, _ := customCat.Table("c_nn")
		cTbl.ForeignKeys[0].OnDelete = "set null"
		pRow, err := record.EncodeRow(nil, pTbl.RecordSchema(), []record.Value{record.IntValue(1)})
		if err != nil {
			return err
		}
		if err := parentBT.Insert(ctx, rw, 1, pRow); err != nil {
			return err
		}
		cRow, err := record.EncodeRow(nil, cTbl.RecordSchema(), []record.Value{
			record.IntValue(10),
			record.IntValue(1),
		})
		if err != nil {
			return err
		}
		if err := childBT.Insert(ctx, rw, 10, cRow); err != nil {
			return err
		}

		sctx := &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(0, 0).UTC()}
		delErr := withStmtSavepoint(ctx, sctx, func(st *execState) error {
			fkState := newCascadeDeleteState(st.mem)
			defer fkState.release()
			_, err := deleteOneTableRow(
				st, customCat, pTbl, customCat.TablePRQLColumns(pTbl), parentBT, 1,
				nil, nil, nil, nil, nil, 0, fkState,
			)
			return err
		})
		if !errors.Is(delErr, ErrNotNullViolation) || !errors.Is(delErr, ErrForeignKeyViolation) {
			t.Fatalf("expected ErrNotNullViolation + ErrForeignKeyViolation, got %v", delErr)
		}

		// Verify parent row 1 and child row 10 were rolled back intact!
		if _, found, err := parentBT.GetInto(ctx, rw, 1, nil); err != nil || !found {
			t.Fatalf("parent row 1 should remain after savepoint rollback (found=%v, err=%v)", found, err)
		}
		if _, found, err := childBT.GetInto(ctx, rw, 10, nil); err != nil || !found {
			t.Fatalf("child row 10 should remain after savepoint rollback (found=%v, err=%v)", found, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
}
