package catalog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func mustCompileStmt[T ir.Statement](t *testing.T, src string, schema prql.SchemaProvider) T {
	t.Helper()
	stmts, err := prql.Compile(src, schema)
	if err != nil {
		t.Fatalf("prql.Compile(%q): %v", src, err)
	}
	if len(stmts) != 1 {
		t.Fatalf("prql.Compile(%q) produced %d statements, want 1", src, len(stmts))
	}
	out, ok := stmts[0].(T)
	if !ok {
		t.Fatalf("prql.Compile(%q) = %T, want %T", src, stmts[0], *new(T))
	}
	return out
}

func setupEmptyCatalogManager(t *testing.T, dbName string) (*pager.Pager, *Manager) {
	t.Helper()
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openMemPager(t, fsys, dbName, false)
	var mgr *Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return p, mgr
}

func TestWriteCatalog_LazySysSchemaInitAndZeroWriteNoOp(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "lazy.db")

	// BeginWrite on empty DB does not allocate sys_schema until first DDL.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if w.Current() == nil || w.Current().SchemaRootPageID() != 0 || w.Current().Epoch() != 0 {
		t.Fatalf("unexpected initial staged catalog: %+v", w.Current())
	}
	if tx.Superblock().SchemaRootPageID != 0 {
		t.Fatalf("BeginWrite prematurely allocated SchemaRootPageID=%d", tx.Superblock().SchemaRootPageID)
	}
	// Sequence lookup on empty DB must return ErrNotFound without allocating sys_schema.
	if _, err := w.NextSequenceVal(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("NextSequenceVal on empty DB = %v, want ErrNotFound", err)
	}
	if tx.Superblock().SchemaRootPageID != 0 {
		t.Fatalf("NextSequenceVal on missing table allocated SchemaRootPageID=%d", tx.Superblock().SchemaRootPageID)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit empty WriteTx: %v", err)
	}
	if mgr.Latest().SchemaRootPageID() != 0 || mgr.Latest().Epoch() != 0 {
		t.Fatalf("no-op commit mutated Manager.Latest(): epoch=%d root=%d",
			mgr.Latest().Epoch(), mgr.Latest().SchemaRootPageID())
	}

	// First DDL lazily allocates sys_schema and bumps SchemaEpoch to 1.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 2: %v", err)
	}
	stmt := mustCompileStmt[*ir.CreateTableStmt](
		t,
		"create table t1 { id = int autoincrement primary_key, name = text }",
		w2.Current(),
	)
	tbl, err := w2.CreateTable(ctx, stmt)
	if err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	if tbl.RootPageID == 0 || tx2.Superblock().SchemaRootPageID == 0 || tx2.Superblock().SchemaEpoch != 1 {
		t.Fatalf("post-DDL superblock = %+v, tbl.RootPageID=%d", tx2.Superblock(), tbl.RootPageID)
	}
	// Before commit, mgr.Latest() MUST still be empty (epoch 0)!
	if mgr.Latest().Epoch() != 0 {
		t.Fatalf("uncommitted DDL leaked to Manager.Latest(): epoch=%d", mgr.Latest().Epoch())
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	if mgr.Latest().Epoch() != 1 || mgr.Latest().SchemaRootPageID() != tx2.Superblock().SchemaRootPageID {
		t.Fatalf("post-commit Manager.Latest() = (ep=%d, root=%d)",
			mgr.Latest().Epoch(), mgr.Latest().SchemaRootPageID())
	}
}

func TestWriteCatalog_EnumsAndComposites_CyclesAndDependencies(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "types.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("BeginWrite cat: %v", err)
	}

	// 1. CreateEnum & duplicate rejection.
	eStmt := mustCompileStmt[*ir.CreateEnumStmt](t, "create enum Status { open = 1, closed = 2 }", w.Current())
	eDef, err := w.CreateEnum(ctx, eStmt)
	if err != nil {
		t.Fatalf("CreateEnum Status: %v", err)
	}
	if eDef.ID <= 0 {
		t.Fatalf("expected positive EnumID, got %d", eDef.ID)
	}
	if _, err := w.CreateEnum(ctx, eStmt); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateEnum err = %v, want ErrAlreadyExists", err)
	}

	eUnused := mustCompileStmt[*ir.CreateEnumStmt](t, "create enum UnusedEnum { a = 0 }", w.Current())
	if _, err := w.CreateEnum(ctx, eUnused); err != nil {
		t.Fatalf("CreateEnum UnusedEnum: %v", err)
	}

	// 2. CreateType: reject unknown field type and direct cycle.
	if _, err := w.CreateType(ctx, &ir.CreateTypeStmt{
		Name:   "BadUnknown",
		Fields: []ir.TypeField{{Name: "x", Type: ir.TypeUnknown, TypeName: "NoSuchType"}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("unknown field type err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.CreateType(ctx, &ir.CreateTypeStmt{
		Name:   "Node",
		Fields: []ir.TypeField{{Name: "next", Type: ir.TypeUnknown, TypeName: "Node"}},
	}); !errors.Is(err, ErrTypeCycle) {
		t.Fatalf("self-cyclic CreateType err = %v, want ErrTypeCycle", err)
	}

	// Valid nested composites referencing Status enum.
	addrStmt := mustCompileStmt[*ir.CreateTypeStmt](
		t,
		"create type Address = { city = text, st = Status }",
		w.Current(),
	)
	if _, err := w.CreateType(ctx, addrStmt); err != nil {
		t.Fatalf("CreateType Address: %v", err)
	}
	profStmt := mustCompileStmt[*ir.CreateTypeStmt](
		t,
		"create type Profile = { addr = Address }",
		w.Current(),
	)
	if _, err := w.CreateType(ctx, profStmt); err != nil {
		t.Fatalf("CreateType Profile: %v", err)
	}

	// Cannot drop Status (referenced by Address) or Address (referenced by Profile).
	if err := w.DropEnum(ctx, "Status", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropEnum(Status) used by composite err = %v, want ErrDependency", err)
	}
	if err := w.DropType(ctx, "Address", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropType(Address) used by Profile err = %v, want ErrDependency", err)
	}

	// Create table referencing Profile + UnusedEnum in check + UnusedEnum in index expr + UnusedEnum in view.
	tblStmt := mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table people { id = int primary_key, prof = Profile, code = text check (UnusedEnum.a == UnusedEnum.a) }`,
		w.Current(),
	)
	if _, err := w.CreateTable(ctx, tblStmt); err != nil {
		t.Fatalf("CreateTable people: %v", err)
	}
	if err := w.DropType(ctx, "Profile", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropType(Profile) used by table err = %v, want ErrDependency", err)
	}
	if err := w.DropEnum(ctx, "UnusedEnum", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropEnum(UnusedEnum) used by CHECK err = %v, want ErrDependency", err)
	}

	// Also verify enum dependency in index expression and view.
	eIdx := mustCompileStmt[*ir.CreateEnumStmt](t, "create enum TagEnum { x = 1 }", w.Current())
	if _, err := w.CreateEnum(ctx, eIdx); err != nil {
		t.Fatalf("CreateEnum TagEnum: %v", err)
	}
	idxStmt := mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_tag_expr on people { (TagEnum.x == TagEnum.x) }`,
		w.Current(),
	)
	if _, err := w.CreateIndex(ctx, idxStmt); err != nil {
		t.Fatalf("CreateIndex TagEnum expr: %v", err)
	}
	if err := w.DropEnum(ctx, "TagEnum", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropEnum(TagEnum) used by index expr err = %v, want ErrDependency", err)
	}
	if _, _, err := w.DropIndex(ctx, idxStmt.Name, false); err != nil {
		t.Fatalf("DropIndex %s: %v", idxStmt.Name, err)
	}

	// Now TagEnum used by view.
	vStmt := mustCompileStmt[*ir.CreateViewStmt](
		t,
		`create view v_tag = (from people | derive { t = TagEnum.x } | select { id, t })`,
		w.Current(),
	)
	if _, err := w.CreateView(ctx, vStmt); err != nil {
		t.Fatalf("CreateView v_tag: %v", err)
	}
	if err := w.DropEnum(ctx, "TagEnum", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropEnum(TagEnum) used by view err = %v, want ErrDependency", err)
	}
	if err := w.DropView(ctx, "v_tag", false); err != nil {
		t.Fatalf("DropView v_tag: %v", err)
	}
	if err := w.DropEnum(ctx, "TagEnum", false); err != nil {
		t.Fatalf("DropEnum(TagEnum) after view drop: %v", err)
	}

	// IfExists / missing checks.
	if err := w.DropEnum(ctx, "nonexistent", true); err != nil {
		t.Fatalf("DropEnum ifExists err = %v", err)
	}
	if err := w.DropEnum(ctx, "nonexistent", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DropEnum missing err = %v, want ErrNotFound", err)
	}
	if err := w.DropType(ctx, "nonexistent", true); err != nil {
		t.Fatalf("DropType ifExists err = %v", err)
	}
	if err := w.DropType(ctx, "nonexistent", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DropType missing err = %v, want ErrNotFound", err)
	}

	// Clean teardown in dependency order.
	if _, err := w.DropTable(ctx, "people", false); err != nil {
		t.Fatalf("DropTable people: %v", err)
	}
	if err := w.DropEnum(ctx, "UnusedEnum", false); err != nil {
		t.Fatalf("DropEnum UnusedEnum: %v", err)
	}
	if err := w.DropType(ctx, "Profile", false); err != nil {
		t.Fatalf("DropType Profile: %v", err)
	}
	if err := w.DropType(ctx, "Address", false); err != nil {
		t.Fatalf("DropType Address: %v", err)
	}
	if err := w.DropEnum(ctx, "Status", false); err != nil {
		t.Fatalf("DropEnum Status: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestWriteCatalog_CreateTable_ConstraintsFKsChecksAndIndexes(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "createtable.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	// 1. Column limit > 2048 rejected.
	tooManyCols := make([]ir.ColumnDef, prql.MaxColumns+1)
	for i := range tooManyCols {
		tooManyCols[i] = ir.ColumnDef{Name: fmt.Sprintf("c%d", i), Type: ir.TypeInt}
	}
	if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name:    "too_wide",
		Columns: tooManyCols,
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("too_wide err = %v, want ErrInvalidSchema", err)
	}

	// 2. CHECK expression purity: reject aggregate, window, subquery, bound param.
	badChecks := []string{
		"sum x > 0",
		"row_number > 0",
		"(from other | take 1 | count) > 0",
		"$1 > 0",
		"date.now != null",
		"x + 1", // non-boolean
	}
	for _, chk := range badChecks {
		if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
			Name: "bad_chk",
			Columns: []ir.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "x", Type: ir.TypeInt, CheckText: chk},
			},
		}); err == nil {
			t.Fatalf("expected bad CHECK %q to fail", chk)
		}
	}
	if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name: "bad_null_def",
		Columns: []ir.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "x", Type: ir.TypeInt, NotNull: true, Default: &ir.Literal{Type: ir.TypeNull}},
		},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("NOT NULL default null err = %v, want ErrInvalidSchema", err)
	}

	// 3. Create parent table with non-clustered composite PK, unique col, and enum default.
	eRole := mustCompileStmt[*ir.CreateEnumStmt](t, "create enum Role { admin = 0, user = 1 }", w.Current())
	if _, err := w.CreateEnum(ctx, eRole); err != nil {
		t.Fatalf("CreateEnum: %v", err)
	}
	parentStmt := mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table orgs { tenant = text, code = text, slug = text unique, role = Role default "user", primary_key { tenant, code } }`,
		w.Current(),
	)
	parent, err := w.CreateTable(ctx, parentStmt)
	if err != nil {
		t.Fatalf("CreateTable orgs: %v", err)
	}
	if parent.ClusteredPK || len(parent.PKColumns) != 2 {
		t.Fatalf("orgs ClusteredPK=%v PKColumns=%v, want false, [tenant, code]", parent.ClusteredPK, parent.PKColumns)
	}
	if len(parent.Indexes) != 2 {
		t.Fatalf("expected PK-backing + inline unique index on orgs, got %d: %+v", len(parent.Indexes), parent.Indexes)
	}
	hasPKBacking := false
	hasSlugUnique := false
	for _, idx := range parent.Indexes {
		if idx.IsPKBacking && idx.Unique && idx.RootPageID != 0 {
			hasPKBacking = true
		}
		if !idx.IsPKBacking && idx.Unique && len(idx.Keys) == 1 && idx.Keys[0].ColumnName == "slug" &&
			idx.RootPageID != 0 {
			hasSlugUnique = true
		}
	}
	if !hasPKBacking || !hasSlugUnique {
		t.Fatalf("missing expected indexes on orgs: %+v", parent.Indexes)
	}
	if _, ok := parent.Columns[3].DefaultExpr.(*ir.EnumRef); !ok {
		t.Fatalf("role DefaultExpr = %T, want *prql.EnumRef", parent.Columns[3].DefaultExpr)
	}

	// 4. IfNotExists returns existing table without error.
	parentAgain, err := w.CreateTable(ctx, &ir.CreateTableStmt{
		Name:        "orgs",
		IfNotExists: true,
		Columns:     []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	})
	if err != nil {
		t.Fatalf("CreateTable IfNotExists: %v", err)
	}
	if parentAgain.RootPageID != parent.RootPageID {
		t.Fatalf("IfNotExists returned different table: %+v", parentAgain)
	}
	if _, err := w.CreateTable(ctx, parentStmt); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateTable err = %v, want ErrAlreadyExists", err)
	}

	// 5. FK validation: reject non-unique target (tenant is only part of composite PK), missing table/col, type mismatch.
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table bad_fk_nonunique { id = int primary_key, t = text references orgs(tenant) }`,
		w.Current(),
	)); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("FK to non-unique composite PK part err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table bad_fk_type { id = int primary_key, s = int references orgs(slug) }`,
		w.Current(),
	)); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("FK type mismatch err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table bad_fk_missing { id = int primary_key, x = int references ghost(id) }`,
		w.Current(),
	)); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("FK missing table err = %v, want ErrInvalidSchema", err)
	}

	// 6. Valid FK to UNIQUE column + self-referential FK to own PK + CHECK.
	nodesStmt := mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table nodes { id = int autoincrement primary_key, org_slug = text references orgs(slug) on delete cascade, parent_id = int references nodes(id) on delete set null, weight = int check (weight > 0) }`,
		w.Current(),
	)
	nodes, err := w.CreateTable(ctx, nodesStmt)
	if err != nil {
		t.Fatalf("CreateTable nodes with self-FK: %v", err)
	}
	if !nodes.ClusteredPK || len(nodes.ForeignKeys) != 2 || len(nodes.Checks) != 1 {
		t.Fatalf("unexpected nodes def: %+v", nodes)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Reload and verify everything persisted.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		if _, ok := reloaded.Table("orgs"); !ok {
			return errors.New("missing orgs after reload")
		}
		n, ok := reloaded.Table("nodes")
		if !ok || len(n.ForeignKeys) != 2 || len(n.Checks) != 1 {
			return fmt.Errorf("reloaded nodes mismatch: %+v ok=%v", n, ok)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteCatalog_AlterTable_AddDropRenameColumnAndTable(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "alter.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table dept { id = int primary_key, code = text unique }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable dept: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table emp { id = int autoincrement primary_key, dept_code = text references dept(code), email = text unique check (email != ""), score = int check (score >= 0), notes = text }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable emp: %v", err)
	}

	// Create multi-col index, covering index, expr index, text index, and view.
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_emp_score_notes on emp { score, notes }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex multi: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_emp_dept_inc on emp { dept_code } include { notes }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex include: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_emp_lower_email on emp { (text.lower email) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex expr: %v", err)
	}
	tidxPage, err := tx.AllocPage(ctx, page.KindFTSManifest)
	if err != nil {
		t.Fatalf("AllocPage fts: %v", err)
	}
	tidxRoot := tidxPage.ID()
	tidxPage.Release()
	if _, err := w.CreateTextIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create text index tidx_emp_notes on emp { notes } tokenizer:words`,
		w.Current(),
	), tidxRoot); err != nil {
		t.Fatalf("CreateTextIndex: %v", err)
	}
	if _, err := w.CreateView(ctx, mustCompileStmt[*ir.CreateViewStmt](
		t,
		`create view v_emp_scores = (from emp | select { id, score })`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateView: %v", err)
	}

	// AddColumn error cases: NOT NULL with NULL initialDefault, type mismatch, duplicate col.
	if _, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name: "bad_nn", Type: ir.TypeInt, NotNull: true,
	}, record.NullValue()); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("AddColumn NOT NULL with NULL initialDefault err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name: "bad_type", Type: ir.TypeInt, NotNull: true,
	}, record.TextValue("nope")); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("AddColumn type mismatch err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name: "score", Type: ir.TypeInt,
	}, record.NullValue()); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("AddColumn duplicate err = %v, want ErrAlreadyExists", err)
	}

	// Valid AddColumn with InitialDefault + inline unique + cross-column CHECK.
	empAfterAdd, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name:      "badge",
		Type:      ir.TypeText,
		NotNull:   true,
		Unique:    true,
		CheckText: `badge != "" && score >= 0`,
	}, record.TextValue("B-000"))
	if err != nil {
		t.Fatalf("AddColumn badge: %v", err)
	}
	badgeCol, _, ok := empAfterAdd.Column("badge")
	if !ok || badgeCol.ColumnID != 6 || !badgeCol.HasInitialDefault || badgeCol.InitialDefault.Text() != "B-000" {
		t.Fatalf("badgeCol = %+v, ok=%v", badgeCol, ok)
	}
	if _, _, ok := w.Current().Index("uidx_emp_badge"); !ok {
		// Check that at least one unique index exists on badge regardless of exact generated name.
		foundBadgeIdx := false
		for _, idx := range empAfterAdd.Indexes {
			if idx.Unique && len(idx.Keys) == 1 && idx.Keys[0].ColumnName == "badge" {
				foundBadgeIdx = true
			}
		}
		if !foundBadgeIdx {
			t.Fatalf("AddColumn unique failed to create B+Tree index: %+v", empAfterAdd.Indexes)
		}
	}

	// Add an independent column with a single-column index so we can test DropColumn dropping it.
	if _, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name:   "temp_tag",
		Type:   ir.TypeText,
		Unique: true,
	}, record.NullValue()); err != nil {
		t.Fatalf("AddColumn temp_tag: %v", err)
	}

	// DropColumn dependency rejections:
	// - PK column (id)
	if _, _, err := w.DropColumn(ctx, "emp", "id"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn PK err = %v, want ErrDependency", err)
	}
	// - FK source (dept_code)
	if _, _, err := w.DropColumn(ctx, "emp", "dept_code"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn FK source err = %v, want ErrDependency", err)
	}
	// - FK referenced (dept.code)
	if _, _, err := w.DropColumn(ctx, "dept", "code"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn FK target err = %v, want ErrDependency", err)
	}
	// - Referenced by another column's CHECK + view + multi-col index (score)
	if _, _, err := w.DropColumn(ctx, "emp", "score"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn check/view/multi-idx target err = %v, want ErrDependency", err)
	}
	// - Referenced by expr index (email)
	if _, _, err := w.DropColumn(ctx, "emp", "email"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn expr-idx target err = %v, want ErrDependency", err)
	}
	// - Referenced by text index & include & multi-col index (notes)
	if _, _, err := w.DropColumn(ctx, "emp", "notes"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn text-idx target err = %v, want ErrDependency", err)
	}

	// Drop temp_tag -> succeeds and returns its single-column unique index!
	droppedCol, droppedIdxs, err := w.DropColumn(ctx, "emp", "temp_tag")
	if err != nil {
		t.Fatalf("DropColumn temp_tag: %v", err)
	}
	if droppedCol.Name != "temp_tag" || droppedCol.ColumnID != 7 || len(droppedIdxs) != 1 ||
		droppedIdxs[0].RootPageID == 0 {
		t.Fatalf("DropColumn temp_tag = (%+v, %+v)", droppedCol, droppedIdxs)
	}

	// Next AddColumn MUST assign monotonic ColumnID 8 (never reuse 7)!
	empAfterReAdd, err := w.AddColumn(ctx, "emp", &ir.ColumnDef{
		Name: "extra", Type: ir.TypeInt, NotNull: true,
	}, record.IntValue(42))
	if err != nil {
		t.Fatalf("AddColumn extra: %v", err)
	}
	if c, _, ok := empAfterReAdd.Column("extra"); !ok || c.ColumnID != 8 {
		t.Fatalf("monotonic ColumnID after drop = %+v, want 8", c)
	}

	// RenameColumn on "email" -> "work_email": rewrites CheckText + expr index!
	if _, err := w.RenameColumn(ctx, "emp", "email", "work_email"); err != nil {
		t.Fatalf("RenameColumn email->work_email: %v", err)
	}
	empRenamed, _ := w.Current().Table("emp")
	workEmailCol, _, ok := empRenamed.Column("work_email")
	if !ok || workEmailCol.CheckText != `work_email != ""` {
		t.Fatalf("RenameColumn CheckText = %q, want `work_email != \"\"`", workEmailCol.CheckText)
	}
	exprIdx, _, ok := w.Current().Index("idx_emp_lower_email")
	if !ok || exprIdx.Keys[0].ExprText != "text.lower work_email" {
		t.Fatalf("RenameColumn expr index ExprText = %q", exprIdx.Keys[0].ExprText)
	}

	// RenameColumn on "score" -> "points" must fail because view v_emp_scores references "score"!
	if _, err := w.RenameColumn(ctx, "emp", "score", "points"); !errors.Is(err, ErrDependency) {
		t.Fatalf("RenameColumn breaking view err = %v, want ErrDependency", err)
	}

	// RenameColumn on FK target dept.code -> dept_key updates emp's FK!
	if _, err := w.RenameColumn(ctx, "dept", "code", "dept_key"); err != nil {
		t.Fatalf("RenameColumn dept.code->dept_key: %v", err)
	}
	empAfterFKTargetRename, _ := w.Current().Table("emp")
	if empAfterFKTargetRename.ForeignKeys[0].ReferencedColumn != "dept_key" {
		t.Fatalf("incoming FK not updated: %+v", empAfterFKTargetRename.ForeignKeys[0])
	}

	// RenameTable dept -> departments updates emp's FK!
	if _, err := w.RenameTable(ctx, "dept", "departments"); err != nil {
		t.Fatalf("RenameTable dept->departments: %v", err)
	}
	empAfterTblRename, _ := w.Current().Table("emp")
	if empAfterTblRename.ForeignKeys[0].ReferencedTable != "departments" {
		t.Fatalf("incoming FK ReferencedTable not updated: %+v", empAfterTblRename.ForeignKeys[0])
	}

	// RenameTable emp -> staff must fail because view v_emp_scores depends on emp!
	if _, err := w.RenameTable(ctx, "emp", "staff"); !errors.Is(err, ErrDependency) {
		t.Fatalf("RenameTable with view dependency err = %v, want ErrDependency", err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Reload in a ReadTx and verify InitialDefault short-row decoding & renamed FKs/checks/expr indexes!
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		emp, ok := reloaded.Table("emp")
		if !ok {
			return errors.New("missing emp")
		}
		if emp.ForeignKeys[0].ReferencedTable != "departments" ||
			emp.ForeignKeys[0].ReferencedColumn != "dept_key" {
			return fmt.Errorf("reloaded FK = %+v", emp.ForeignKeys[0])
		}
		rs := emp.RecordSchema()
		shortSchema, err := record.NewSchema([]record.ColumnSpec{
			rs.Column(0), rs.Column(1), rs.Column(2), rs.Column(3), rs.Column(4),
		})
		if err != nil {
			return err
		}
		rawShort, err := record.EncodeRow(nil, shortSchema, []record.Value{
			record.IntValue(1),
			record.TextValue("ENG"),
			record.TextValue("a@b.c"),
			record.IntValue(10),
			record.TextValue("hi"),
		})
		if err != nil {
			return err
		}
		vals, err := record.DecodeRow(rawShort, rs, nil)
		if err != nil {
			return err
		}
		if vals[5].Text() != "B-000" || vals[6].Int64() != 42 {
			return fmt.Errorf("InitialDefault decode mismatch: %+v", vals)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteCatalog_DropTableDropIndexAndViews(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "dropview.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table parent { id = text primary_key, tag = text unique }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable parent: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table child { id = int primary_key, ptag = text references parent(tag) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable child: %v", err)
	}

	// Reject dropping PK-backing index on parent and unique index backing child's FK!
	if _, _, err := w.DropIndex(ctx, "pk_parent", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropIndex PK-backing err = %v, want ErrDependency", err)
	}
	parentTbl, _ := w.Current().Table("parent")
	var tagIdxName string
	for _, idx := range parentTbl.Indexes {
		if !idx.IsPKBacking {
			tagIdxName = idx.Name
		}
	}
	if _, _, err := w.DropIndex(ctx, tagIdxName, false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropIndex FK-referenced unique index err = %v, want ErrDependency", err)
	}

	// Non-deterministic index expression (`date.now`) and non-KeyOrderable index key rejected.
	if _, err := w.CreateIndex(ctx, &ir.CreateIndexStmt{
		Name:  "idx_bad_nondet",
		Table: "child",
		Keys: []ir.IndexKey{{
			Expr: &ir.Call{Func: "std.date.now", Type: ir.TypeTimestamp},
		}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("non-deterministic index expr err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.CreateIndex(ctx, &ir.CreateIndexStmt{
		Name:  "idx_bad_json",
		Table: "child",
		Keys: []ir.IndexKey{{
			ExprText: "`{}`",
			Expr:     &ir.Literal{Type: ir.TypeJSON, Value: "{}"},
		}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("non-KeyOrderable index expr err = %v, want ErrInvalidSchema", err)
	}

	// CreateIndex IfNotExists + CreateTextIndex validation + DropIndex for text index.
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_child_ptag on child { ptag }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex idx_child_ptag: %v", err)
	}
	if _, err := w.CreateIndex(ctx, &ir.CreateIndexStmt{
		Name:        "idx_child_ptag",
		Table:       "child",
		Keys:        []ir.IndexKey{{Column: "ptag", Segments: []string{"ptag"}}},
		IfNotExists: true,
	}); err != nil {
		t.Fatalf("CreateIndex IfNotExists: %v", err)
	}
	if _, err := w.CreateTextIndex(ctx, &ir.CreateIndexStmt{
		Name:      "tidx_bad_col",
		Table:     "child",
		Keys:      []ir.IndexKey{{Column: "id", Segments: []string{"id"}}},
		IsText:    true,
		Tokenizer: "words",
	}, 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("CreateTextIndex non-text col err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w.CreateTextIndex(ctx, &ir.CreateIndexStmt{
		Name:      "tidx_bad_tok",
		Table:     "child",
		Keys:      []ir.IndexKey{{Column: "ptag", Segments: []string{"ptag"}}},
		IsText:    true,
		Tokenizer: "invalid_tok",
	}, 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("CreateTextIndex bad tokenizer err = %v, want ErrInvalidSchema", err)
	}
	tidxDef, err := w.CreateTextIndex(ctx, &ir.CreateIndexStmt{
		Name:      "tidx_child_ptag",
		Table:     "child",
		Keys:      []ir.IndexKey{{Column: "ptag", Segments: []string{"ptag"}}},
		IsText:    true,
		Tokenizer: "trigram",
	}, 0)
	if err != nil || tidxDef.Tokenizer != "trigram" {
		t.Fatalf("CreateTextIndex trigram = (%+v, %v)", tidxDef, err)
	}
	droppedIdx, droppedText, err := w.DropIndex(ctx, "tidx_child_ptag", false)
	if err != nil || droppedIdx != nil || droppedText == nil || droppedText.Name != "tidx_child_ptag" {
		t.Fatalf("DropIndex text = (%v, %+v, %v)", droppedIdx, droppedText, err)
	}
	if _, _, err := w.DropIndex(ctx, "missing_idx", true); err != nil {
		t.Fatalf("DropIndex ifExists err = %v", err)
	}
	if _, _, err := w.DropIndex(ctx, "missing_idx", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DropIndex missing err = %v, want ErrNotFound", err)
	}

	// Builder.Build() also rejects HasInitialDefault && !Nullable && InitialDefault.IsNull().
	bNull := NewBuilder(1, 0)
	_ = bNull.AddTable(TableDef{
		Name: "bad_null_init", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{
				ColumnID:          2,
				Name:              "x",
				Type:              ir.TypeInt,
				Nullable:          false,
				HasInitialDefault: true,
				InitialDefault:    record.NullValue(),
			},
		},
	})
	if _, err := bNull.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("Builder.Build() NULL InitialDefault on NOT NULL err = %v, want ErrInvalidSchema", err)
	}

	// Create views v1 -> child, v2 -> v1.
	if _, err := w.CreateView(ctx, mustCompileStmt[*ir.CreateViewStmt](
		t,
		`create view v1 = (from child | select { id, ptag })`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateView v1: %v", err)
	}
	if _, err := w.CreateView(ctx, mustCompileStmt[*ir.CreateViewStmt](
		t,
		`create view v2 = (from v1 | select { id })`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateView v2: %v", err)
	}

	// IfNotExists / duplicate / OrReplace + Cycle detection on views.
	if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
		Name:           "v1",
		CanonicalQuery: "from child | select { id }",
		IfNotExists:    true,
	}); err != nil {
		t.Fatalf("CreateView IfNotExists err = %v", err)
	}
	if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
		Name:           "v1",
		CanonicalQuery: "from child | select { id }",
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateView err = %v, want ErrAlreadyExists", err)
	}
	// Cyclic via OrReplace (v1 -> v2 -> v1)!
	if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
		Name:           "v1",
		CanonicalQuery: "from v2 | select { id }",
		OrReplace:      true,
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("cyclic OrReplace CreateView err = %v, want ErrInvalidSchema", err)
	}
	// Direct self-cycle via OrReplace (v1 -> v1)!
	if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
		Name:           "v1",
		CanonicalQuery: "from v1 | select { id }",
		OrReplace:      true,
	}); err == nil {
		t.Fatal("self-cyclic OrReplace CreateView should fail")
	}

	// DropView v1 rejected while v2 depends on it.
	if err := w.DropView(ctx, "v1", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropView v1 with dependent v2 err = %v, want ErrDependency", err)
	}
	// DropTable parent rejected (FK from child), child rejected (view v1).
	if _, err := w.DropTable(ctx, "parent", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropTable parent err = %v, want ErrDependency", err)
	}
	if _, err := w.DropTable(ctx, "child", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropTable child err = %v, want ErrDependency", err)
	}

	// Drop v2, then v1, then child, then parent.
	if err := w.DropView(ctx, "v2", false); err != nil {
		t.Fatalf("DropView v2: %v", err)
	}
	if err := w.DropView(ctx, "v1", false); err != nil {
		t.Fatalf("DropView v1: %v", err)
	}
	droppedChild, err := w.DropTable(ctx, "child", false)
	if err != nil || droppedChild.RootPageID == 0 {
		t.Fatalf("DropTable child = (%+v, %v)", droppedChild, err)
	}
	droppedParent, err := w.DropTable(ctx, "parent", false)
	if err != nil || droppedParent.RootPageID == 0 || len(droppedParent.Indexes) != 2 {
		t.Fatalf("DropTable parent = (%+v, %v)", droppedParent, err)
	}
	if _, err := w.DropTable(ctx, "missing", true); err != nil {
		t.Fatalf("DropTable ifExists err = %v", err)
	}
	if _, err := w.DropTable(ctx, "missing", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DropTable missing err = %v, want ErrNotFound", err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestWriteCatalog_SequencesOverflowAndNoEpochBump(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "seq.db")

	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	w1, err := mgr.BeginWrite(ctx, tx1)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 1: %v", err)
	}
	if _, err := w1.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table orders { id = int autoincrement primary_key, item = text }`,
		w1.Current(),
	)); err != nil {
		t.Fatalf("CreateTable orders: %v", err)
	}
	v1, err := w1.NextSequenceVal(ctx, "orders")
	if err != nil || v1 != 1 {
		t.Fatalf("NextSequenceVal #1 = (%d, %v), want 1", v1, err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Epoch is 1. Next WriteTx does ONLY sequence updates -> MUST NOT bump SchemaEpoch or mutate mgr.Latest().
	latestBefore := mgr.Latest()
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 2: %v", err)
	}
	v2, err := w2.NextSequenceVal(ctx, "orders")
	if err != nil || v2 != 2 {
		t.Fatalf("NextSequenceVal #2 = (%d, %v), want 2", v2, err)
	}
	if err := w2.ObserveExplicitVal(ctx, "orders", 10); err != nil {
		t.Fatalf("ObserveExplicitVal(10): %v", err)
	}
	if err := w2.ObserveExplicitVal(ctx, "orders", 5); err != nil {
		t.Fatalf("ObserveExplicitVal(5): %v", err)
	}
	v3, err := w2.NextSequenceVal(ctx, "orders")
	if err != nil || v3 != 11 {
		t.Fatalf("NextSequenceVal after 10 = (%d, %v), want 11", v3, err)
	}
	if tx2.Superblock().SchemaEpoch != 1 {
		t.Fatalf("sequence update bumped SchemaEpoch to %d, want 1", tx2.Superblock().SchemaEpoch)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	if mgr.Latest() != latestBefore {
		t.Fatalf("sequence-only WriteTx replaced Manager.Latest() pointer!")
	}

	// Next WriteTx must observe watermark 11 and guard MaxInt64 overflow!
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	w3, err := mgr.BeginWrite(ctx, tx3)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 3: %v", err)
	}
	v4, err := w3.NextSequenceVal(ctx, "orders")
	if err != nil || v4 != 12 {
		t.Fatalf("NextSequenceVal in tx3 = (%d, %v), want 12", v4, err)
	}
	if err := w3.ObserveExplicitVal(ctx, "orders", math.MaxInt64); err != nil {
		t.Fatalf("ObserveExplicitVal(MaxInt64): %v", err)
	}
	if _, err := w3.NextSequenceVal(ctx, "orders"); !errors.Is(err, ErrSequenceOverflow) {
		t.Fatalf("NextSequenceVal at MaxInt64 err = %v, want ErrSequenceOverflow", err)
	}
	if err := tx3.Rollback(); err != nil {
		t.Fatalf("Rollback 3: %v", err)
	}
}

func TestWriteCatalog_SavepointRewindAndUncommittedRollback(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "savepoint.db")

	// 1. Uncommitted DDL on empty DB rolled back -> zero persisted schema.
	txAbort, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite abort: %v", err)
	}
	wAbort, err := mgr.BeginWrite(ctx, txAbort)
	if err != nil {
		t.Fatalf("mgr.BeginWrite abort: %v", err)
	}
	if _, err := wAbort.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table ghost { id = int primary_key }`,
		wAbort.Current(),
	)); err != nil {
		t.Fatalf("CreateTable ghost: %v", err)
	}
	if err := txAbort.Rollback(); err != nil {
		t.Fatalf("Rollback abort: %v", err)
	}
	if mgr.Latest().Epoch() != 0 || mgr.Latest().SchemaRootPageID() != 0 {
		t.Fatalf("rolled-back DDL mutated Manager.Latest(): %+v", mgr.Latest())
	}

	// 2. Mid-tx Savepoint before any DDL -> DDL -> RollbackTo -> Commit (no DDL survives!).
	txRewindEmpty, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite rewindEmpty: %v", err)
	}
	wRewind, err := mgr.BeginWrite(ctx, txRewindEmpty)
	if err != nil {
		t.Fatalf("mgr.BeginWrite rewindEmpty: %v", err)
	}
	if err := txRewindEmpty.Savepoint(ctx, "before_ddl"); err != nil {
		t.Fatalf("tx.Savepoint: %v", err)
	}
	if err := wRewind.Savepoint("before_ddl"); err != nil {
		t.Fatalf("w.Savepoint: %v", err)
	}
	if _, err := wRewind.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table temp_t { id = int primary_key }`,
		wRewind.Current(),
	)); err != nil {
		t.Fatalf("CreateTable temp_t: %v", err)
	}
	if err := txRewindEmpty.RollbackTo(ctx, "before_ddl"); err != nil {
		t.Fatalf("tx.RollbackTo: %v", err)
	}
	if err := wRewind.RollbackTo("before_ddl"); err != nil {
		t.Fatalf("w.RollbackTo: %v", err)
	}
	if wRewind.Current().SchemaRootPageID() != 0 || len(wRewind.Current().Tables()) != 0 {
		t.Fatalf("post-RollbackTo staged catalog not empty: %+v", wRewind.Current())
	}
	if err := txRewindEmpty.Commit(ctx); err != nil {
		t.Fatalf("Commit rewindEmpty: %v", err)
	}
	if mgr.Latest().Epoch() != 0 || len(mgr.Latest().Tables()) != 0 {
		t.Fatalf("rewound DDL published on commit: epoch=%d tables=%d",
			mgr.Latest().Epoch(), len(mgr.Latest().Tables()))
	}

	// 3. Nested duplicate savepoints + ReleaseSavepoint + mid-tx RollbackTo + Commit!
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite nested: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite nested: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table t1 { id = int autoincrement primary_key, v = int }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	if seq, err := w.NextSequenceVal(ctx, "t1"); err != nil || seq != 1 {
		t.Fatalf("NextSequenceVal = (%d, %v)", seq, err)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("tx.Savepoint sp#1: %v", err)
	}
	if err := w.Savepoint("sp"); err != nil {
		t.Fatalf("w.Savepoint sp#1: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table t2 { id = int primary_key }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable t2: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("tx.Savepoint sp#2: %v", err)
	}
	if err := w.Savepoint("sp"); err != nil {
		t.Fatalf("w.Savepoint sp#2: %v", err)
	}
	if _, err := w.AddColumn(ctx, "t2", &ir.ColumnDef{
		Name: "extra", Type: ir.TypeText,
	}, record.NullValue()); err != nil {
		t.Fatalf("AddColumn t2.extra: %v", err)
	}
	// RollbackTo("sp") reverts sp#2 (drops t2.extra, keeps t2).
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("tx.RollbackTo sp#2: %v", err)
	}
	if err := w.RollbackTo("sp"); err != nil {
		t.Fatalf("w.RollbackTo sp#2: %v", err)
	}
	t2, ok := w.Current().Table("t2")
	if !ok || len(t2.Columns) != 1 {
		t.Fatalf("after sp#2 rollback t2 = %+v ok=%v", t2, ok)
	}
	// ReleaseSavepoint("sp") pops sp#2, then RollbackTo("sp") hits sp#1 (drops t2, keeps t1+seq=1).
	if err := tx.ReleaseSavepoint("sp"); err != nil {
		t.Fatalf("tx.ReleaseSavepoint sp#2: %v", err)
	}
	if err := w.ReleaseSavepoint("sp"); err != nil {
		t.Fatalf("w.ReleaseSavepoint sp#2: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "t1"); err != nil {
		t.Fatalf("NextSequenceVal before sp#1 rollback: %v", err)
	}
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("tx.RollbackTo sp#1: %v", err)
	}
	if err := w.RollbackTo("sp"); err != nil {
		t.Fatalf("w.RollbackTo sp#1: %v", err)
	}
	if _, ok := w.Current().Table("t2"); ok {
		t.Fatal("t2 should have been rolled back by sp#1")
	}
	if seq, ok := w.SequenceVal("t1"); !ok || seq != 1 {
		t.Fatalf("t1 after sp#1 rollback SequenceVal = (%d, %v), want (1, true)", seq, ok)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit nested: %v", err)
	}

	// Verify Manager.Latest() and on-disk reload match t1 (seq=1), no t2.
	if _, ok := mgr.Latest().Table("t2"); ok {
		t.Fatal("Manager.Latest() leaked rolled-back t2")
	}
	if t1, ok := mgr.Latest().Table("t1"); !ok || t1.SequenceVal != 1 {
		t.Fatalf("Manager.Latest().Table(t1) = %+v, want SequenceVal=1", t1)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		if len(reloaded.Tables()) != 1 {
			return fmt.Errorf("reloaded tables = %d, want 1", len(reloaded.Tables()))
		}
		if t1, _ := reloaded.Table("t1"); t1.SequenceVal != 1 {
			return fmt.Errorf("reloaded t1 SequenceVal = %d, want 1", t1.SequenceVal)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteCatalog_GroupCommitSequentialBeginWriteAndMVCC_Race(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "group_mvcc.db")

	// Simulate Pager.Update group commit batching multiple BeginWrite calls onto ONE WriteTx,
	// including a failing writer whose internal savepoint is rolled back by Pager.Update!
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// Writer 1: creates table a
	wg.Go(func() {
		errCh <- p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			_, err = w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
				t,
				`create table a { id = int autoincrement primary_key }`,
				w.Current(),
			))
			return err
		})
	})
	// Writer 2: creates table b
	wg.Go(func() {
		errCh <- p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			_, err = w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
				t,
				`create table b { id = int autoincrement primary_key }`,
				w.Current(),
			))
			return err
		})
	})
	// Writer 3: creates table c then returns error so Pager.Update rolls back its internal savepoint!
	sentinelAbort := errors.New("intentional batch failure")
	wg.Go(func() {
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
				t,
				`create table c_aborted { id = int primary_key }`,
				w.Current(),
			)); err != nil {
				return err
			}
			return sentinelAbort
		})
		if !errors.Is(err, sentinelAbort) {
			errCh <- fmt.Errorf("expected sentinelAbort, got %w", err)
			return
		}
		errCh <- nil
	})
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	latest := mgr.Latest()
	if _, ok := latest.Table("a"); !ok {
		t.Fatal("missing table a after group commit")
	}
	if _, ok := latest.Table("b"); !ok {
		t.Fatal("missing table b after group commit")
	}
	if _, ok := latest.Table("c_aborted"); ok {
		t.Fatal("aborted batch callback leaked c_aborted into Manager.Latest()")
	}

	// Sequential BeginWrites inside a single WriteTx: DDL + sequence + DDL.
	txSeq, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite seq: %v", err)
	}
	wa, err := mgr.BeginWrite(ctx, txSeq)
	if err != nil {
		t.Fatalf("BeginWrite wa: %v", err)
	}
	if _, err := wa.NextSequenceVal(ctx, "a"); err != nil {
		t.Fatalf("wa.NextSequenceVal: %v", err)
	}
	wb, err := mgr.BeginWrite(ctx, txSeq)
	if err != nil {
		t.Fatalf("BeginWrite wb: %v", err)
	}
	if ta, _ := wb.Current().Table("a"); ta.SequenceVal != 1 {
		t.Fatalf("wb missed wa's uncommitted sequence update: got %d, want 1", ta.SequenceVal)
	}
	if _, err := wb.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table d { id = int primary_key }`,
		wb.Current(),
	)); err != nil {
		t.Fatalf("wb.CreateTable d: %v", err)
	}
	if err := txSeq.Commit(ctx); err != nil {
		t.Fatalf("Commit seq: %v", err)
	}
	if _, ok := mgr.Latest().Table("d"); !ok {
		t.Fatal("missing table d after commit")
	}
	if ta, _ := mgr.Latest().Table("a"); ta.SequenceVal != 1 {
		t.Fatalf("Latest table a SequenceVal = %d, want 1", ta.SequenceVal)
	}

	// Concurrent MVCC ReadTx isolation while WriteCatalog commits DDL (-race).
	pinnedEpoch := mgr.Latest().Epoch()
	pinnedReadTx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead pinned: %v", err)
	}
	defer func() { _ = pinnedReadTx.Close() }()

	var stop atomic.Bool
	var mvccWG sync.WaitGroup
	mvccErr := make(chan error, 8)
	mvccWG.Go(func() {
		for !stop.Load() {
			hc, err := mgr.CatalogForReadTx(ctx, pinnedReadTx)
			if err != nil {
				mvccErr <- err
				return
			}
			if hc.Epoch() != pinnedEpoch {
				mvccErr <- fmt.Errorf("pinned ReadTx saw epoch %d, want %d", hc.Epoch(), pinnedEpoch)
				return
			}
			if _, ok := hc.Table("mvcc_0"); ok {
				mvccErr <- errors.New("pinned ReadTx saw future table mvcc_0")
				return
			}
		}
	})
	mvccWG.Go(func() {
		for !stop.Load() {
			if err := p.View(ctx, func(rtx *pager.ReadTx) error {
				fc, err := mgr.CatalogForReadTx(ctx, rtx)
				if err != nil {
					return err
				}
				if fc.Epoch() != rtx.Superblock().SchemaEpoch {
					return fmt.Errorf("fresh ReadTx epoch %d != superblock %d",
						fc.Epoch(), rtx.Superblock().SchemaEpoch)
				}
				return nil
			}); err != nil {
				mvccErr <- err
				return
			}
		}
	})
	mvccWG.Go(func() {
		defer stop.Store(true)
		for i := range 5 {
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				w, err := mgr.BeginWrite(ctx, rw)
				if err != nil {
					return err
				}
				_, err = w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
					t,
					fmt.Sprintf("create table mvcc_%d { id = int primary_key }", i),
					w.Current(),
				))
				return err
			}); err != nil {
				mvccErr <- err
				return
			}
		}
	})
	mvccWG.Wait()
	close(mvccErr)
	for err := range mvccErr {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Verify final table list contains mvcc_0..mvcc_4.
	var names []string
	for _, tbl := range mgr.Latest().Tables() {
		names = append(names, tbl.Name)
	}
	if !slices.Contains(names, "mvcc_4") {
		t.Fatalf("expected mvcc_4 in final catalog, got %v", names)
	}
}

type faultRW struct {
	pager.PageReadWriter
	allocCountdown int
	setMetaFail    bool
	err            error
}

func (f *faultRW) AllocPage(ctx context.Context, kind page.Kind) (pager.WritablePage, error) {
	if f.allocCountdown > 0 {
		f.allocCountdown--
		if f.allocCountdown == 0 {
			return pager.WritablePage{}, f.err
		}
	}
	return f.PageReadWriter.AllocPage(ctx, kind)
}

func (f *faultRW) SetSchemaMeta(ctx context.Context, schemaRoot page.ID, schemaEpoch uint64) error {
	if f.setMetaFail {
		return f.err
	}
	return f.PageReadWriter.SetSchemaMeta(ctx, schemaRoot, schemaEpoch)
}

func TestWriteCatalog_AtomicDDLSavepointRollbackOnMidFailure(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "atomic_ddl.db")

	// Seed initial table "seed" so sys_schema already exists.
	txSeed, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite seed: %v", err)
	}
	wSeed, err := mgr.BeginWrite(ctx, txSeed)
	if err != nil {
		t.Fatalf("mgr.BeginWrite seed: %v", err)
	}
	if _, err := wSeed.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table seed { id = int primary_key }`,
		wSeed.Current(),
	)); err != nil {
		t.Fatalf("CreateTable seed: %v", err)
	}
	if err := txSeed.Commit(ctx); err != nil {
		t.Fatalf("Commit seed: %v", err)
	}

	faultErr := errors.New("injected mid-DDL failure")

	// 1. Fail mid-CreateTable (after table root + 1st unique index B+Tree allocated, fail on 2nd unique index).
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	frw1 := &faultRW{PageReadWriter: tx1, allocCountdown: 3, err: faultErr}
	w1, err := mgr.BeginWrite(ctx, frw1)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 1: %v", err)
	}
	pagesBefore1 := tx1.TotalPages()
	sbBefore1 := tx1.Superblock()

	if _, err := w1.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table partial_tbl { id = int primary_key, u1 = text unique, u2 = text unique }`,
		w1.Current(),
	)); !errors.Is(err, faultErr) {
		t.Fatalf("expected faultErr mid-CreateTable, got %v", err)
	}
	if tx1.PinnedCount() != 0 {
		t.Fatalf("pin leak after failed CreateTable: %d", tx1.PinnedCount())
	}
	if tx1.TotalPages() != pagesBefore1 {
		t.Fatalf("leaked B+Tree pages after failed CreateTable: got TotalPages=%d, want %d",
			tx1.TotalPages(), pagesBefore1)
	}
	if tx1.Superblock() != sbBefore1 {
		t.Fatalf("superblock mutated after failed CreateTable: got %+v, want %+v", tx1.Superblock(), sbBefore1)
	}
	if _, ok := w1.Current().Table("partial_tbl"); ok {
		t.Fatal("failed CreateTable leaked partial_tbl into w1.Current()")
	}

	// 2. Fail mid-CreateIndex during writeCatalogToSysSchema SetSchemaMeta after index B+Tree allocation.
	frw1.allocCountdown = 0
	frw1.setMetaFail = true
	if _, err := w1.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_seed_id on seed { id }`,
		w1.Current(),
	)); !errors.Is(err, faultErr) {
		t.Fatalf("expected faultErr mid-CreateIndex SetSchemaMeta, got %v", err)
	}
	if tx1.TotalPages() != pagesBefore1 {
		t.Fatalf("leaked pages after failed CreateIndex: got TotalPages=%d, want %d",
			tx1.TotalPages(), pagesBefore1)
	}
	if tx1.Superblock() != sbBefore1 {
		t.Fatalf("superblock mutated after failed CreateIndex: got %+v, want %+v", tx1.Superblock(), sbBefore1)
	}

	// Commit tx1 -> prior schema ("seed") intact, zero leaked pages, freelist valid.
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit tx1 after rolled-back DDLs: %v", err)
	}

	// 3. Direct writeCatalogToSysSchema / PersistCatalog failure on fresh empty DB also rolls back.
	p2, _ := setupEmptyCatalogManager(t, "atomic_persist.db")
	tx2, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	pagesBefore2 := tx2.TotalPages()
	sbBefore2 := tx2.Superblock()
	frw2 := &faultRW{PageReadWriter: tx2, setMetaFail: true, err: faultErr}
	if _, err := writeCatalogToSysSchema(ctx, frw2, NewEmptyCatalog(1, 0)); !errors.Is(err, faultErr) {
		t.Fatalf("expected faultErr in writeCatalogToSysSchema, got %v", err)
	}
	if tx2.TotalPages() != pagesBefore2 {
		t.Fatalf("writeCatalogToSysSchema leaked sys_schema root: got TotalPages=%d, want %d",
			tx2.TotalPages(), pagesBefore2)
	}
	if tx2.Superblock() != sbBefore2 {
		t.Fatalf("writeCatalogToSysSchema mutated superblock: got %+v, want %+v", tx2.Superblock(), sbBefore2)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := p.VerifyFreeList(ctx, rtx); err != nil {
			return fmt.Errorf("VerifyFreeList: %w", err)
		}
		reloaded, err := Load(ctx, rtx)
		if err != nil {
			return err
		}
		if len(reloaded.Latest().Tables()) != 1 {
			return fmt.Errorf("expected 1 table after failed DDLs, got %d", len(reloaded.Latest().Tables()))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteCatalog_DropColumnReindexesExpressionIndex(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "expr_reindex.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table metrics { id = int primary_key, a = int, b = int, c = int }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_bc on metrics { (b + c) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}

	// Drop column "a" (at index 1), shifting b: 2->1 and c: 3->2.
	if _, _, err := w.DropColumn(ctx, "metrics", "a"); err != nil {
		t.Fatalf("DropColumn a: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	assertExprCols := func(cat *Catalog, wantBIdx, wantCIdx int, wantBName string) {
		t.Helper()
		idx, _, ok := cat.Index("idx_bc")
		if !ok || len(idx.Keys) != 1 {
			t.Fatalf("missing idx_bc: %+v ok=%v", idx, ok)
		}
		bin, ok := idx.Keys[0].Expr.(*ir.Binary)
		if !ok {
			t.Fatalf("idx_bc expr = %T, want *prql.Binary", idx.Keys[0].Expr)
		}
		left, ok1 := bin.Left.(*ir.ColumnRef)
		right, ok2 := bin.Right.(*ir.ColumnRef)
		if !ok1 || !ok2 {
			t.Fatalf("expected ColumnRefs in expr, got (%T, %T)", bin.Left, bin.Right)
		}
		if left.Name != wantBName || left.Index != wantBIdx || right.Name != "c" || right.Index != wantCIdx {
			t.Fatalf("stale ColumnRef indices: left=(%q,%d) right=(%q,%d), want (%q,%d) (%q,%d)",
				left.Name, left.Index, right.Name, right.Index, wantBName, wantBIdx, "c", wantCIdx)
		}
	}

	// Both in-memory Manager.Latest() and reloaded sys_schema must have shifted indices (1, 2).
	assertExprCols(mgr.Latest(), 1, 2, "b")
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return err
		}
		assertExprCols(reloaded, 1, 2, "b")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Subsequent DropColumn on "b" and "c" must reject with ErrDependency, and RenameColumn must update expr.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 2: %v", err)
	}
	if _, _, err := w2.DropColumn(ctx, "metrics", "b"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn b err = %v, want ErrDependency", err)
	}
	if _, _, err := w2.DropColumn(ctx, "metrics", "c"); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropColumn c err = %v, want ErrDependency", err)
	}
	if _, err := w2.RenameColumn(ctx, "metrics", "b", "b2"); err != nil {
		t.Fatalf("RenameColumn b->b2: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	assertExprCols(mgr.Latest(), 1, 2, "b2")
}

func TestWriteCatalog_DropEnumChecksDefaultExprAndPipelineTransforms(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "enum_default.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if _, err := w.CreateEnum(ctx, mustCompileStmt[*ir.CreateEnumStmt](
		t,
		`create enum UnusedEnum { a = 0, b = 1 }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateEnum: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table cfg { id = int primary_key, flag = bool default (UnusedEnum.a == UnusedEnum.a) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	if err := w.DropEnum(ctx, "UnusedEnum", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropEnum used in column DefaultExpr err = %v, want ErrDependency", err)
	}
	if _, err := w.DropTable(ctx, "cfg", false); err != nil {
		t.Fatalf("DropTable cfg: %v", err)
	}
	if err := w.DropEnum(ctx, "UnusedEnum", false); err != nil {
		t.Fatalf("DropEnum after DropTable: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestWriteCatalog_SavepointReRegistersOnCommitAndEdgeChecks(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "sp_rehook.db")

	// 1. Savepoint before first DDL -> CreateTable(t1) -> RollbackTo -> CreateTable(t2) -> Commit.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("tx.Savepoint: %v", err)
	}
	if err := w.Savepoint("sp"); err != nil {
		t.Fatalf("w.Savepoint: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table t1 { id = int primary_key }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable t1: %v", err)
	}
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("tx.RollbackTo: %v", err)
	}
	if err := w.RollbackTo("sp"); err != nil {
		t.Fatalf("w.RollbackTo: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table t2 { id = int primary_key }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable t2: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, ok := mgr.Latest().Table("t1"); ok {
		t.Fatal("rolled-back t1 present in Manager.Latest()")
	}
	if _, ok := mgr.Latest().Table("t2"); !ok {
		t.Fatal("post-rollback t2 missing from Manager.Latest() (OnCommit was not re-registered)")
	}

	// 2. Empty TypeName for TypeEnum/TypeComposite rejected by Builder.Build().
	bEmptyTN := NewBuilder(1, 0)
	_ = bEmptyTN.AddTable(TableDef{
		Name: "bad_enum", RootPageID: 2, ClusteredPK: true, PKColumns: []string{"id"},
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "st", Type: ir.TypeEnum, TypeName: ""},
		},
	})
	if _, err := bEmptyTN.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty TypeName for TypeEnum err = %v, want ErrInvalidSchema", err)
	}

	// 3. Identifiers > 128 bytes rejected.
	longName := strings.Repeat("x", 129)
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	defer func() { _ = tx2.Rollback() }()
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("mgr.BeginWrite 2: %v", err)
	}
	if _, err := w2.CreateTable(ctx, &ir.CreateTableStmt{
		Name:    longName,
		Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("129-byte table name err = %v, want ErrInvalidSchema", err)
	}
	if _, err := w2.RenameColumn(ctx, "t2", "id", longName); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("129-byte column rename err = %v, want ErrInvalidSchema", err)
	}

	// 4. Enum member names > 128 bytes rejected.
	if _, err := w2.CreateEnum(ctx, &ir.CreateEnumStmt{
		Name:    "BigMemberEnum",
		Members: []ir.EnumMember{{Name: longName, Value: 1}},
	}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("129-byte enum member err = %v, want ErrInvalidSchema", err)
	}
}

func TestWriteCatalog_RenameTableQualifiedExprIndexAndCheckReload(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "rename_qual.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table emp { id = int primary_key, score = int check (score >= 0) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable emp: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index idx_q on emp { (emp.score + 1) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex idx_q: %v", err)
	}

	staff, err := w.RenameTable(ctx, "emp", "staff")
	if err != nil {
		t.Fatalf("RenameTable emp->staff: %v", err)
	}
	if staff.Name != "staff" {
		t.Fatalf("renamed table name = %q, want staff", staff.Name)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Reload from disk and verify CheckText & expression index ExprText updated.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, err := LoadCatalogFromReader(ctx, rtx)
		if err != nil {
			return fmt.Errorf("reload after RenameTable: %w", err)
		}
		st, ok := reloaded.Table("staff")
		if !ok {
			return errors.New("missing table staff after reload")
		}
		scoreCol, _, ok := st.Column("score")
		if !ok || strings.Contains(scoreCol.CheckText, "emp.") {
			return fmt.Errorf("CheckText still references old table qualifier: %q", scoreCol.CheckText)
		}
		idx, _, ok := reloaded.Index("idx_q")
		if !ok || len(idx.Keys) != 1 || strings.Contains(idx.Keys[0].ExprText, "emp.") {
			return fmt.Errorf("idx_q ExprText still references old table qualifier: %+v", idx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteCatalog_CreateTableDryRunAvoidsCollidingAutoIndexNames(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "dryrun_idx_name.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	// Pre-create another table with explicit indexes named "pk_items" and "uidx_items_code".
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table other { id = int primary_key, a = text, b = text }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable other: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index pk_items on other { a }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex pk_items: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](
		t,
		`create index uidx_items_code on other { b }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex uidx_items_code: %v", err)
	}

	// Creating table "items" with composite PK + inline unique column "code" must succeed
	// by deduplicating auto-generated index names in BOTH dry-run and real allocation.
	items, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table items { tenant = text, k = text, code = text unique, primary_key { tenant, k } }`,
		w.Current(),
	))
	if err != nil {
		t.Fatalf("CreateTable items with colliding auto index names failed: %v", err)
	}
	if len(items.Indexes) != 2 {
		t.Fatalf("expected 2 indexes on items, got %d", len(items.Indexes))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestWriteCatalog_ExprAndJSONGetIndexesReload(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	const dbName = "expr_idx_reload.db"

	p1, err := pager.Open(ctx, dbName, pager.Options{FS: fs, CacheSizeBytes: 1 << 20})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	rtx1, err := p1.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr1, err := Load(ctx, rtx1)
	_ = rtx1.Close()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	tx, err := p1.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr1.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("BeginWrite cat: %v", err)
	}
	if _, err := w.CreateType(ctx, mustCompileStmt[*ir.CreateTypeStmt](
		t,
		`create type loc = { city = text, zip = int }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateType loc: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table docs { id = int primary_key, name = text, location = loc, meta = json }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable docs: %v", err)
	}
	for _, ddl := range []string{
		`create index idx_docs_zip on docs { location.zip }`,
		`create unique index idx_docs_lower_name on docs { (text.lower name) }`,
		`create index idx_docs_json_kind on docs { (json.get "$.kind" meta) }`,
	} {
		if _, err := w.CreateIndex(ctx, mustCompileStmt[*ir.CreateIndexStmt](t, ddl, w.Current())); err != nil {
			t.Fatalf("CreateIndex %q: %v", ddl, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	_ = p1.Close()

	// Reopen from disk and verify Expr, ExprText, and composite Segments are all populated.
	p2, err := pager.Open(ctx, dbName, pager.Options{FS: fs, CacheSizeBytes: 1 << 20})
	if err != nil {
		t.Fatalf("reopen pager: %v", err)
	}
	defer func() { _ = p2.Close() }()
	rtx2, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("reopen BeginRead: %v", err)
	}
	defer func() { _ = rtx2.Close() }()
	reloaded, err := LoadCatalogFromReader(ctx, rtx2)
	if err != nil {
		t.Fatalf("LoadCatalogFromReader: %v", err)
	}

	idxZip, _, ok := reloaded.Index("idx_docs_zip")
	if !ok || len(idxZip.Keys) != 1 || len(idxZip.Keys[0].Segments) != 2 ||
		idxZip.Keys[0].Segments[0] != "location" || idxZip.Keys[0].Segments[1] != "zip" {
		t.Fatalf("idx_docs_zip after reopen = %+v", idxZip)
	}
	idxLower, _, ok := reloaded.Index("idx_docs_lower_name")
	if !ok || !idxLower.Unique || len(idxLower.Keys) != 1 || idxLower.Keys[0].Expr == nil {
		t.Fatalf("idx_docs_lower_name after reopen = %+v", idxLower)
	}
	idxJSON, _, ok := reloaded.Index("idx_docs_json_kind")
	if !ok || len(idxJSON.Keys) != 1 || idxJSON.Keys[0].Expr == nil || idxJSON.Keys[0].ExprText == "" {
		t.Fatalf("idx_docs_json_kind after reopen = %+v", idxJSON)
	}
}

func TestSchemaBuilderParityAndCatalogEdgeChecks(t *testing.T) {
	// 1. Builder.Build enforces CHECK purity (including rejecting date.now) while DEFAULT date.now stays valid.
	{
		b := NewBuilder(1, 0)
		_ = b.AddTable(TableDef{
			Name:       "t_chk",
			RootPageID: 2,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "ts", Type: ir.TypeTimestamp, Nullable: true, CheckText: "ts <= date.now"},
			},
		})
		if _, err := b.Build(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("Builder volatile CHECK err = %v, want ErrInvalidSchema", err)
		}

		bDef := NewBuilder(1, 0)
		_ = bDef.AddTable(TableDef{
			Name:       "t_def",
			RootPageID: 2,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{
					Name:            "ts",
					Type:            ir.TypeTimestamp,
					DefaultExpr:     &ir.Call{Func: "std.date.now", Type: ir.TypeTimestamp},
					DefaultExprText: "date.now",
					HasDefault:      true,
				},
			},
		})
		if _, err := bDef.Build(); err != nil {
			t.Fatalf("Builder DEFAULT date.now unexpected err = %v", err)
		}
	}

	// 2. Builder.Build FK validation runs AFTER buildIndexes (allowing FKs referencing standalone UNIQUE indexes)
	// and rejects type mismatch / non-unique targets / invalid ON DELETE.
	{
		bOK := NewBuilder(1, 0)
		_ = bOK.AddTable(TableDef{
			Name:       "p",
			RootPageID: 2,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "code", Type: ir.TypeText, Nullable: false},
			},
		})
		_ = bOK.AddIndex(IndexDef{
			Name:       "uidx_p_code",
			TableName:  "p",
			RootPageID: 3,
			Unique:     true,
			Keys:       []IndexKeyDef{{ColumnName: "code", Segments: []string{"code"}}},
		})
		_ = bOK.AddTable(TableDef{
			Name:       "c",
			RootPageID: 4,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "p_code", Type: ir.TypeText, Nullable: false},
			},
			ForeignKeys: []ForeignKeyDef{{
				Name:             "fk_c_p_code",
				TableName:        "c",
				ColumnName:       "p_code",
				ReferencedTable:  "p",
				ReferencedColumn: "code",
				OnDelete:         "restrict",
			}},
		})
		if _, err := bOK.Build(); err != nil {
			t.Fatalf("Builder FK to standalone unique index err = %v", err)
		}

		bMismatch := NewBuilder(1, 0)
		_ = bMismatch.AddTable(TableDef{
			Name:       "p",
			RootPageID: 2,
			Columns:    []ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
		})
		_ = bMismatch.AddTable(TableDef{
			Name:       "c",
			RootPageID: 3,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "pid", Type: ir.TypeText},
			},
			ForeignKeys: []ForeignKeyDef{{
				Name:             "fk_bad",
				TableName:        "c",
				ColumnName:       "pid",
				ReferencedTable:  "p",
				ReferencedColumn: "id",
			}},
		})
		if _, err := bMismatch.Build(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("Builder FK type mismatch err = %v, want ErrInvalidSchema", err)
		}
	}

	// 3. Builder.Build index checks enforce duplicate Include and non-orderable/volatile expression keys.
	{
		bDupInc := NewBuilder(1, 0)
		_ = bDupInc.AddTable(TableDef{
			Name:       "t",
			RootPageID: 2,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "a", Type: ir.TypeInt},
			},
		})
		_ = bDupInc.AddIndex(IndexDef{
			Name:       "idx_dup_inc",
			TableName:  "t",
			RootPageID: 3,
			Keys:       []IndexKeyDef{{ColumnName: "id", Segments: []string{"id"}}},
			Include:    []string{"a", "A"},
		})
		if _, err := bDupInc.Build(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("Builder duplicate Include err = %v, want ErrInvalidSchema", err)
		}

		bJSONExpr := NewBuilder(1, 0)
		_ = bJSONExpr.AddTable(TableDef{
			Name:       "t",
			RootPageID: 2,
			Columns: []ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "meta", Type: ir.TypeJSON},
			},
		})
		_ = bJSONExpr.AddIndex(IndexDef{
			Name:       "idx_json_expr",
			TableName:  "t",
			RootPageID: 3,
			Keys:       []IndexKeyDef{{ExprText: "meta"}},
		})
		if _, err := bJSONExpr.Build(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("Builder non-orderable JSON expr key err = %v, want ErrInvalidSchema", err)
		}
	}

	// 4. validateExprPurity halts sibling traversal on first error.
	{
		twoBad := &ir.Binary{
			Left:  &ir.Param{Name: "1"},
			Right: &ir.RowRef{},
			Type:  ir.TypeBool,
		}
		err := validateExprPurity(twoBad, true, true)
		if err == nil || !strings.Contains(err.Error(), "bound parameters") {
			t.Fatalf("validateExprPurity err = %v, want first (bound parameters) error", err)
		}
	}

	// 5. DropEnum rejects enum referenced only inside Window.Order inside Group.Body.
	{
		ctx := t.Context()
		p, mgr := setupEmptyCatalogManager(t, "drop_enum_win.db")
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		w, err := mgr.BeginWrite(ctx, tx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		if _, err := w.CreateEnum(ctx, mustCompileStmt[*ir.CreateEnumStmt](
			t,
			`create enum Pri { lo = 0, hi = 1 }`,
			w.Current(),
		)); err != nil {
			t.Fatalf("CreateEnum Pri: %v", err)
		}
		if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
			t,
			`create table win_tasks { id = int primary_key, dept = text, score = int }`,
			w.Current(),
		)); err != nil {
			t.Fatalf("CreateTable win_tasks: %v", err)
		}
		if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
			Name:           "v_win_enum",
			CanonicalQuery: `from win_tasks | group { dept } (sort { Pri.hi == Pri.hi } | window (derive { rn = row_number }))`,
		}); err != nil {
			t.Fatalf("CreateView v_win_enum: %v", err)
		}
		if err := w.DropEnum(ctx, "Pri", false); !errors.Is(err, ErrDependency) {
			t.Fatalf("DropEnum(Pri) used inside Window.Order err = %v, want ErrDependency", err)
		}
		if err := w.DropView(ctx, "v_win_enum", false); err != nil {
			t.Fatalf("DropView v_win_enum: %v", err)
		}
		if err := w.DropEnum(ctx, "Pri", false); err != nil {
			t.Fatalf("DropEnum(Pri) after dropping view: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
}

func TestFormatTableCanonicalDDL_PopulatesDefaultExprText(t *testing.T) {
	b := NewBuilder(1, 0)
	if err := b.AddEnum(EnumDef{
		ID:      1,
		Name:    "Pri",
		Members: []ir.EnumMember{{Name: "lo", Value: 0}, {Name: "hi", Value: 1}},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddTable(TableDef{
		Name:       "items",
		RootPageID: 2,
		Columns: []ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{
				Name:       "tag",
				Type:       ir.TypeText,
				Nullable:   true,
				HasDefault: true,
				DefaultExpr: &ir.Call{
					Func: "std.to_text",
					Args: []ir.CallArg{{Value: &ir.EnumRef{EnumID: 1, TypeName: "Pri", Member: "hi"}}},
				},
			},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tbl, ok := cat.Table("items")
	if !ok {
		t.Fatal("missing items table")
	}
	if tbl.Columns[1].DefaultExprText == "" {
		t.Fatalf("DefaultExprText = %q, want populated from DefaultExpr", tbl.Columns[1].DefaultExprText)
	}
}

func TestWriteCatalog_DropTableErrDependency(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "drop_tbl_dep.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table parent { id = int primary_key }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable parent: %v", err)
	}
	if _, err := w.CreateTable(ctx, mustCompileStmt[*ir.CreateTableStmt](
		t,
		`create table child { id = int primary_key, pid = int references parent (id) }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateTable child: %v", err)
	}
	if _, err := w.CreateView(ctx, &ir.CreateViewStmt{
		Name:           "v_child",
		CanonicalQuery: `from child | select { id }`,
	}); err != nil {
		t.Fatalf("CreateView v_child: %v", err)
	}
	if _, err := w.DropTable(ctx, "parent", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropTable(parent) with FK err = %v, want ErrDependency", err)
	}
	if _, err := w.DropTable(ctx, "child", false); !errors.Is(err, ErrDependency) {
		t.Fatalf("DropTable(child) with view err = %v, want ErrDependency", err)
	}
	_ = tx.Rollback()
}
