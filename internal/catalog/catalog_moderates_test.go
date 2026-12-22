package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestLongTableAndColumnSyntheticIndexNames(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "long_idx_names.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	tblName := strings.Repeat("t", 120)
	colName := strings.Repeat("c", 120)
	u2Name := strings.Repeat("u", 120)
	tbl, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name: tblName,
		Columns: []ir.ColumnDef{
			{Name: "id", Type: ir.TypeText, PrimaryKey: true},
			{Name: colName, Type: ir.TypeInt, Unique: true},
		},
	})
	if err != nil {
		t.Fatalf("CreateTable with 120-byte names failed: %v", err)
	}
	for _, idx := range tbl.Indexes {
		if len(idx.Name) > maxIdentBytes {
			t.Fatalf("index name %q exceeds %d bytes (%d)", idx.Name, maxIdentBytes, len(idx.Name))
		}
	}
	tbl2, err := w.AddColumn(ctx, tblName, &ir.ColumnDef{
		Name:   u2Name,
		Type:   ir.TypeInt,
		Unique: true,
	}, record.NullValue())
	if err != nil {
		t.Fatalf("AddColumn UNIQUE with 120-byte name failed: %v", err)
	}
	for _, idx := range tbl2.Indexes {
		if len(idx.Name) > maxIdentBytes {
			t.Fatalf("index name %q exceeds %d bytes (%d)", idx.Name, maxIdentBytes, len(idx.Name))
		}
	}

	// Verify UTF-8 rune-boundary truncation and collision suffixing under maxIdentBytes.
	used := make(map[string]struct{})
	mbBase := strings.Repeat("é", 70) // 140 bytes, 2-byte UTF-8 runes
	n1 := allocateUniqueIndexName(used, mbBase)
	n2 := allocateUniqueIndexName(used, mbBase)
	if len(n1) > maxIdentBytes || !utf8.ValidString(n1) {
		t.Fatalf("n1 invalid/too long: len=%d valid=%v", len(n1), utf8.ValidString(n1))
	}
	if len(n2) > maxIdentBytes || !utf8.ValidString(n2) || n2 == n1 {
		t.Fatalf("n2 invalid/collision: n1=%q n2=%q len=%d valid=%v", n1, n2, len(n2), utf8.ValidString(n2))
	}
	exact := strings.Repeat("x", maxIdentBytes)
	e1 := allocateUniqueIndexName(used, exact)
	e2 := allocateUniqueIndexName(used, exact)
	if len(e1) != maxIdentBytes || len(e2) > maxIdentBytes || e1 == e2 {
		t.Fatalf("exact-cap collision failed: len(e1)=%d len(e2)=%d", len(e1), len(e2))
	}
}

func TestPKPromotionValidatesDefaultsAndAutoInc(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "pk_promo.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	// Table-level PrimaryKeySegments promoting a DEFAULT null column must fail.
	if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name: "pk_null_def",
		Columns: []ir.ColumnDef{
			{Name: "id", Type: ir.TypeInt, Default: &ir.Literal{Type: ir.TypeNull}},
		},
		PrimaryKeySegments: [][]string{{"id"}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("CreateTable promoted PK with default null err = %v, want ErrInvalidSchema", err)
	}

	// Builder.Build with PKColumns promoting nullable column having NULL InitialDefault must fail.
	b := NewBuilder(1, 0)
	_ = b.AddTable(TableDef{
		Name:       "b_pk_null",
		RootPageID: 2,
		PKColumns:  []string{"id"},
		Columns: []ColumnDef{
			{
				ColumnID:          1,
				Name:              "id",
				Type:              ir.TypeInt,
				Nullable:          true,
				HasInitialDefault: true,
				InitialDefault:    record.NullValue(),
			},
		},
	})
	if _, err := b.Build(); !errors.Is(err, ErrInvalidSchema) || !strings.Contains(err.Error(), "InitialDefault") {
		t.Fatalf("Builder PKColumns with NULL InitialDefault err = %v, want ErrInvalidSchema (InitialDefault)", err)
	}

	// Builder.Build with PKColumns promoting AutoIncrement column must succeed.
	bOK := NewBuilder(1, 0)
	_ = bOK.AddTable(TableDef{
		Name:       "b_pk_auto",
		RootPageID: 2,
		PKColumns:  []string{"id"},
		Columns: []ColumnDef{
			{
				ColumnID:      1,
				Name:          "id",
				Type:          ir.TypeInt,
				Nullable:      true,
				AutoIncrement: true,
			},
		},
	})
	if _, err := bOK.Build(); err != nil {
		t.Fatalf("Builder PKColumns promoting AutoIncrement failed: %v", err)
	}
}

func TestFormatTableCanonicalDDL_ValidatesDefaultPurityAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name    string
		col     ColumnDef
		wantSub string
	}{
		{
			name:    "param_default_expr",
			col:     ColumnDef{ColumnID: 2, Name: "x", Type: ir.TypeInt, Nullable: true, HasDefault: true, DefaultExpr: &ir.Param{Index: 1}},
			wantSub: "bound parameters",
		},
		{
			name:    "non_null_null_default",
			col:     ColumnDef{ColumnID: 2, Name: "x", Type: ir.TypeInt, Nullable: false, HasDefault: true, DefaultExprText: "null"},
			wantSub: "cannot default to null",
		},
		{
			name:    "has_default_empty",
			col:     ColumnDef{ColumnID: 2, Name: "x", Type: ir.TypeInt, Nullable: true, HasDefault: true},
			wantSub: "empty default",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuilder(1, 0)
			_ = b.AddTable(TableDef{
				Name:       "t_def",
				RootPageID: 2,
				Columns: []ColumnDef{
					{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
					tc.col,
				},
			})
			if _, err := b.Build(); !errors.Is(err, ErrInvalidSchema) || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("%s err = %v, want ErrInvalidSchema containing %q", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestLoadCatalogFromReader_RejectsDuplicateRootPageID(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "dup_roots.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	t1, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name:    "t1",
		Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	})
	if err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name:    "t2",
		Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	}); err != nil {
		t.Fatalf("CreateTable t2: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Corrupt t2's KindTableMeta row in sys_schema to share t1.RootPageID.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	sb := tx2.Superblock()
	sysTbl := btree.Table{Root: sb.SchemaRootPageID}
	cur, err := sysTbl.OpenCursor(ctx, tx2)
	if err != nil {
		t.Fatalf("OpenCursor: %v", err)
	}
	var targetKey int64
	var patched []byte
	for ok, cerr := cur.First(ctx); cerr == nil && ok; ok, cerr = cur.Next(ctx) {
		val, verr := cur.Value(ctx)
		if verr != nil {
			t.Fatalf("Value: %v", verr)
		}
		row, derr := decodeSysRow(val)
		if derr != nil {
			t.Fatalf("decodeSysRow: %v", derr)
		}
		if row.kind == KindTableMeta && strings.EqualFold(row.meta.tableName, "t2") {
			targetKey = cur.Key()
			row.meta.rootPageID = t1.RootPageID
			patched = encodeSysRow(row)
			break
		}
	}
	_ = cur.Close()
	if targetKey == 0 {
		t.Fatal("failed to locate t2 KindTableMeta row")
	}
	if err := sysTbl.Put(ctx, tx2, targetKey, patched); err != nil {
		t.Fatalf("Put patched meta: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, lerr := LoadCatalogFromReader(ctx, rtx); !errors.Is(lerr, ErrCorruptCatalog) {
			t.Fatalf("LoadCatalogFromReader err = %v, want ErrCorruptCatalog", lerr)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestReadAllSequenceWatermarks(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "all_seqs.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	for _, name := range []string{"a", "b"} {
		if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
			Name:    name,
			Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true, AutoIncrement: true}},
		}); err != nil {
			t.Fatalf("CreateTable %s: %v", name, err)
		}
	}
	if _, err := w.NextSequenceVal(ctx, "a"); err != nil {
		t.Fatalf("NextSequenceVal a: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "b"); err != nil {
		t.Fatalf("NextSequenceVal b1: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "b"); err != nil {
		t.Fatalf("NextSequenceVal b2: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		wms, rerr := ReadAllSequenceWatermarks(ctx, rtx)
		if rerr != nil {
			return rerr
		}
		if wms["a"] != 1 || wms["b"] != 2 {
			t.Fatalf("watermarks = %v, want map[a:1 b:2]", wms)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, cerr := ReadAllSequenceWatermarks(canceled, rtx); !errors.Is(cerr, context.Canceled) {
			t.Fatalf("canceled ctx err = %v, want context.Canceled", cerr)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
	if _, err := ReadAllSequenceWatermarks(ctx, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil reader err = %v, want ErrInvalidArgument", err)
	}
	//nolint:staticcheck // SA1012: intentionally test nil context guard.
	if _, err := ReadAllSequenceWatermarks(nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidArgument", err)
	}
}

func TestFKRequiresBackingUniqueIndexOnBuild(t *testing.T) {
	b := NewBuilder(1, 0)
	_ = b.AddTable(TableDef{
		Name:       "parent",
		RootPageID: 2,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "email", Type: ir.TypeText, Unique: true},
		},
		// Intentionally omit backing unique index for email.
	})
	_ = b.AddTable(TableDef{
		Name:       "child",
		RootPageID: 3,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "p_email", Type: ir.TypeText},
		},
		ForeignKeys: []ForeignKeyDef{
			{
				Name:             "fk_child_p_email",
				TableName:        "child",
				ColumnName:       "p_email",
				ReferencedTable:  "parent",
				ReferencedColumn: "email",
			},
		},
	})
	if _, err := b.Build(); !errors.Is(err, ErrInvalidSchema) || !strings.Contains(err.Error(), "unique") {
		t.Fatalf("FK referencing col.Unique without backing index err = %v, want ErrInvalidSchema (unique)", err)
	}

	// Backing unique index using ColumnName fallback (Segments empty) must satisfy FK check.
	bOK := NewBuilder(1, 0)
	_ = bOK.AddTable(TableDef{
		Name:       "parent",
		RootPageID: 2,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "email", Type: ir.TypeText, Unique: true},
		},
		Indexes: []IndexDef{
			{
				Name:       "uidx_parent_email",
				TableName:  "parent",
				RootPageID: 4,
				Unique:     true,
				Keys:       []IndexKeyDef{{ColumnName: "email"}},
			},
		},
	})
	_ = bOK.AddTable(TableDef{
		Name:       "child",
		RootPageID: 3,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "p_email", Type: ir.TypeText},
		},
		ForeignKeys: []ForeignKeyDef{
			{
				Name:             "fk_child_p_email",
				TableName:        "child",
				ColumnName:       "p_email",
				ReferencedTable:  "parent",
				ReferencedColumn: "email",
			},
		},
	})
	if _, err := bOK.Build(); err != nil {
		t.Fatalf("FK with ColumnName-only unique backing index failed: %v", err)
	}
}

func TestFormatTableWithDeferredFKs_Hardening(t *testing.T) {
	b := NewBuilder(1, 0)
	_ = b.AddTable(TableDef{
		Name:       "a",
		RootPageID: 2,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "b_id", Type: ir.TypeInt, Nullable: true},
			{ColumnID: 3, Name: "flag", Type: ir.TypeInt, Nullable: true, CheckText: "flag == 0 || b_id != null"},
		},
	})
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tbl, _ := cat.Table("a")

	// deferCols containing only false values must return canonicalDDL verbatim with no addDDLs.
	ddl, adds, err := FormatTableWithDeferredFKs(cat, tbl, map[string]bool{"b_id": false})
	if err != nil || ddl != tbl.canonicalDDL || len(adds) != 0 {
		t.Fatalf("all-false deferCols = (%q, %v, %v), want canonicalDDL with no adds", ddl, adds, err)
	}

	// Mixed-case deferCols key targeting PK must be rejected.
	if _, _, err := FormatTableWithDeferredFKs(
		cat, tbl, map[string]bool{"ID": true},
	); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("deferring PK err = %v, want ErrInvalidSchema", err)
	}
	// Deferring b_id while kept column flag's CHECK references b_id must return an error.
	if _, _, err := FormatTableWithDeferredFKs(
		cat, tbl, map[string]bool{"B_ID": true},
	); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("deferring CHECK-referenced column err = %v, want ErrInvalidSchema", err)
	}

	// Deferring two columns where the earlier one's CHECK references the later one must fail.
	b2 := NewBuilder(1, 0)
	_ = b2.AddTable(TableDef{
		Name:       "d",
		RootPageID: 2,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "c_id", Type: ir.TypeInt, Nullable: true, CheckText: "c_id == null || b_id != null"},
			{ColumnID: 3, Name: "b_id", Type: ir.TypeInt, Nullable: true},
		},
	})
	cat2, err := b2.Build()
	if err != nil {
		t.Fatalf("Build b2: %v", err)
	}
	tbl2, _ := cat2.Table("d")
	if _, _, err := FormatTableWithDeferredFKs(
		cat2, tbl2, map[string]bool{"c_id": true, "b_id": true},
	); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("deferred-to-deferred CHECK err = %v, want ErrInvalidSchema", err)
	}
}
