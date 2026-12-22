package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestFlushSequences_SavepointRollbackRestoresDirtyState(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "seq_sp_rollback.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	wc, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	if _, err := wc.CreateTable(ctx, &ir.CreateTableStmt{
		Name: "t_seq",
		Columns: []ir.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, AutoIncrement: true},
		},
	}); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit setup: %v", err)
	}

	// Simulate group commit: wc1 stages a sequence val, then a nested savepoint
	// calls FlushBeforeCommit and rolls back. wc1's watermark must still persist.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	wc1, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("mgr.BeginWrite wc1: %v", err)
	}
	if _, err := wc1.NextSequenceVal(ctx, "t_seq"); err != nil {
		t.Fatalf("NextSequenceVal: %v", err)
	}
	if err := tx2.Savepoint(ctx, "inner"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	if err := tx2.FlushBeforeCommit(ctx); err != nil {
		t.Fatalf("FlushBeforeCommit: %v", err)
	}
	if err := tx2.RollbackTo(ctx, "inner"); err != nil {
		t.Fatalf("RollbackTo: %v", err)
	}
	if err := tx2.ReleaseSavepoint("inner"); err != nil {
		t.Fatalf("ReleaseSavepoint: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit tx2: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		wm, ok, rerr := ReadSequenceWatermark(ctx, rtx, "t_seq")
		if rerr != nil {
			return rerr
		}
		if !ok || wm != 1 {
			t.Fatalf("t_seq watermark = (%d, %v), want (1, true)", wm, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	// Exact db/stmt ordering: caller B calls w.RollbackTo before tx.RollbackTo after FlushBeforeCommit.
	// FlushSequences' rollback hook must NOT resurrect caller B's rolled-back sequence or DDL.
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx3: %v", err)
	}
	wc3, err := mgr.BeginWrite(ctx, tx3)
	if err != nil {
		t.Fatalf("mgr.BeginWrite wc3: %v", err)
	}
	if _, err := wc3.NextSequenceVal(ctx, "t_seq"); err != nil { // val = 2
		t.Fatalf("NextSequenceVal A: %v", err)
	}
	if err := wc3.Savepoint("spB"); err != nil {
		t.Fatalf("wc3.Savepoint: %v", err)
	}
	if err := tx3.Savepoint(ctx, "spB"); err != nil {
		t.Fatalf("tx3.Savepoint: %v", err)
	}
	if _, err := wc3.NextSequenceVal(ctx, "t_seq"); err != nil { // val = 3 (rolled back)
		t.Fatalf("NextSequenceVal B: %v", err)
	}
	if _, err := wc3.CreateTable(ctx, &ir.CreateTableStmt{
		Name:    "leaked_tbl",
		Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	}); err != nil {
		t.Fatalf("CreateTable leaked_tbl: %v", err)
	}
	if err := tx3.FlushBeforeCommit(ctx); err != nil {
		t.Fatalf("FlushBeforeCommit spB: %v", err)
	}
	if err := wc3.RollbackTo("spB"); err != nil {
		t.Fatalf("wc3.RollbackTo: %v", err)
	}
	if err := tx3.RollbackTo(ctx, "spB"); err != nil {
		t.Fatalf("tx3.RollbackTo: %v", err)
	}
	if err := tx3.ReleaseSavepoint("spB"); err != nil {
		t.Fatalf("tx3.ReleaseSavepoint: %v", err)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatalf("Commit tx3: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		wm, ok, rerr := ReadSequenceWatermark(ctx, rtx, "t_seq")
		if rerr != nil {
			return rerr
		}
		if !ok || wm != 2 {
			t.Fatalf("t_seq watermark after spB rollback = (%d, %v), want (2, true)", wm, ok)
		}
		cat, cerr := LoadCatalogFromReader(ctx, rtx)
		if cerr != nil {
			return cerr
		}
		if _, exists := cat.Table("leaked_tbl"); exists {
			t.Fatal("leaked_tbl resurrected after savepoint rollback")
		}
		return nil
	}); err != nil {
		t.Fatalf("View tx3: %v", err)
	}
}

func TestBuiltinPrimitiveTypeShadowingRejected(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "prim_shadow.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	for _, name := range []string{
		"bool", "int", "INT", "float", "text", "blob", "date", "time", "timestamp", "uuid", "json",
		"array", "range", "func", "relation", "transform",
	} {
		if _, err := w.CreateEnum(ctx, &ir.CreateEnumStmt{
			Name:    name,
			Members: []ir.EnumMember{{Name: "a", Value: 1}},
		}); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("CreateEnum(%q) err = %v, want ErrInvalidSchema", name, err)
		}
		if _, err := w.CreateType(ctx, &ir.CreateTypeStmt{
			Name:   name,
			Fields: []ir.TypeField{{Name: "x", Type: ir.TypeInt}},
		}); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("CreateType(%q) err = %v, want ErrInvalidSchema", name, err)
		}
	}

	// Builder.Build must also reject shadowing and resolveTypeRef must reject kind mismatches.
	bEnum := NewBuilder(1, 0)
	_ = bEnum.AddEnum(EnumDef{ID: 1, Name: "int", Members: []ir.EnumMember{{Name: "a", Value: 1}}})
	if _, err := bEnum.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("Builder enum named int err = %v, want ErrInvalidSchema", err)
	}

	bComp := NewBuilder(1, 0)
	_ = bComp.AddType(CompositeDef{
		Name:   "text",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "x", Type: ir.TypeInt}},
	})
	if _, err := bComp.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("Builder type named text err = %v, want ErrInvalidSchema", err)
	}

	// Kind mismatch: TypeEnum -> composite, TypeInt -> enum, and TypeComposite -> enum must fail.
	bKind := NewBuilder(1, 0)
	_ = bKind.AddEnum(EnumDef{ID: 1, Name: "Color", Members: []ir.EnumMember{{Name: "red", Value: 0}}})
	_ = bKind.AddType(CompositeDef{
		Name:   "Addr",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "city", Type: ir.TypeText}},
	})
	cat, err := bKind.Build()
	if err != nil {
		t.Fatalf("build Addr: %v", err)
	}
	if _, _, _, _, err := resolveTypeRef(cat, ir.TypeEnum, "Addr"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("resolveTypeRef(TypeEnum, Addr) err = %v, want ErrInvalidSchema", err)
	}
	if _, _, _, _, err := resolveTypeRef(cat, ir.TypeInt, "Color"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("resolveTypeRef(TypeInt, Color) err = %v, want ErrInvalidSchema", err)
	}
	if _, _, _, _, err := resolveTypeRef(cat, ir.TypeComposite, "Color"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("resolveTypeRef(TypeComposite, Color) err = %v, want ErrInvalidSchema", err)
	}
	if _, _, _, _, err := resolveTypeRef(cat, ir.TypeComposite, "missing"); err != nil {
		t.Fatalf("forward ref composite should return ready=false, got err = %v", err)
	}
}

func TestCompositeDAGDepthCycleAndMemoization(t *testing.T) {
	// 1. Two-hop cycle A -> B -> A through Builder.Build must return ErrTypeCycle.
	bCyc := NewBuilder(1, 0)
	_ = bCyc.AddType(CompositeDef{
		Name:   "A",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "b", Type: ir.TypeComposite, TypeName: "B"}},
	})
	_ = bCyc.AddType(CompositeDef{
		Name:   "B",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "a", Type: ir.TypeComposite, TypeName: "A"}},
	})
	if _, err := bCyc.Build(); !errors.Is(err, ErrTypeCycle) {
		t.Fatalf("2-hop cycle err = %v, want ErrTypeCycle", err)
	}

	// 2. Chain deeper than record.MaxStructDepth must be rejected.
	bDeep := NewBuilder(1, 0)
	_ = bDeep.AddType(CompositeDef{
		Name:   "d0",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "v", Type: ir.TypeInt}},
	})
	for i := 1; i <= record.MaxStructDepth+1; i++ {
		_ = bDeep.AddType(CompositeDef{
			Name: fmt.Sprintf("d%d", i),
			Fields: []CompositeFieldDef{
				{FieldID: 1, Name: "next", Type: ir.TypeComposite, TypeName: fmt.Sprintf("d%d", i-1)},
			},
		})
	}
	if _, err := bDeep.Build(); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("deep chain err = %v, want ErrInvalidSchema", err)
	}

	// 3. 25-level binary diamond DAG must be rejected or finish quickly (bounded + memoized).
	bDag := NewBuilder(1, 0)
	_ = bDag.AddType(CompositeDef{
		Name:   "t0",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "x", Type: ir.TypeInt}},
	})
	for i := 1; i <= 25; i++ {
		prev := fmt.Sprintf("t%d", i-1)
		_ = bDag.AddType(CompositeDef{
			Name: fmt.Sprintf("t%d", i),
			Fields: []CompositeFieldDef{
				{FieldID: 1, Name: "a", Type: ir.TypeComposite, TypeName: prev},
				{FieldID: 2, Name: "b", Type: ir.TypeComposite, TypeName: prev},
			},
		})
	}
	bDag.AddTable(TableDef{
		Name: "dag_tbl",
		Columns: []ColumnDef{
			{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{ColumnID: 2, Name: "v", Type: ir.TypeComposite, TypeName: "t25"},
		},
	})
	done := make(chan error, 1)
	go func() {
		cat, err := bDag.Build()
		if err == nil {
			cat.Composite("t25")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("diamond DAG err = %v, want ErrInvalidSchema (exceeds expansion limit)", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("diamond DAG timed out (missing memoization / expansion budget)")
	}

	// 4. Standalone DAG (without AddTable) must return ok=false from Catalog.Composite without caching truncated fields.
	bStandalone := NewBuilder(1, 0)
	_ = bStandalone.AddType(CompositeDef{
		Name:   "s0",
		Fields: []CompositeFieldDef{{FieldID: 1, Name: "x", Type: ir.TypeInt}},
	})
	for i := 1; i <= 25; i++ {
		prev := fmt.Sprintf("s%d", i-1)
		_ = bStandalone.AddType(CompositeDef{
			Name: fmt.Sprintf("s%d", i),
			Fields: []CompositeFieldDef{
				{FieldID: 1, Name: "a", Type: ir.TypeComposite, TypeName: prev},
				{FieldID: 2, Name: "b", Type: ir.TypeComposite, TypeName: prev},
			},
		})
	}
	standaloneCat, err := bStandalone.Build()
	if err != nil {
		t.Fatalf("standalone diamond build err = %v", err)
	}
	if cols, ok := standaloneCat.Composite("s25"); ok {
		t.Fatalf("standaloneCat.Composite(s25) = (%v, true), want (nil, false) on budget exhaustion", cols)
	}
}

func TestCollectPipelineRefs_ExcludesSubqueryJoinAlias(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "view_refs.db")

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	for _, tbl := range []string{"orders", "items", "decoy"} {
		if _, err := w.CreateTable(ctx, &ir.CreateTableStmt{
			Name: tbl,
			Columns: []ir.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "val", Type: ir.TypeInt},
			},
		}); err != nil {
			t.Fatalf("CreateTable %s: %v", tbl, err)
		}
	}
	stmts, err := prql.Compile(
		"create view v_join = (from orders | join decoy = (from items) (orders.id == decoy.id) | select { orders.id })",
		w.staged,
	)
	if err != nil {
		t.Fatalf("Compile view: %v", err)
	}
	vdef, err := w.CreateView(ctx, stmts[0].(*ir.CreateViewStmt))
	if err != nil {
		t.Fatalf("CreateView: %v", err)
	}
	for _, ref := range vdef.ReferencedObjects {
		if strings.EqualFold(ref, "decoy") {
			t.Fatalf("ReferencedObjects erroneously included join alias %q: %v", ref, vdef.ReferencedObjects)
		}
	}
	if _, err := w.RenameTable(ctx, "decoy", "decoy_renamed"); err != nil {
		t.Fatalf("RenameTable unrelated decoy failed: %v", err)
	}
}

func TestWrapCatalogErr_PreservesNonCorruptionErrors(t *testing.T) {
	if err := wrapCatalogErr(t.Context(), ErrCorruptCatalog); !errors.Is(
		err, ErrCorruptCatalog,
	) || err.Error() != ErrCorruptCatalog.Error() {
		t.Fatalf("wrapCatalogErr(ErrCorruptCatalog) = %v, want ErrCorruptCatalog directly (no double wrap)", err)
	}
	if err := wrapCatalogErr(t.Context(), btree.ErrCorruptTree); !errors.Is(err, ErrCorruptCatalog) {
		t.Fatalf("ErrCorruptTree = %v, want ErrCorruptCatalog", err)
	}
	if err := wrapCatalogErr(t.Context(), page.ErrCorruptPage); !errors.Is(err, ErrCorruptCatalog) {
		t.Fatalf("ErrCorruptPage = %v, want ErrCorruptCatalog", err)
	}
	for _, nonCorrupt := range []error{
		pager.ErrBufferPoolExhausted,
		pager.ErrTxClosed,
		errors.New("transient io error"),
	} {
		got := wrapCatalogErr(t.Context(), nonCorrupt)
		if errors.Is(got, ErrCorruptCatalog) {
			t.Fatalf("wrapCatalogErr(%v) erroneously wrapped with ErrCorruptCatalog: %v", nonCorrupt, got)
		}
		if !errors.Is(got, nonCorrupt) {
			t.Fatalf("wrapCatalogErr(%v) lost original error: %v", nonCorrupt, got)
		}
	}
}

type failingRollbackRW struct {
	pager.PageReadWriter
	sb            page.SuperblockMeta
	saveErr       error
	rollErr       error
	releaseErr    error
	releaseCalled bool
}

func (f *failingRollbackRW) Savepoint(context.Context, string) error { return f.saveErr }
func (f *failingRollbackRW) RollbackTo(context.Context, string) error {
	return f.rollErr
}

func (f *failingRollbackRW) ReleaseSavepoint(string) error {
	f.releaseCalled = true
	return f.releaseErr
}

func (f *failingRollbackRW) TotalPages() uint32              { return 10 }
func (f *failingRollbackRW) UsableSize() int                 { return page.PageSize }
func (f *failingRollbackRW) Superblock() page.SuperblockMeta { return f.sb }
func (f *failingRollbackRW) ReadPage(context.Context, page.ID) (pager.PageView, error) {
	return pager.PageView{}, errors.New("read boom")
}

func TestSavepointNilCtxAndErrorPropagation(t *testing.T) {
	origErr := errors.New("ddl boom")
	rbErr := pager.ErrPinnedPages
	relErr := errors.New("release boom")

	origCat := NewEmptyCatalog(1, 0)
	rw := &failingRollbackRW{rollErr: rbErr}
	wc := &WriteCatalog{
		rw:     rw,
		staged: origCat,
	}
	var nilCtx context.Context
	err := wc.withTxSavepoint(nilCtx, func() error {
		wc.staged = NewEmptyCatalog(2, 0)
		return origErr
	})
	if !errors.Is(err, origErr) || !errors.Is(err, rbErr) {
		t.Fatalf("withTxSavepoint err = %v, want joined origErr + rbErr", err)
	}
	if rw.releaseCalled {
		t.Fatal("withTxSavepoint called ReleaseSavepoint after failed RollbackTo")
	}
	// Because RollbackTo failed, in-memory staged state must NOT be silently restored.
	if wc.staged.Epoch() != 2 {
		t.Fatalf("wc.staged.Epoch() = %d, want 2 (rollback failed)", wc.staged.Epoch())
	}

	// writeCatalogToSysSchema with failing RollbackTo must join orig + rbErr and NOT call ReleaseSavepoint.
	if got := withoutCancelCtx(nilCtx); got == nil {
		t.Fatal("withoutCancelCtx(nil) returned nil")
	}
	rw2 := &failingRollbackRW{
		sb:         page.SuperblockMeta{SchemaRootPageID: 2},
		rollErr:    rbErr,
		releaseErr: relErr,
	}
	_, err = writeCatalogToSysSchema(t.Context(), rw2, origCat)
	if !errors.Is(err, rbErr) || !strings.Contains(err.Error(), "read boom") {
		t.Fatalf("writeCatalogToSysSchema err = %v, want joined read boom + rbErr", err)
	}
	if rw2.releaseCalled {
		t.Fatal("writeCatalogToSysSchema called ReleaseSavepoint after failed RollbackTo")
	}
}
