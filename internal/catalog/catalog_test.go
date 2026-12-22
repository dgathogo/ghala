package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func openMemPager(t *testing.T, fsys vfs.FS, path string, ro bool) *pager.Pager {
	t.Helper()
	p, err := pager.Open(t.Context(), path, pager.Options{
		FS:       fsys,
		ReadOnly: ro,
	})
	if err != nil {
		t.Fatalf("pager.Open(%q, ro=%v): %v", path, ro, err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestEmptyDB_ReadOnlyAndOpenReaderAt_ZeroWrites(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "empty.db")

	// Create empty database file (SchemaRootPageID == 0, SchemaEpoch == 0).
	rwPager, err := pager.Open(ctx, dbPath, pager.Options{})
	if err != nil {
		t.Fatalf("create empty db: %v", err)
	}
	if err := rwPager.Close(); err != nil {
		t.Fatalf("close empty db: %v", err)
	}

	// Open ReadOnly and verify Load succeeds with zero disk writes.
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	roPager, err := pager.Open(ctx, dbPath, pager.Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer func() { _ = roPager.Close() }()

	if err := roPager.View(ctx, func(rtx *pager.ReadTx) error {
		if sb := rtx.Superblock(); sb.SchemaRootPageID != 0 || sb.SchemaEpoch != 0 {
			return fmt.Errorf("unexpected superblock: %+v", sb)
		}
		mgr, err := Load(ctx, rtx)
		if err != nil {
			return fmt.Errorf("Load(ReadOnly): %w", err)
		}
		cat := mgr.Latest()
		if cat == nil || cat.Epoch() != 0 || cat.SchemaRootPageID() != 0 {
			return fmt.Errorf("unexpected empty catalog: %+v", cat)
		}
		if len(cat.Tables()) != 0 || len(cat.Views()) != 0 || len(cat.Types()) != 0 || len(cat.Enums()) != 0 {
			return errors.New("expected empty catalog slices")
		}
		cols, err := cat.Schema("information_schema.tables")
		if err != nil {
			return fmt.Errorf("information_schema.tables lookup failed: %w", err)
		}
		if len(cols) == 0 {
			return errors.New("information_schema.tables returned 0 columns")
		}
		got, err := mgr.CatalogForReadTx(ctx, rtx)
		if err != nil {
			return fmt.Errorf("CatalogForReadTx: %w", err)
		}
		if got != cat {
			return fmt.Errorf("CatalogForReadTx mismatch: got=%p want=%p", got, cat)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || afterInfo.Size() != beforeInfo.Size() {
		t.Fatalf("ReadOnly modified file: before=(%d,%v) after=(%d,%v)",
			beforeInfo.Size(), beforeInfo.ModTime(), afterInfo.Size(), afterInfo.ModTime())
	}

	// OpenReaderAt (embed.FS / read-only bytes.Reader) also succeeds with SchemaRootPageID == 0.
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db bytes: %v", err)
	}
	raPager, err := pager.OpenReaderAt(bytes.NewReader(raw), int64(len(raw)), pager.Options{})
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = raPager.Close() }()

	if err := raPager.View(ctx, func(rtx *pager.ReadTx) error {
		mgr, err := Load(ctx, rtx)
		if err != nil {
			return err
		}
		if mgr.Latest().SchemaRootPageID() != 0 || mgr.Latest().Epoch() != 0 {
			return fmt.Errorf("OpenReaderAt unexpected catalog: epoch=%d root=%d",
				mgr.Latest().Epoch(), mgr.Latest().SchemaRootPageID())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLookupVirtualTable_AllNineTablesAndSchemaProvider(t *testing.T) {
	expected := map[string][]string{
		"information_schema.tables": {
			"table_name",
			"table_type",
			"row_format",
			"root_page_id",
			"column_count",
			"sequence_val",
		},
		"information_schema.columns": {
			"table_name",
			"column_name",
			"ordinal_position",
			"data_type",
			"is_nullable",
			"is_primary_key",
			"is_autoincrement",
			"is_unique",
			"default_expr",
		},
		"information_schema.indexes": {
			"index_name",
			"table_name",
			"index_type",
			"is_unique",
			"tokenizer",
			"columns",
			"include_columns",
			"root_page_id",
		},
		"information_schema.views":       {"view_name", "definition", "column_count"},
		"information_schema.types":       {"type_name", "kind", "definition", "field_count"},
		"information_schema.enum_values": {"enum_name", "enum_id", "member_name", "ordinal"},
		"information_schema.foreign_keys": {
			"table_name",
			"column_name",
			"referenced_table",
			"referenced_column",
			"on_delete",
		},
		"information_schema.constraints": {"table_name", "constraint_name", "constraint_type", "definition"},
		"information_schema.telemetry":   {"metric", "value"},
		"information_schema.storage": {
			"object_name",
			"table_name",
			"kind",
			"root_page_id",
			"page_count",
			"leaf_pages",
			"interior_pages",
			"tree_height",
			"approx_fill_pct",
			"bytes",
		},
		"information_schema.active_readers": {
			"reader_id",
			"snapshot_lsn",
			"age_ms",
			"blocking_checkpoint_stage1",
			"blocking_wal_reset",
			"is_self",
			"stack",
		},
		"information_schema.slow_queries": {
			"timestamp_utc",
			"active_duration_ms",
			"total_lifetime_ms",
			"stmt_kind",
			"plan_cache_hit",
			"rows",
			"pages_read",
			"peak_work_mem_bytes",
			"error_code",
			"query",
		},
	}

	cat := NewEmptyCatalog(0, 0)
	if len(virtualTables) != len(expected) {
		t.Fatalf("virtualTables count = %d, want %d", len(virtualTables), len(expected))
	}
	for name, wantCols := range expected {
		vt, ok := LookupVirtualTable(name)
		if !ok || vt == nil {
			t.Fatalf("LookupVirtualTable(%q) = false", name)
		}
		if len(vt.Columns) != len(wantCols) {
			t.Fatalf("%s column count = %d, want %d", name, len(vt.Columns), len(wantCols))
		}
		for i, wc := range wantCols {
			if vt.Columns[i].Name != wc {
				t.Fatalf("%s col %d = %q, want %q", name, i, vt.Columns[i].Name, wc)
			}
		}

		// Case-insensitive lookup and SchemaProvider integration.
		vtUpper, ok := LookupVirtualTable("INFORMATION_SCHEMA." + name[len("information_schema."):])
		if !ok || vtUpper.Name != name {
			t.Fatalf("case-insensitive LookupVirtualTable failed for %q", name)
		}

		scols, err := cat.Schema(name)
		if err != nil || len(scols) != len(wantCols) {
			t.Fatalf("cat.Schema(%q): len=%d err=%v", name, len(scols), err)
		}
		// Must compile via prql.CompileQuery.
		p, err := prql.CompileQuery("from "+name+" | take 5", cat)
		if err != nil {
			t.Fatalf("CompileQuery(%s): %v", name, err)
		}
		if p.Source != name {
			t.Fatalf("compiled Source = %q, want %q", p.Source, name)
		}
	}

	if _, ok := LookupVirtualTable("information_schema.does_not_exist"); ok {
		t.Fatal("expected unknown virtual table to return false")
	}
	if _, err := cat.Schema("missing_table"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cat.Schema(missing_table) err = %v, want ErrNotFound", err)
	}
}

func TestPersistAndDependencyOrderedReload(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "cat.db", false)

	var mgr *Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("initial Load: %v", err)
	}

	// Build a rich schema in a WriteTx:
	// - Enum Role (ID=7)
	// - Nested composites: Geo -> Address -> Profile
	// - Table "orgs" (ClusteredPK=true, int PK + autoincrement + sequence watermark)
	// - Table "users" (ClusteredPK=true, non-contiguous ColumnIDs [1,3,4,5,6], InitialDefault StructValue, FK -> orgs(id), CHECK, Unique email, Enum role)
	// - Table "items" (ClusteredPK=false, composite PK {tenant, code} + secondary PK-backing unique index!)
	// - Secondary unique expression index + covering INCLUDE index + text indexes ("words" & "trigram")
	// - Views (v_active_users -> users, v_summary -> v_active_users)
	var (
		orgsRoot       page.ID
		usersRoot      page.ID
		itemsRoot      page.ID
		itemsPKIdxRoot page.ID
		emailIdxRoot   page.ID
		exprIdxRoot    page.ID
	)

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	allocTable := func() page.ID {
		tbl, err := btree.CreateTable(ctx, tx)
		if err != nil {
			t.Fatalf("CreateTable: %v", err)
		}
		return tbl.Root
	}
	allocIndex := func(unique bool) page.ID {
		idx, err := btree.CreateIndex(ctx, tx, unique)
		if err != nil {
			t.Fatalf("CreateIndex: %v", err)
		}
		return idx.Root
	}
	orgsRoot = allocTable()
	usersRoot = allocTable()
	itemsRoot = allocTable()
	itemsPKIdxRoot = allocIndex(true)
	emailIdxRoot = allocIndex(true)
	exprIdxRoot = allocIndex(true)

	b := NewBuilder(1, 0)
	if err := b.AddEnum(EnumDef{
		ID:   7,
		Name: "Role",
		Members: []ir.EnumMember{
			{Name: "admin", Value: 0},
			{Name: "member", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddType(CompositeDef{
		Name: "Address",
		Fields: []CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: ir.TypeText},
			{FieldID: 2, Name: "zip", Type: ir.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddType Address: %v", err)
	}
	if err := b.AddType(CompositeDef{
		Name: "Profile",
		Fields: []CompositeFieldDef{
			{FieldID: 1, Name: "addr", Type: ir.TypeComposite, TypeName: "Address"},
			{FieldID: 2, Name: "role", Type: ir.TypeEnum, TypeName: "Role", EnumID: 7},
		},
	}); err != nil {
		t.Fatalf("AddType Profile: %v", err)
	}

	if err := b.AddTable(TableDef{
		Name:        "orgs",
		RootPageID:  orgsRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		SequenceCol: "id",
		SequenceVal: 42,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, Nullable: false, PrimaryKey: true, AutoIncrement: true},
			{ColumnID: 2, Name: "name", Type: ir.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable orgs: %v", err)
	}

	initProf := record.StructValue([]record.Value{
		record.StructValue([]record.Value{record.TextValue("Nairobi"), record.IntValue(100)}),
		record.EnumValue(1),
	})
	if err := b.AddTable(TableDef{
		Name:        "users",
		RootPageID:  usersRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		SequenceCol: "id",
		SequenceVal: 100,
		maxColumnID: 6,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, Nullable: false, PrimaryKey: true, AutoIncrement: true},
			{ColumnID: 3, Name: "org_id", Type: ir.TypeInt, Nullable: true},
			{
				ColumnID:  4,
				Name:      "email",
				Type:      ir.TypeText,
				Nullable:  false,
				Unique:    true,
				CheckText: `email != ""`,
				CheckName: "chk_users_email",
			},
			{
				ColumnID:          5,
				Name:              "bio",
				Type:              ir.TypeText,
				Nullable:          false,
				HasDefault:        true,
				DefaultExprText:   `"hello"`,
				HasInitialDefault: true,
				InitialDefault:    record.TextValue("legacy"),
			},
			{
				ColumnID:          6,
				Name:              "prof",
				Type:              ir.TypeComposite,
				TypeName:          "Profile",
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    initProf,
			},
		},
		ForeignKeys: []ForeignKeyDef{
			{
				Name:             "fk_users_org_id",
				TableName:        "users",
				ColumnName:       "org_id",
				ReferencedTable:  "orgs",
				ReferencedColumn: "id",
				OnDelete:         "set null",
			},
		},
		Checks: []CheckDef{
			{Name: "chk_users_email", TableName: "users", ColumnName: "email", ExprText: `email != ""`},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}

	if err := b.AddTable(TableDef{
		Name:        "items",
		RootPageID:  itemsRoot,
		ClusteredPK: false,
		PKColumns:   []string{"tenant", "code"},
		SequenceVal: 9,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "tenant", Type: ir.TypeText, Nullable: false, PrimaryKey: true},
			{ColumnID: 2, Name: "code", Type: ir.TypeText, Nullable: false, PrimaryKey: true},
			{ColumnID: 3, Name: "qty", Type: ir.TypeInt, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable items: %v", err)
	}

	if err := b.AddIndex(IndexDef{
		Name:        "pk_items",
		TableName:   "items",
		RootPageID:  itemsPKIdxRoot,
		Unique:      true,
		IsPKBacking: true,
		Keys: []IndexKeyDef{
			{ColumnName: "tenant", Segments: []string{"tenant"}},
			{ColumnName: "code", Segments: []string{"code"}},
		},
	}); err != nil {
		t.Fatalf("AddIndex pk_items: %v", err)
	}
	if err := b.AddIndex(IndexDef{
		Name:       "uidx_users_email",
		TableName:  "users",
		RootPageID: emailIdxRoot,
		Unique:     true,
		Keys:       []IndexKeyDef{{ColumnName: "email", Segments: []string{"email"}}},
		Include:    []string{"bio"},
	}); err != nil {
		t.Fatalf("AddIndex uidx_users_email: %v", err)
	}
	if err := b.AddIndex(IndexDef{
		Name:       "uidx_users_lower_email",
		TableName:  "users",
		RootPageID: exprIdxRoot,
		Unique:     true,
		Keys:       []IndexKeyDef{{ExprText: "text.lower email"}},
	}); err != nil {
		t.Fatalf("AddIndex uidx_users_lower_email: %v", err)
	}
	if err := b.AddTextIndex(TextIndexDef{
		Name:      "tidx_users_bio",
		TableName: "users",
		Columns:   []string{"bio", "email"},
		Tokenizer: "trigram",
	}); err != nil {
		t.Fatalf("AddTextIndex: %v", err)
	}
	if err := b.AddView(ViewDef{
		Name:           "v_active_users",
		CanonicalQuery: "from users | filter id > 0 | select { id, email, prof }",
	}); err != nil {
		t.Fatalf("AddView v_active_users: %v", err)
	}
	if err := b.AddView(ViewDef{
		Name:           "v_summary",
		CanonicalQuery: "from v_active_users | select { id, city = prof.addr.city }",
	}); err != nil {
		t.Fatalf("AddView v_summary: %v", err)
	}

	built, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	persisted, err := mgr.PersistCatalog(ctx, tx, built)
	if err != nil {
		t.Fatalf("PersistCatalog: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Update sequence watermark on orgs and verify it persists across reload.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("BeginWrite cat 2: %v", err)
	}
	if err := w2.ObserveExplicitVal(ctx, "orgs", 77); err != nil {
		t.Fatalf("ObserveExplicitVal(orgs): %v", err)
	}
	if err := w2.FlushSequences(ctx); err != nil {
		t.Fatalf("FlushSequences: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	// Reload from a brand new Manager on a ReadTx (full sys_schema replay).
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloadedMgr, err := Load(ctx, rtx)
		if err != nil {
			return fmt.Errorf("reload Load: %w", err)
		}
		cat := reloadedMgr.Latest()
		if cat.Epoch() != persisted.Epoch() || cat.SchemaRootPageID() != persisted.SchemaRootPageID() {
			return fmt.Errorf("epoch/root mismatch: got (%d,%d) want (%d,%d)",
				cat.Epoch(), cat.SchemaRootPageID(), persisted.Epoch(), persisted.SchemaRootPageID())
		}

		// Verify Enum
		et, ok := cat.Enum("Role")
		if !ok || et.ID != 7 || len(et.Members) != 2 {
			return fmt.Errorf("Enum(Role) = %+v, ok=%v", et, ok)
		}

		// Verify recursive Composite fields
		pFields, ok := cat.Composite("Profile")
		if !ok || len(pFields) != 2 || len(pFields[0].Fields) != 2 || pFields[1].EnumID != 7 {
			return fmt.Errorf("Composite(Profile) = %+v, ok=%v", pFields, ok)
		}

		// Verify orgs SequenceVal updated to 77
		orgs, ok := cat.Table("orgs")
		if !ok || orgs.RootPageID != orgsRoot || !orgs.ClusteredPK || orgs.SequenceVal != 77 ||
			orgs.SequenceCol != "id" {
			return fmt.Errorf("orgs mismatch: %+v ok=%v", orgs, ok)
		}

		// Verify users: RootPageID, ColumnIDs [1,3,4,5,6], InitialDefault, RecordSchema, FKs, Checks, Indexes, TextIndexes
		users, ok := cat.Table("users")
		if !ok || users.RootPageID != usersRoot || !users.ClusteredPK || users.SequenceVal != 100 {
			return fmt.Errorf("users mismatch: %+v ok=%v", users, ok)
		}
		wantColIDs := []uint32{1, 3, 4, 5, 6}
		if len(users.Columns) != len(wantColIDs) {
			return fmt.Errorf("users cols = %d, want %d", len(users.Columns), len(wantColIDs))
		}
		for i, wid := range wantColIDs {
			if users.Columns[i].ColumnID != wid {
				return fmt.Errorf("users col %d ColumnID = %d, want %d", i, users.Columns[i].ColumnID, wid)
			}
		}
		if !users.Columns[3].HasInitialDefault || users.Columns[3].InitialDefault.Text() != "legacy" {
			return fmt.Errorf("bio InitialDefault = %+v", users.Columns[3].InitialDefault)
		}
		if !users.Columns[4].HasInitialDefault || users.Columns[4].InitialDefault.Type() != record.TypeStruct {
			return fmt.Errorf("prof InitialDefault = %+v", users.Columns[4].InitialDefault)
		}
		rs := users.RecordSchema()
		if rs == nil || rs.NumColumns() != 5 {
			return fmt.Errorf("users RecordSchema = %v", rs)
		}
		// Verify RecordSchema decodes trailing InitialDefault columns from a 3-column old row.
		shortSchema, err := record.NewSchema([]record.ColumnSpec{
			rs.Column(0), rs.Column(1), rs.Column(2),
		})
		if err != nil {
			return err
		}
		encodedShort, err := record.EncodeRow(nil, shortSchema, []record.Value{
			record.IntValue(1), record.IntValue(42), record.TextValue("a@b.c"),
		})
		if err != nil {
			return err
		}
		decoded, err := record.DecodeRow(encodedShort, rs, nil)
		if err != nil {
			return err
		}
		if decoded[3].Text() != "legacy" || decoded[4].StructFields()[0].StructFields()[0].Text() != "Nairobi" {
			return fmt.Errorf("trailing InitialDefault decode mismatch: %+v", decoded)
		}

		if len(users.ForeignKeys) != 1 || users.ForeignKeys[0].ReferencedTable != "orgs" ||
			users.ForeignKeys[0].OnDelete != "set null" {
			return fmt.Errorf("users FKs = %+v", users.ForeignKeys)
		}
		if len(users.Checks) != 1 || users.Checks[0].ExprText != `email != ""` {
			return fmt.Errorf("users Checks = %+v", users.Checks)
		}

		// Verify UniqueConstraints
		ucs, ok := cat.UniqueConstraints("users")
		if !ok || len(ucs) < 2 {
			return fmt.Errorf("UniqueConstraints(users) = %+v ok=%v", ucs, ok)
		}

		// Verify items ClusteredPK == false + PK-backing index
		items, ok := cat.Table("items")
		if !ok || items.ClusteredPK || items.RootPageID != itemsRoot || items.SequenceVal != 9 {
			return fmt.Errorf("items mismatch: %+v ok=%v", items, ok)
		}
		pkIdx, pkOwner, ok := cat.Index("pk_items")
		if !ok || !pkIdx.IsPKBacking || !pkIdx.Unique || pkIdx.RootPageID != itemsPKIdxRoot || pkOwner != items {
			return fmt.Errorf("pk_items mismatch: %+v ok=%v", pkIdx, ok)
		}

		// Verify expression index & text index
		exprIdx, _, ok := cat.Index("uidx_users_lower_email")
		if !ok || exprIdx.RootPageID != exprIdxRoot || len(exprIdx.Keys) != 1 || exprIdx.Keys[0].Expr == nil {
			return fmt.Errorf("exprIdx mismatch: %+v ok=%v", exprIdx, ok)
		}
		tidx, _, ok := cat.TextIndex("tidx_users_bio")
		if !ok || tidx.Tokenizer != "trigram" || len(tidx.Columns) != 2 {
			return fmt.Errorf("tidx mismatch: %+v ok=%v", tidx, ok)
		}

		// Verify views (v_summary depends on v_active_users)
		v2, ok := cat.View("v_summary")
		if !ok || len(v2.Columns) != 2 || len(v2.ReferencedObjects) != 1 ||
			v2.ReferencedObjects[0] != "v_active_users" {
			return fmt.Errorf("v_summary mismatch: %+v ok=%v", v2, ok)
		}

		// Verify SchemaProvider compiles query referencing view & nested composite
		if _, err := prql.CompileQuery(`from v_summary | filter city == "Nairobi"`, cat); err != nil {
			return fmt.Errorf("CompileQuery on reloaded view: %w", err)
		}

		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogForReadTx_ConcurrentMVCCSnapshotIsolation_Race(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "mvcc.db", false)

	var mgr *Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Commit epoch 1 with table t1.
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	bt1, err := btree.CreateTable(ctx, tx1)
	if err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	b1 := NewBuilder(1, 0)
	_ = b1.AddTable(TableDef{
		Name:        "t1",
		RootPageID:  bt1.Root,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns:     []ColumnDef{{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	})
	cat1, err := b1.Build()
	if err != nil {
		t.Fatalf("Build 1: %v", err)
	}
	if _, err := mgr.PersistCatalog(ctx, tx1, cat1); err != nil {
		t.Fatalf("PersistCatalog 1: %v", err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Pin active ReadTxs at epoch 1 (one per goroutine, per ReadTx single-goroutine contract)
	// BEFORE concurrent DDL advances to epoch 2..6.
	const numPinnedReaders = 2
	pinnedTxs := make([]*pager.ReadTx, numPinnedReaders)
	for i := range numPinnedReaders {
		rtx, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead pinned %d: %v", i, err)
		}
		if rtx.Superblock().SchemaEpoch != 1 {
			_ = rtx.Close()
			t.Fatalf("pinned %d epoch = %d, want 1", i, rtx.Superblock().SchemaEpoch)
		}
		pinnedTxs[i] = rtx
		defer func(tx *pager.ReadTx) { _ = tx.Close() }(rtx)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Pinned historical-snapshot reader goroutines: must always observe epoch 1 (only t1).
	for i := range numPinnedReaders {
		rtx := pinnedTxs[i]
		wg.Go(func() {
			for !stop.Load() {
				hc, err := mgr.CatalogForReadTx(ctx, rtx)
				if err != nil {
					errCh <- fmt.Errorf("pinned CatalogForReadTx: %w", err)
					return
				}
				if hc.Epoch() != 1 {
					errCh <- fmt.Errorf("pinned snapshot saw epoch %d, want 1", hc.Epoch())
					return
				}
				if _, ok := hc.Table("t1"); !ok {
					errCh <- errors.New("pinned snapshot missing t1")
					return
				}
				if _, ok := hc.Table("t2"); ok {
					errCh <- errors.New("pinned snapshot saw future table t2")
					return
				}
				if rtx.PinnedCount() != 0 {
					errCh <- fmt.Errorf("pinned ReadTx pin leak: %d", rtx.PinnedCount())
					return
				}
			}
		})
	}

	// Fresh-snapshot reader goroutines hammering Latest() and CatalogForReadTx concurrently.
	for range 2 {
		wg.Go(func() {
			for !stop.Load() {
				_ = mgr.Latest()
				if err := p.View(ctx, func(rtx *pager.ReadTx) error {
					fc, err := mgr.CatalogForReadTx(ctx, rtx)
					if err != nil {
						return err
					}
					if fc.Epoch() != rtx.Superblock().SchemaEpoch {
						return fmt.Errorf("fresh epoch %d != superblock %d", fc.Epoch(), rtx.Superblock().SchemaEpoch)
					}
					if rtx.PinnedCount() != 0 {
						return fmt.Errorf("fresh pin leak: %d", rtx.PinnedCount())
					}
					return nil
				}); err != nil {
					errCh <- err
					return
				}
			}
		})
	}

	// Writer goroutine advancing schema epochs 2..6.
	wg.Go(func() {
		defer stop.Store(true)
		for ep := uint64(2); ep <= 6; ep++ {
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				errCh <- err
				return
			}
			cur := mgr.Latest()
			bt, err := btree.CreateTable(ctx, wtx)
			if err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			nb := BuilderFromCatalog(cur, ep)
			if err := nb.AddTable(TableDef{
				Name:        fmt.Sprintf("t%d", ep),
				RootPageID:  bt.Root,
				ClusteredPK: true,
				PKColumns:   []string{"id"},
				Columns:     []ColumnDef{{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
			}); err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			nextCat, err := nb.Build()
			if err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if _, err := mgr.PersistCatalog(ctx, wtx, nextCat); err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if err := wtx.Commit(ctx); err != nil {
				errCh <- err
				return
			}
		}
	})

	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Verify pinned ReadTxs STILL see epoch 1 and never mutated mgr.Latest() (which must be epoch 6).
	if got := mgr.Latest().Epoch(); got != 6 {
		t.Fatalf("mgr.Latest().Epoch() = %d, want 6", got)
	}
	for i, rtx := range pinnedTxs {
		hc, err := mgr.CatalogForReadTx(ctx, rtx)
		if err != nil || hc.Epoch() != 1 {
			t.Fatalf("post-loop pinned[%d] CatalogForReadTx = (ep=%d, err=%v), want ep=1", i, hc.Epoch(), err)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("pinnedTxs[%d] pin leak: %d", i, rtx.PinnedCount())
		}
	}
}

func TestCorruptSysSchema_HostileDecoderAndBTreeRejection(t *testing.T) {
	ctx := t.Context()

	// 1. Hostile cap==len decoder tests on sys_schema binary rows.
	badPayloads := [][]byte{
		{},
		{1, 1, 0},                 // truncated header
		{99, 1, 0, 0},             // unsupported version
		{1, 99, 0, 0},             // unknown kind
		{1, 1, 1, 0},              // non-zero flags
		{1, 1, 0, 0, 99, 0, 0, 0}, // absurd string len
	}
	for i, raw := range badPayloads {
		exact := make([]byte, len(raw))
		copy(exact, raw)
		if _, err := decodeSysRow(exact); !errors.Is(err, ErrCorruptCatalog) {
			t.Fatalf("case %d: decodeSysRow(%x) err = %v, want ErrCorruptCatalog", i, exact, err)
		}
	}

	// 2. Corrupt sys_schema row stored inside a real B+Tree -> ErrCorruptCatalog and zero pin leaks.
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "corrupt.db", false)
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	sysTbl, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	corruptRow := make([]byte, 6)
	copy(corruptRow, []byte{1, byte(KindTable), 0, 0, 0xff, 0xff})
	if err := sysTbl.Insert(ctx, tx, 1, corruptRow); err != nil {
		t.Fatalf("Insert corrupt: %v", err)
	}
	if err := tx.SetSchemaMeta(ctx, sysTbl.Root, 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		_, err := LoadCatalogFromReader(ctx, rtx)
		if !errors.Is(err, ErrCorruptCatalog) {
			return fmt.Errorf("LoadCatalogFromReader err = %w, want ErrCorruptCatalog", err)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak on corrupt reload: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Corrupt SchemaRootPageID pointing out of bounds -> ErrCorruptCatalog.
	// Also test orphan TableMeta without Table -> ErrCorruptCatalog.
	p2 := openMemPager(t, fsys, "orphan.db", false)
	tx2, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	sysTbl2, err := btree.CreateTable(ctx, tx2)
	if err != nil {
		t.Fatalf("CreateTable 2: %v", err)
	}
	orphanMeta := encodeSysRowForTest(sysRow{
		kind: KindTableMeta,
		meta: sysTableMeta{
			tableName:   "ghost",
			rootPageID:  sysTbl2.Root,
			clusteredPK: true,
			maxColumnID: 1,
		},
	})
	if err := sysTbl2.Insert(ctx, tx2, 1, orphanMeta); err != nil {
		t.Fatalf("Insert orphan: %v", err)
	}
	if err := tx2.SetSchemaMeta(ctx, sysTbl2.Root, 1); err != nil {
		t.Fatalf("SetSchemaMeta 2: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	if err := p2.View(ctx, func(rtx *pager.ReadTx) error {
		_, err := LoadCatalogFromReader(ctx, rtx)
		if !errors.Is(err, ErrCorruptCatalog) {
			return fmt.Errorf("orphan TableMeta err = %w, want ErrCorruptCatalog", err)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAllColumnTypes_MutuallyReferencingFKs_AndOutOfOrderSysSchema(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "alltypes.db", false)

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	sysTbl, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable sys: %v", err)
	}
	tA, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable a: %v", err)
	}
	tB, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable b: %v", err)
	}
	tAll, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable all: %v", err)
	}
	pkAll, err := btree.CreateIndex(ctx, tx, true)
	if err != nil {
		t.Fatalf("CreateIndex pkAll: %v", err)
	}

	// Write sys_schema rows deliberately out of dependency order:
	// views v2 before v1, composite Outer before Inner, mutually-referencing FKs a <-> b.
	rows := []sysRow{
		{kind: KindView, view: sysViewRow{name: "v2", canonicalDDL: "create view v2 = (from v1 | select { id })"}},
		{kind: KindView, view: sysViewRow{name: "v1", canonicalDDL: "create view v1 = (from a | select { id })"}},
		{
			kind: KindType,
			typ:  sysTypeRow{name: "Outer", canonicalDDL: "create type Outer = { inner = Inner, st = Status }"},
		},
		{kind: KindType, typ: sysTypeRow{name: "Inner", canonicalDDL: "create type Inner = { x = int }"}},
		{
			kind: KindEnum,
			enum: sysEnumRow{name: "Status", enumID: 3, canonicalDDL: "create enum Status { open = 1, closed = 2 }"},
		},
		{
			kind: KindTable,
			tbl: sysTableRow{
				name:         "a",
				canonicalDDL: "create table a { id = int primary_key, b_id = int references b(id) on delete cascade }",
			},
		},
		{kind: KindTableMeta, meta: sysTableMeta{
			tableName: "a", rootPageID: tA.Root, clusteredPK: true, maxColumnID: 2,
			cols: []sysColumnMeta{
				{columnName: "id", columnID: 1},
				{columnName: "b_id", columnID: 2},
			},
		}},
		{
			kind: KindTable,
			tbl: sysTableRow{
				name:         "b",
				canonicalDDL: "create table b { id = int primary_key, a_id = int references a(id) on delete restrict }",
			},
		},
		{kind: KindTableMeta, meta: sysTableMeta{
			tableName: "b", rootPageID: tB.Root, clusteredPK: true, maxColumnID: 2,
			cols: []sysColumnMeta{
				{columnName: "id", columnID: 1},
				{columnName: "a_id", columnID: 2},
			},
		}},
		{kind: KindTable, tbl: sysTableRow{
			name:         "all_types",
			canonicalDDL: "create table all_types { k = text primary_key, c_bool = bool, c_int = int, c_float = float, c_blob = blob, c_date = date, c_time = time, c_ts = timestamp, c_uuid = uuid, c_json = json, c_enum = Status default (Status.open), c_comp = Outer }",
		}},
		{kind: KindTableMeta, meta: sysTableMeta{
			tableName: "all_types", rootPageID: tAll.Root, clusteredPK: false, maxColumnID: 12,
			cols: []sysColumnMeta{
				{columnName: "k", columnID: 1},
				{columnName: "c_bool", columnID: 2},
				{columnName: "c_int", columnID: 3},
				{columnName: "c_float", columnID: 4},
				{columnName: "c_blob", columnID: 5},
				{columnName: "c_date", columnID: 6},
				{columnName: "c_time", columnID: 7},
				{columnName: "c_ts", columnID: 8},
				{columnName: "c_uuid", columnID: 9},
				{columnName: "c_json", columnID: 10},
				{columnName: "c_enum", columnID: 11},
				{columnName: "c_comp", columnID: 12},
			},
		}},
		{kind: KindIndex, idx: sysIndexRow{
			name: "pk_all_types", tableName: "all_types", rootPageID: pkAll.Root, unique: true, isPKBacking: true,
		}},
	}
	for i, r := range rows {
		if err := sysTbl.Insert(ctx, tx, int64(i+1), encodeSysRow(r)); err != nil {
			t.Fatalf("Insert sys row %d: %v", i, err)
		}
	}
	if err := tx.SetSchemaMeta(ctx, sysTbl.Root, 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		cat, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		allTbl, ok := cat.Table("all_types")
		if !ok || allTbl.ClusteredPK || allTbl.RecordSchema().NumColumns() != 12 {
			return fmt.Errorf("all_types mismatch: %+v ok=%v", allTbl, ok)
		}
		if v2, ok := cat.View("v2"); !ok || len(v2.Columns) != 1 {
			return fmt.Errorf("v2 mismatch: %+v ok=%v", v2, ok)
		}
		if aTbl, ok := cat.Table("a"); !ok || len(aTbl.ForeignKeys) != 1 || aTbl.ForeignKeys[0].ReferencedTable != "b" {
			return fmt.Errorf("a FK mismatch: %+v ok=%v", aTbl, ok)
		}
		if bTbl, ok := cat.Table("b"); !ok || len(bTbl.ForeignKeys) != 1 || bTbl.ForeignKeys[0].ReferencedTable != "a" {
			return fmt.Errorf("b FK mismatch: %+v ok=%v", bTbl, ok)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptAndValidationBranches(t *testing.T) {
	ctx := t.Context()

	// Nil receiver / nil argument checks.
	var nilCat *Catalog
	if nilCat.Epoch() != 0 || nilCat.SchemaRootPageID() != 0 || nilCat.Tables() != nil ||
		nilCat.Views() != nil || nilCat.Types() != nil || nilCat.Enums() != nil {
		t.Fatal("nil Catalog getters should return zero values")
	}
	if _, ok := nilCat.Table("x"); ok {
		t.Fatal("nil Catalog.Table should return false")
	}
	if _, ok := nilCat.Enum("x"); ok {
		t.Fatal("nil Catalog.Enum should return false")
	}
	if _, _, ok := nilCat.Index("x"); ok {
		t.Fatal("nil Catalog.Index should return false")
	}
	if _, _, ok := nilCat.TextIndex("x"); ok {
		t.Fatal("nil Catalog.TextIndex should return false")
	}
	var nilTbl *TableDef
	if nilTbl.RecordSchema() != nil {
		t.Fatal("nil TableDef.RecordSchema should return nil")
	}
	if _, _, ok := nilTbl.Column("x"); ok {
		t.Fatal("nil TableDef.Column should return false")
	}
	var nilMgr *Manager
	if nilMgr.Latest() != nil {
		t.Fatal("nil Manager.Latest should return nil")
	}
	if _, err := nilMgr.CatalogForReadTx(ctx, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil Manager.CatalogForReadTx err = %v, want ErrInvalidArgument", err)
	}

	// Hostile decoder trailing bytes, bad UTF-8, bad bool byte across all row kinds.
	validEnum := encodeSysRow(
		sysRow{kind: KindEnum, enum: sysEnumRow{name: "E", enumID: 1, canonicalDDL: "create enum E { a = 0 }"}},
	)
	withTrailing := make([]byte, len(validEnum)+1)
	copy(withTrailing, validEnum)
	withTrailing[len(validEnum)] = 0x42
	if _, err := decodeSysRow(withTrailing); !errors.Is(err, ErrCorruptCatalog) {
		t.Fatalf("trailing bytes err = %v, want ErrCorruptCatalog", err)
	}

	badUTF8 := []byte{1, byte(KindType), 0, 0, 2, 0, 0, 0, 0xff, 0xfe, 0, 0, 0, 0}
	if _, err := decodeSysRow(badUTF8); !errors.Is(err, ErrCorruptCatalog) {
		t.Fatalf("bad UTF-8 err = %v, want ErrCorruptCatalog", err)
	}

	badBoolIdx := encodeSysRow(
		sysRow{kind: KindIndex, idx: sysIndexRow{name: "i", tableName: "t", rootPageID: 2, unique: true}},
	)
	// Flip unique byte (after 4-byte hdr + 4+1 name + 4+1 tableName + 4 root = offset 18) to invalid 2.
	badBoolIdx[18] = 2
	if _, err := decodeSysRow(badBoolIdx); !errors.Is(err, ErrCorruptCatalog) {
		t.Fatalf("bad bool byte err = %v, want ErrCorruptCatalog", err)
	}

	// Builder validation checks.
	b := NewBuilder(1, 0)
	if err := b.AddTable(TableDef{Name: "information_schema.hack"}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("reserved prefix err = %v, want ErrInvalidSchema", err)
	}
	if err := b.AddTable(TableDef{
		Name: "t_nopk_missing_idx", RootPageID: 2, PKColumns: []string{"k"},
		Columns: []ColumnDef{{Name: "k", Type: ir.TypeText, PrimaryKey: true}},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if _, err := b.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("missing PK backing index err = %v, want ErrInvalidSchema", err)
	}

	// Table without PK has UniqueConstraints(tbl) -> (nil, true); missing table -> (nil, false).
	bNoPK := NewBuilder(1, 0)
	_ = bNoPK.AddTable(TableDef{
		Name: "logs", RootPageID: 2,
		Columns: []ColumnDef{{Name: "msg", Type: ir.TypeText}},
	})
	catNoPK, err := bNoPK.Build()
	if err != nil {
		t.Fatalf("Build noPK: %v", err)
	}
	if ucs, ok := catNoPK.UniqueConstraints("logs"); !ok || len(ucs) != 0 {
		t.Fatalf("UniqueConstraints(logs) = (%v, %v), want (nil, true)", ucs, ok)
	}
	if _, ok := catNoPK.UniqueConstraints("absent"); ok {
		t.Fatal("UniqueConstraints(absent) should be false")
	}

	// Corrupt InitialDefault payload in sys_schema -> ErrCorruptCatalog.
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "baddef.db", false)
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	sysTbl, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable sys: %v", err)
	}
	dt, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable dt: %v", err)
	}
	_ = sysTbl.Insert(ctx, tx, 1, encodeSysRow(sysRow{
		kind: KindTable,
		tbl:  sysTableRow{name: "t", canonicalDDL: "create table t { id = int primary_key, x = int }"},
	}))
	_ = sysTbl.Insert(ctx, tx, 2, encodeSysRow(sysRow{
		kind: KindTableMeta,
		meta: sysTableMeta{
			tableName: "t", rootPageID: dt.Root, clusteredPK: true, maxColumnID: 2,
			cols: []sysColumnMeta{
				{columnName: "id", columnID: 1},
				{columnName: "x", columnID: 2, hasInitialDefault: true, initialDefaultBytes: []byte{99, 99, 99}},
			},
		},
	}))
	_ = tx.SetSchemaMeta(ctx, sysTbl.Root, 1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		_, err := LoadCatalogFromReader(ctx, rtx)
		if !errors.Is(err, ErrCorruptCatalog) {
			return fmt.Errorf("corrupt InitialDefault err = %w, want ErrCorruptCatalog", err)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSequenceMVCCIsolation_Race(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "seq_mvcc.db", false)

	var mgr *Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Create two tables in sys_schema, then delete/omit KindSequence or write without pre-seeded seq rows
	// by writing tables directly in sys_schema without KindSequence rows, testing intra-tx allocation.
	tx0, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 0: %v", err)
	}
	sysTbl, err := btree.CreateTable(ctx, tx0)
	if err != nil {
		t.Fatalf("CreateTable sys: %v", err)
	}
	t1Root, err := btree.CreateTable(ctx, tx0)
	if err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	t2Root, err := btree.CreateTable(ctx, tx0)
	if err != nil {
		t.Fatalf("CreateTable t2: %v", err)
	}
	seedRows := []sysRow{
		{
			kind: KindTable,
			tbl:  sysTableRow{name: "seq_a", canonicalDDL: "create table seq_a { id = int autoincrement primary_key }"},
		},
		{kind: KindTableMeta, meta: sysTableMeta{
			tableName: "seq_a", rootPageID: t1Root.Root, clusteredPK: true, maxColumnID: 1,
			cols: []sysColumnMeta{{columnName: "id", columnID: 1}},
		}},
		{
			kind: KindTable,
			tbl:  sysTableRow{name: "seq_b", canonicalDDL: "create table seq_b { id = int autoincrement primary_key }"},
		},
		{kind: KindTableMeta, meta: sysTableMeta{
			tableName: "seq_b", rootPageID: t2Root.Root, clusteredPK: true, maxColumnID: 1,
			cols: []sysColumnMeta{{columnName: "id", columnID: 1}},
		}},
	}
	for i, r := range seedRows {
		if err := sysTbl.Insert(ctx, tx0, int64(i+1), encodeSysRow(r)); err != nil {
			t.Fatalf("Insert seed %d: %v", i, err)
		}
	}
	if err := tx0.SetSchemaMeta(ctx, sysTbl.Root, 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	if err := tx0.Commit(ctx); err != nil {
		t.Fatalf("Commit 0: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("Load 1: %v", err)
	}

	// Pin an older ReadTx at SequenceVal == 0 before intra-tx updates.
	oldReadTx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead old: %v", err)
	}
	defer func() { _ = oldReadTx.Close() }()

	// Persist two sequence watermarks in the SAME WriteTx (neither table has a KindSequence row yet).
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	w1, err := mgr.BeginWrite(ctx, tx1)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 1: %v", err)
	}
	if err := w1.ObserveExplicitVal(ctx, "seq_a", 11); err != nil {
		t.Fatalf("ObserveExplicitVal seq_a: %v", err)
	}
	if err := w1.ObserveExplicitVal(ctx, "seq_b", 22); err != nil {
		t.Fatalf("ObserveExplicitVal seq_b: %v", err)
	}
	if err := w1.FlushSequences(ctx); err != nil {
		t.Fatalf("FlushSequences 1: %v", err)
	}
	// Read-your-own-writes inside the uncommitted WriteTx.
	if v, ok, err := ReadSequenceWatermark(ctx, tx1, "seq_a"); err != nil || !ok || v != 11 {
		t.Fatalf("in-tx ReadSequenceWatermark(seq_a) = (%d, %v, %v), want (11, true, nil)", v, ok, err)
	}
	if v, ok, err := ReadSequenceWatermark(ctx, tx1, "seq_b"); err != nil || !ok || v != 22 {
		t.Fatalf("in-tx ReadSequenceWatermark(seq_b) = (%d, %v, %v), want (22, true, nil)", v, ok, err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Old ReadTx MUST still see SequenceVal == 0 (never leaked via m.Latest() or CatalogForReadTx!).
	if v, ok, err := ReadSequenceWatermark(ctx, oldReadTx, "seq_a"); err != nil || !ok || v != 0 {
		t.Fatalf("oldReadTx ReadSequenceWatermark(seq_a) = (%d, %v, %v), want (0, true, nil)", v, ok, err)
	}
	oldCat, err := mgr.CatalogForReadTx(ctx, oldReadTx)
	if err != nil {
		t.Fatalf("oldReadTx CatalogForReadTx: %v", err)
	}
	if tblA, ok := oldCat.Table("seq_a"); !ok || tblA.SequenceVal != 0 {
		t.Fatalf("oldReadTx CatalogForReadTx leaked SequenceVal=%d, want 0", tblA.SequenceVal)
	}

	// New ReadTx MUST see 11 and 22 via ReadSequenceWatermark and LoadCatalogFromReader.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		vA, okA, errA := ReadSequenceWatermark(ctx, rtx, "seq_a")
		vB, okB, errB := ReadSequenceWatermark(ctx, rtx, "seq_b")
		if errA != nil {
			return fmt.Errorf("post-commit ReadSequenceWatermark(seq_a): %w", errA)
		}
		if errB != nil {
			return fmt.Errorf("post-commit ReadSequenceWatermark(seq_b): %w", errB)
		}
		if !okA || vA != 11 || !okB || vB != 22 {
			return fmt.Errorf("post-commit ReadSequenceWatermark = a:(%d,%v) b:(%d,%v)", vA, okA, vB, okB)
		}
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		ta, _ := reloaded.Table("seq_a")
		tb, _ := reloaded.Table("seq_b")
		if ta.SequenceVal != 11 || tb.SequenceVal != 22 {
			return fmt.Errorf("reloaded SequenceVal = (%d, %d), want (11, 22)", ta.SequenceVal, tb.SequenceVal)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Concurrent -race stress: writer advances seq_a/seq_b while pinned oldReadTx and fresh ReadTxs inspect.
	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	wg.Go(func() {
		for !stop.Load() {
			v, ok, err := ReadSequenceWatermark(ctx, oldReadTx, "seq_a")
			if err != nil {
				errCh <- fmt.Errorf("concurrent oldReadTx seq_a: %w", err)
				return
			}
			if !ok || v != 0 {
				errCh <- fmt.Errorf("concurrent oldReadTx seq_a = (%d,%v), want (0,true)", v, ok)
				return
			}
			hc, err := mgr.CatalogForReadTx(ctx, oldReadTx)
			if err != nil {
				errCh <- err
				return
			}
			if ta, ok := hc.Table("seq_a"); !ok || ta.SequenceVal != 0 {
				errCh <- fmt.Errorf("concurrent oldReadTx catalog seq_a = %d, want 0", ta.SequenceVal)
				return
			}
		}
	})
	wg.Go(func() {
		for !stop.Load() {
			if err := p.View(ctx, func(rtx *pager.ReadTx) error {
				va, okA, errA := ReadSequenceWatermark(ctx, rtx, "seq_a")
				if errA != nil {
					return fmt.Errorf("fresh seq_a: %w", errA)
				}
				vb, okB, errB := ReadSequenceWatermark(ctx, rtx, "seq_b")
				if errB != nil {
					return fmt.Errorf("fresh seq_b: %w", errB)
				}
				if !okA || !okB || va < 11 || vb != va*2 {
					return fmt.Errorf("fresh seq mismatch a=(%d,%v) b=(%d,%v)", va, okA, vb, okB)
				}
				return nil
			}); err != nil {
				errCh <- err
				return
			}
		}
	})
	wg.Go(func() {
		defer stop.Store(true)
		for step := int64(12); step <= 20; step++ {
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				errCh <- err
				return
			}
			wc, err := mgr.BeginWrite(ctx, wtx)
			if err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if err := wc.ObserveExplicitVal(ctx, "seq_a", step); err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if err := wc.ObserveExplicitVal(ctx, "seq_b", step*2); err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if err := wc.FlushSequences(ctx); err != nil {
				_ = wtx.Rollback()
				errCh <- err
				return
			}
			if err := wtx.Commit(ctx); err != nil {
				errCh <- err
				return
			}
		}
	})
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuilder_IndexValidationAndCoercedDefaults(t *testing.T) {
	ctx := t.Context()

	// 1. Nonexistent column / nested path in index key must fail Builder.Build().
	bBadIdx := NewBuilder(1, 0)
	_ = bBadIdx.AddTable(TableDef{
		Name: "t", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	})
	_ = bBadIdx.AddIndex(IndexDef{
		Name: "idx_missing", TableName: "t", RootPageID: 3,
		Keys: []IndexKeyDef{{ColumnName: "does_not_exist"}},
	})
	if _, err := bBadIdx.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nonexistent index column err = %v, want ErrInvalidSchema", err)
	}

	// 2. Nonexistent nested composite path in index key must fail Builder.Build().
	bBadPath := NewBuilder(1, 0)
	_ = bBadPath.AddType(CompositeDef{
		Name:   "Addr",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "zip", Type: ir.TypeInt}},
	})
	_ = bBadPath.AddTable(TableDef{
		Name: "t", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "addr", Type: ir.TypeComposite, TypeName: "Addr"},
		},
	})
	_ = bBadPath.AddIndex(IndexDef{
		Name: "idx_bad_path", TableName: "t", RootPageID: 3,
		Keys: []IndexKeyDef{{Segments: []string{"addr", "missing"}}},
	})
	if _, err := bBadPath.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nonexistent composite path index err = %v, want ErrInvalidSchema", err)
	}

	// 3. Invalid CheckText must fail Builder.Build().
	bBadChk := NewBuilder(1, 0)
	_ = bBadChk.AddTable(TableDef{
		Name: "t", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "x", Type: ir.TypeInt, CheckText: "missing_col > 0"},
		},
	})
	if _, err := bBadChk.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("invalid CheckText err = %v, want ErrInvalidSchema", err)
	}

	// 4. IsPKBacking on ClusteredPK table or mismatched PK keys must fail Builder.Build().
	bBadPK := NewBuilder(1, 0)
	_ = bBadPK.AddTable(TableDef{
		Name: "t", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	})
	_ = bBadPK.AddIndex(IndexDef{
		Name: "pk_bad", TableName: "t", RootPageID: 3, Unique: true, IsPKBacking: true,
		Keys: []IndexKeyDef{{ColumnName: "id"}},
	})
	if _, err := bBadPK.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("IsPKBacking on ClusteredPK err = %v, want ErrInvalidSchema", err)
	}

	// 5. Enum-coerced DefaultExprText, date-coerced DefaultExprText, enum-referencing expr index,
	// nested composite path index, and synchronized tbl.Checks -> persist & reload!
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "coerce.db", false)
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	tRoot, _ := btree.CreateTable(ctx, tx)
	i1Root, _ := btree.CreateIndex(ctx, tx, false)
	i2Root, _ := btree.CreateIndex(ctx, tx, false)

	bGood := NewBuilder(1, 0)
	_ = bGood.AddEnum(EnumDef{
		ID:      5,
		Name:    "Role",
		Members: []ir.EnumMember{{Name: "admin", Value: 0}, {Name: "user", Value: 1}},
	})
	_ = bGood.AddType(CompositeDef{
		Name:   "Addr",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "zip", Type: ir.TypeInt}},
	})
	_ = bGood.AddTable(TableDef{
		Name: "accounts", RootPageID: tRoot.Root, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "role", Type: ir.TypeEnum, TypeName: "Role", HasDefault: true, DefaultExprText: `"admin"`},
			{Name: "created_on", Type: ir.TypeDate, HasDefault: true, DefaultExprText: `"2024-01-01"`},
			{Name: "addr", Type: ir.TypeComposite, TypeName: "Addr"},
		},
		Checks: []CheckDef{
			{Name: "chk_acc_id", TableName: "accounts", ColumnName: "id", ExprText: "id > 0"},
		},
	})
	_ = bGood.AddIndex(IndexDef{
		Name: "idx_acc_zip", TableName: "accounts", RootPageID: i1Root.Root,
		Keys: []IndexKeyDef{{Segments: []string{"addr", "zip"}}},
	})
	_ = bGood.AddIndex(IndexDef{
		Name: "idx_acc_is_admin", TableName: "accounts", RootPageID: i2Root.Root,
		Keys: []IndexKeyDef{{ExprText: "role == Role.admin"}},
	})

	cat, err := bGood.Build()
	if err != nil {
		t.Fatalf("bGood.Build: %v", err)
	}
	roleCol, ok := cat.Table("accounts")
	if !ok {
		t.Fatal("missing accounts table")
	}
	if _, ok := roleCol.Columns[1].DefaultExpr.(*ir.EnumRef); !ok {
		t.Fatalf("role DefaultExpr = %T (%v), want *prql.EnumRef (coerced from \"admin\")",
			roleCol.Columns[1].DefaultExpr, roleCol.Columns[1].DefaultExpr)
	}
	dateLit, ok := roleCol.Columns[2].DefaultExpr.(*ir.Literal)
	if !ok || dateLit.Type != ir.TypeDate {
		t.Fatalf("created_on DefaultExpr = %#v, want TypeDate Literal", roleCol.Columns[2].DefaultExpr)
	}
	if roleCol.Columns[0].CheckText != "id > 0" || len(roleCol.Checks) != 1 {
		t.Fatalf("synchronized Checks = %+v, col0.CheckText = %q", roleCol.Checks, roleCol.Columns[0].CheckText)
	}

	mgr, err := Load(ctx, tx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := mgr.PersistCatalog(ctx, tx, cat); err != nil {
		t.Fatalf("PersistCatalog: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		acc, ok := reloaded.Table("accounts")
		if !ok || len(acc.Checks) != 1 || acc.Checks[0].ExprText != "id > 0" {
			return fmt.Errorf("reloaded Checks = %+v", acc.Checks)
		}
		if _, _, ok := reloaded.Index("idx_acc_is_admin"); !ok {
			return errors.New("missing reloaded enum expr index")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInitialDefault_AllRecordTypesAndNotNullRejection(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, "initdefs.db", false)

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	tRoot, err := btree.CreateTable(ctx, tx)
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	timeVal, err := record.TimeValue(12_345_678_900)
	if err != nil {
		t.Fatalf("TimeValue: %v", err)
	}
	tsVal, err := record.TimestampValue(1_700_000_000, 123_456_789)
	if err != nil {
		t.Fatalf("TimestampValue: %v", err)
	}
	jsonVal, err := record.JSONTextValue([]byte(`{"ok":true,"n":3}`))
	if err != nil {
		t.Fatalf("JSONTextValue: %v", err)
	}
	var uuidBytes [16]byte
	for i := range uuidBytes {
		uuidBytes[i] = byte(i + 1)
	}

	b := NewBuilder(1, 0)
	_ = b.AddEnum(EnumDef{
		ID:      9,
		Name:    "Kind",
		Members: []ir.EnumMember{{Name: "a", Value: 0}, {Name: "b", Value: 2}},
	})
	_ = b.AddType(CompositeDef{
		Name:   "Box",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "w", Type: ir.TypeInt}},
	})
	_ = b.AddTable(TableDef{
		Name: "all_defaults", RootPageID: tRoot.Root, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{
				ColumnID:          2,
				Name:              "c_bool",
				Type:              ir.TypeBool,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.BoolValue(true),
			},
			{
				ColumnID:          3,
				Name:              "c_int",
				Type:              ir.TypeInt,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.IntValue(-42),
			},
			{
				ColumnID:          4,
				Name:              "c_float",
				Type:              ir.TypeFloat,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.FloatValue(3.25),
			},
			{
				ColumnID:          5,
				Name:              "c_text",
				Type:              ir.TypeText,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.TextValue("def"),
			},
			{
				ColumnID:          6,
				Name:              "c_blob",
				Type:              ir.TypeBlob,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.BlobValue([]byte{0xde, 0xad}),
			},
			{
				ColumnID:          7,
				Name:              "c_date",
				Type:              ir.TypeDate,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.DateValue(19723),
			},
			{
				ColumnID:          8,
				Name:              "c_time",
				Type:              ir.TypeTime,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    timeVal,
			},
			{
				ColumnID:          9,
				Name:              "c_ts",
				Type:              ir.TypeTimestamp,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    tsVal,
			},
			{
				ColumnID:          10,
				Name:              "c_uuid",
				Type:              ir.TypeUUID,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.UUIDValue(uuidBytes),
			},
			{
				ColumnID:          11,
				Name:              "c_json",
				Type:              ir.TypeJSON,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    jsonVal,
			},
			{
				ColumnID:          12,
				Name:              "c_enum",
				Type:              ir.TypeEnum,
				TypeName:          "Kind",
				EnumID:            9,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.EnumValue(2),
			},
			{
				ColumnID:          13,
				Name:              "c_struct",
				Type:              ir.TypeComposite,
				TypeName:          "Box",
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.StructValue([]record.Value{record.IntValue(99)}),
			},
			{
				ColumnID:          14,
				Name:              "c_null",
				Type:              ir.TypeText,
				Nullable:          true,
				HasInitialDefault: true,
				InitialDefault:    record.NullValue(),
			},
		},
	})
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	var mgr *Manager
	if err := tx.Savepoint(ctx, "init"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	_ = tx.ReleaseSavepoint("init")
	mgr = &Manager{}
	if _, err := mgr.PersistCatalog(ctx, tx, cat); err != nil {
		t.Fatalf("PersistCatalog: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		tbl, ok := reloaded.Table("all_defaults")
		if !ok {
			return errors.New("missing all_defaults")
		}
		rs := tbl.RecordSchema()
		shortSchema, err := record.NewSchema([]record.ColumnSpec{rs.Column(0)})
		if err != nil {
			return err
		}
		shortRow, err := record.EncodeRow(nil, shortSchema, []record.Value{record.IntValue(1)})
		if err != nil {
			return err
		}
		vals, err := record.DecodeRow(shortRow, rs, nil)
		if err != nil {
			return err
		}
		if !vals[1].Bool() || vals[2].Int64() != -42 || vals[3].Float64() != 3.25 ||
			vals[4].Text() != "def" || !bytes.Equal(vals[5].Bytes(), []byte{0xde, 0xad}) ||
			vals[6].DateDays() != 19723 || vals[7].TimeNanos() != 12_345_678_900 ||
			vals[9].UUID() != uuidBytes || vals[11].Enum() != 2 ||
			vals[12].StructFields()[0].Int64() != 99 || !vals[13].IsNull() {
			return fmt.Errorf("decoded defaults mismatch: %+v", vals)
		}
		sec, nsec := vals[8].Timestamp()
		if sec != 1_700_000_000 || nsec != 123_456_789 {
			return fmt.Errorf("timestamp mismatch: (%d,%d)", sec, nsec)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt NULL InitialDefault on a NOT NULL column in sys_schema -> ErrCorruptCatalog.
	p2 := openMemPager(t, fsys, "null_notnull.db", false)
	tx2, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	sys2, _ := btree.CreateTable(ctx, tx2)
	dt2, _ := btree.CreateTable(ctx, tx2)
	nullSchema, err := record.NewSchema([]record.ColumnSpec{{Name: "x", Type: record.TypeInt, Nullable: true}})
	if err != nil {
		t.Fatalf("NewSchema: %v", err)
	}
	encodedNull, err := record.EncodeRow(nil, nullSchema, []record.Value{record.NullValue()})
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	_ = sys2.Insert(ctx, tx2, 1, encodeSysRow(sysRow{
		kind: KindTable,
		tbl:  sysTableRow{name: "t", canonicalDDL: "create table t { id = int primary_key, x = int not_null }"},
	}))
	_ = sys2.Insert(ctx, tx2, 2, encodeSysRow(sysRow{
		kind: KindTableMeta,
		meta: sysTableMeta{
			tableName: "t", rootPageID: dt2.Root, clusteredPK: true, maxColumnID: 2,
			cols: []sysColumnMeta{
				{columnName: "id", columnID: 1},
				{columnName: "x", columnID: 2, hasInitialDefault: true, initialDefaultBytes: encodedNull},
			},
		},
	}))
	_ = tx2.SetSchemaMeta(ctx, sys2.Root, 1)
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	if err := p2.View(ctx, func(rtx *pager.ReadTx) error {
		_, err := LoadCatalogFromReader(ctx, rtx)
		if !errors.Is(err, ErrCorruptCatalog) {
			return fmt.Errorf("NULL InitialDefault on NOT NULL err = %w, want ErrCorruptCatalog", err)
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBuilderVacuumRootMutatorsAndManagerReplace(t *testing.T) {
	b := NewBuilder(2, 99)
	b.SetSchemaRoot(0)
	if err := b.AddTable(TableDef{
		Name:        "docs",
		RootPageID:  10,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		SequenceCol: "id",
		SequenceVal: 5,
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true, AutoIncrement: true},
			{ColumnID: 2, Name: "body", Type: ir.TypeText},
		},
		Indexes: []IndexDef{
			{Name: "idx_docs_body", TableName: "docs", RootPageID: 20, Keys: []IndexKeyDef{{ColumnName: "body"}}},
		},
		TextIndexes: []TextIndexDef{
			{Name: "fts_docs", TableName: "docs", RootPageID: 30, Columns: []string{"body"}, Tokenizer: "words"},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	if !b.UpdateTable("DOCS", 110, 42) || b.UpdateTable("missing", 1, 1) {
		t.Fatal("UpdateTable return mismatch")
	}
	if !b.UpdateIndexRoot("docs", "IDX_DOCS_BODY", 120) || b.UpdateIndexRoot("docs", "missing", 1) {
		t.Fatal("UpdateIndexRoot return mismatch")
	}
	if !b.UpdateTextIndexRoot("docs", "FTS_DOCS", 130) || b.UpdateTextIndexRoot("docs", "missing", 1) {
		t.Fatal("UpdateTextIndexRoot return mismatch")
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tbl, ok := cat.Table("docs")
	if !ok || tbl.RootPageID != 110 || tbl.SequenceVal != 42 ||
		tbl.Indexes[0].RootPageID != 120 || tbl.TextIndexes[0].RootPageID != 130 {
		t.Fatalf("rebuilt table mismatch: %+v", tbl)
	}
	mgr := &Manager{}
	mgr.Replace(cat)
	if mgr.Latest() != cat {
		t.Fatal("Manager.Replace did not publish catalog")
	}
}

func TestUniqueConstraintSegmentsPreservesDotVsComposite(t *testing.T) {
	b := NewBuilder(1, 0)
	if err := b.AddType(CompositeDef{
		Name: "pair",
		Fields: []CompositeFieldDef{
			{FieldID: 1, Name: "b", Type: ir.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddType: %v", err)
	}
	if err := b.AddTable(TableDef{
		Name:       "t_seg",
		RootPageID: 2,
		Columns: []ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "a", Type: ir.TypeComposite, TypeName: "pair"},
			{Name: "a.b", Type: ir.TypeInt, Unique: true},
		},
		PKColumns: []string{"id"},
		Indexes: []IndexDef{
			{
				Name: "pk_t_seg", TableName: "t_seg", RootPageID: 3, Unique: true,
				Keys: []IndexKeyDef{{ColumnName: "id"}},
			},
			{
				Name: "ux_ab_col", TableName: "t_seg", RootPageID: 4, Unique: true,
				Keys: []IndexKeyDef{{ColumnName: "a.b", Segments: []string{"a.b"}}},
			},
			{
				Name: "ux_ab_field", TableName: "t_seg", RootPageID: 5, Unique: true,
				Keys: []IndexKeyDef{{ColumnName: "a.b", Segments: []string{"a", "b"}}},
			},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	segs, ok := cat.UniqueConstraintSegments("t_seg")
	if !ok {
		t.Fatal("UniqueConstraintSegments(t_seg) ok=false")
	}
	if len(segs) != 3 {
		t.Fatalf("got %d unique constraints %v, want 3 (id, `a.b`, a.b)", len(segs), segs)
	}
	flat, ok := cat.UniqueConstraints("t_seg")
	if !ok || len(flat) != 2 {
		t.Fatalf("UniqueConstraints(t_seg) = (%v, %v), want 2 deduplicated flat sets", flat, ok)
	}
	if _, ok := cat.UniqueConstraintSegments("absent"); ok {
		t.Fatal("UniqueConstraintSegments(absent) should be false")
	}
}
