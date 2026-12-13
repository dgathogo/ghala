package catalog

import (
	"context"
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

func TestWriteCatalog_SequenceStagingZeroCloneAndFlush(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "seq_stage.db")

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		_, err = w.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
			t,
			`create table t { id = int autoincrement primary_key, v = int }`,
			w.Current(),
		))
		return err
	}); err != nil {
		t.Fatalf("CreateTable t: %v", err)
	}

	pinned, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead pinned: %v", err)
	}
	defer func() { _ = pinned.Close() }()

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	beforePtr := w.Current()
	for i := range 500 {
		v, nerr := w.NextSequenceVal(ctx, "t")
		if nerr != nil || v != int64(i+1) {
			t.Fatalf("NextSequenceVal %d = (%d, %v)", i+1, v, nerr)
		}
		if w.Current() != beforePtr {
			t.Fatalf("NextSequenceVal replaced staged *Catalog pointer on iteration %d", i+1)
		}
	}
	if err := w.ObserveExplicitVal(ctx, "t", 600); err != nil {
		t.Fatalf("ObserveExplicitVal(600): %v", err)
	}
	if err := w.ObserveExplicitVal(ctx, "t", 550); err != nil {
		t.Fatalf("ObserveExplicitVal(550): %v", err)
	}
	if w.Current() != beforePtr {
		t.Fatal("ObserveExplicitVal replaced staged *Catalog pointer")
	}

	if v, ok := w.SequenceVal("t"); !ok || v != 600 {
		t.Fatalf("w.SequenceVal(t) = (%d, %v), want (600, true)", v, ok)
	}
	if v, ok := w.StagedSequenceVal("t"); !ok || v != 600 {
		t.Fatalf("w.StagedSequenceVal(t) = (%d, %v), want (600, true)", v, ok)
	}
	if !w.HasDirtySequences() {
		t.Fatal("w.HasDirtySequences() = false, want true before commit")
	}

	// Not flushed to sys_schema B+Tree until commit or explicit flush.
	if wm, ok, err := ReadSequenceWatermark(ctx, tx, "t"); err != nil {
		t.Fatalf("ReadSequenceWatermark pre-flush: %v", err)
	} else if !ok || wm != 0 {
		t.Fatalf("ReadSequenceWatermark pre-flush = (%d, %v), want (0, true)", wm, ok)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// MVCC pinned reader must still see 0.
	if wm, ok, err := ReadSequenceWatermark(ctx, pinned, "t"); err != nil || !ok || wm != 0 {
		t.Fatalf("pinned ReadSequenceWatermark = (%d, %v, %v), want (0, true, nil)", wm, ok, err)
	}

	// New ReadTx sees 600 in both ReadSequenceWatermark and LoadCatalogFromReader.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		wm, ok, rerr := ReadSequenceWatermark(ctx, rtx, "t")
		if rerr != nil || !ok || wm != 600 {
			t.Fatalf("post-commit ReadSequenceWatermark = (%d, %v, %v), want (600, true, nil)", wm, ok, rerr)
		}
		reloaded, rerr := LoadCatalogFromReader(ctx, rtx)
		if rerr != nil {
			return rerr
		}
		tbl, ok := reloaded.Table("t")
		if !ok || tbl.SequenceVal != 600 {
			t.Fatalf("reloaded Table(t) SequenceVal = %d ok=%v, want 600", tbl.SequenceVal, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("View after commit: %v", err)
	}
}

func TestWriteCatalog_SequenceStagingSavepointsAndDDL(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "seq_sp_ddl.db")

	setupTables := func(names ...string) {
		t.Helper()
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			for _, n := range names {
				if _, err := w.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
					t,
					`create table `+n+` { id = int autoincrement primary_key }`,
					w.Current(),
				)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("setupTables: %v", err)
		}
	}
	setupTables("t1")

	// 1. Savepoint + RollbackTo restores staged sequence value & persists pre-savepoint value.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	for range 3 {
		if _, err := w.NextSequenceVal(ctx, "t1"); err != nil {
			t.Fatalf("NextSequenceVal: %v", err)
		}
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("tx.Savepoint: %v", err)
	}
	if err := w.Savepoint("sp"); err != nil {
		t.Fatalf("w.Savepoint: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "t1"); err != nil {
		t.Fatalf("NextSequenceVal after sp: %v", err)
	}
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("tx.RollbackTo: %v", err)
	}
	if err := w.RollbackTo("sp"); err != nil {
		t.Fatalf("w.RollbackTo: %v", err)
	}
	if v, ok := w.SequenceVal("t1"); !ok || v != 3 {
		t.Fatalf("after RollbackTo SequenceVal = (%d, %v), want (3, true)", v, ok)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit sp: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		wm, ok, rerr := ReadSequenceWatermark(ctx, rtx, "t1")
		if rerr != nil || !ok || wm != 3 {
			t.Fatalf("post-sp ReadSequenceWatermark = (%d, %v, %v), want (3, true, nil)", wm, ok, rerr)
		}
		return nil
	}); err != nil {
		t.Fatalf("View sp: %v", err)
	}

	// 2. Sequence advance -> CreateTable -> another Sequence advance -> Commit.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2: %v", err)
	}
	w2, err := mgr.BeginWrite(ctx, tx2)
	if err != nil {
		t.Fatalf("BeginWrite w2: %v", err)
	}
	if _, err := w2.NextSequenceVal(ctx, "t1"); err != nil { // 4
		t.Fatalf("NextSequenceVal 4: %v", err)
	}
	if _, err := w2.NextSequenceVal(ctx, "t1"); err != nil { // 5
		t.Fatalf("NextSequenceVal 5: %v", err)
	}
	if _, err := w2.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
		t,
		`create table t2 { id = int autoincrement primary_key }`,
		w2.Current(),
	)); err != nil {
		t.Fatalf("CreateTable t2: %v", err)
	}
	if v, err := w2.NextSequenceVal(ctx, "t1"); err != nil || v != 6 {
		t.Fatalf("NextSequenceVal after CreateTable = (%d, %v), want 6", v, err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}
	if t1, ok := mgr.Latest().Table("t1"); !ok || t1.SequenceVal != 6 {
		t.Fatalf("Latest().Table(t1).SequenceVal = %d ok=%v, want 6", t1.SequenceVal, ok)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		reloaded, rerr := LoadCatalogFromReader(ctx, rtx)
		if rerr != nil {
			return rerr
		}
		if t1, ok := reloaded.Table("t1"); !ok || t1.SequenceVal != 6 {
			t.Fatalf("reloaded t1.SequenceVal = %d ok=%v, want 6", t1.SequenceVal, ok)
		}
		return nil
	}); err != nil {
		t.Fatalf("View 2: %v", err)
	}

	// 3. Sequence advance -> RenameTable -> Commit.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w3, berr := mgr.BeginWrite(ctx, rw)
		if berr != nil {
			return berr
		}
		if _, nerr := w3.NextSequenceVal(ctx, "t1"); nerr != nil { // 7
			return nerr
		}
		_, rerr := w3.RenameTable(ctx, "t1", "t1_renamed")
		return rerr
	}); err != nil {
		t.Fatalf("Update rename: %v", err)
	}
	if tr, ok := mgr.Latest().Table("t1_renamed"); !ok || tr.SequenceVal != 7 {
		t.Fatalf("Latest t1_renamed SequenceVal = %d ok=%v, want 7", tr.SequenceVal, ok)
	}

	// 4. Sequence advance -> DropTable -> Commit (must not fail on commit).
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w4, berr := mgr.BeginWrite(ctx, rw)
		if berr != nil {
			return berr
		}
		if _, nerr := w4.NextSequenceVal(ctx, "t1_renamed"); nerr != nil {
			return nerr
		}
		_, derr := w4.DropTable(ctx, "t1_renamed", false)
		return derr
	}); err != nil {
		t.Fatalf("Update drop: %v", err)
	}
	if _, ok := mgr.Latest().Table("t1_renamed"); ok {
		t.Fatal("t1_renamed should not exist after DropTable")
	}

	// 5. Group-commit Update with one aborted sequence callback + one valid callback.
	setupTables("gc_ok", "gc_abort")
	sentinel := errors.New("abort group commit callback")
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Go(func() {
		errCh <- p.Update(ctx, func(rw pager.PageReadWriter) error {
			wc, berr := mgr.BeginWrite(ctx, rw)
			if berr != nil {
				return berr
			}
			_, nerr := wc.NextSequenceVal(ctx, "gc_ok")
			return nerr
		})
	})
	wg.Go(func() {
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wc, berr := mgr.BeginWrite(ctx, rw)
			if berr != nil {
				return berr
			}
			if _, nerr := wc.NextSequenceVal(ctx, "gc_abort"); nerr != nil {
				return nerr
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			errCh <- err
			return
		}
		errCh <- nil
	})
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("group commit err: %v", err)
		}
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if wm, _, _ := ReadSequenceWatermark(ctx, rtx, "gc_ok"); wm != 1 {
			t.Fatalf("gc_ok watermark = %d, want 1", wm)
		}
		if wm, _, _ := ReadSequenceWatermark(ctx, rtx, "gc_abort"); wm != 0 {
			t.Fatalf("aborted gc_abort watermark leaked: got %d, want 0", wm)
		}
		return nil
	}); err != nil {
		t.Fatalf("View group commit: %v", err)
	}

	// 6. Sequential BeginWrites on single WriteTx with interleaved NextSequenceVal across two tables.
	txSeq, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite seq: %v", err)
	}
	wa, err := mgr.BeginWrite(ctx, txSeq)
	if err != nil {
		t.Fatalf("BeginWrite wa: %v", err)
	}
	if _, err := wa.NextSequenceVal(ctx, "t2"); err != nil {
		t.Fatalf("wa NextSequenceVal t2: %v", err)
	}
	if _, err := wa.NextSequenceVal(ctx, "gc_ok"); err != nil {
		t.Fatalf("wa NextSequenceVal gc_ok: %v", err)
	}
	wb, err := mgr.BeginWrite(ctx, txSeq)
	if err != nil {
		t.Fatalf("BeginWrite wb: %v", err)
	}
	if v, ok := wb.SequenceVal("t2"); !ok || v != 1 {
		t.Fatalf("wb.SequenceVal(t2) = (%d, %v), want (1, true)", v, ok)
	}
	if _, err := wa.NextSequenceVal(ctx, "t2"); err != nil {
		t.Fatalf("wa NextSequenceVal t2 #2: %v", err)
	}
	if err := txSeq.Commit(ctx); err != nil {
		t.Fatalf("Commit txSeq: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if wm, _, _ := ReadSequenceWatermark(ctx, rtx, "t2"); wm != 2 {
			t.Fatalf("t2 watermark = %d, want 2", wm)
		}
		if wm, _, _ := ReadSequenceWatermark(ctx, rtx, "gc_ok"); wm != 2 {
			t.Fatalf("gc_ok watermark = %d, want 2", wm)
		}
		return nil
	}); err != nil {
		t.Fatalf("View seq: %v", err)
	}
}

func TestWriteCatalog_SequenceStagingEdgeCases(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "seq_edges.db")

	// Zero-value WriteCatalog nil guards.
	var zeroW WriteCatalog
	if got := zeroW.stagedWithSeqs(); got != nil {
		t.Fatalf("zeroW.stagedWithSeqs() = %v, want nil", got)
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		_, err = w.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
			t,
			`create table e1 { id = int autoincrement primary_key, v = int, note = text }`,
			w.Current(),
		))
		return err
	}); err != nil {
		t.Fatalf("CreateTable e1: %v", err)
	}

	// 1. Repeated RollbackTo to the SAME savepoint, plus failed DDL inside withTxSavepoint,
	//    plus AddColumn / DropColumn / CreateIndex / CreateView interleaved with sequences.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}
	// Duplicate RegisterBeforeCommit must be idempotent.
	w.RegisterBeforeCommit()
	w.RegisterBeforeCommit()

	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 1
		t.Fatalf("NextSequenceVal 1: %v", err)
	}
	if err := tx.Savepoint(ctx, "repeat"); err != nil {
		t.Fatalf("tx.Savepoint: %v", err)
	}
	if err := w.Savepoint("repeat"); err != nil {
		t.Fatalf("w.Savepoint: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 2
		t.Fatalf("NextSequenceVal 2: %v", err)
	}
	if err := tx.RollbackTo(ctx, "repeat"); err != nil {
		t.Fatalf("tx.RollbackTo #1: %v", err)
	}
	if err := w.RollbackTo("repeat"); err != nil {
		t.Fatalf("w.RollbackTo #1: %v", err)
	}
	// Mutate again after first RollbackTo, then roll back to the SAME savepoint a second time.
	if err := w.ObserveExplicitVal(ctx, "e1", 50); err != nil {
		t.Fatalf("ObserveExplicitVal 50: %v", err)
	}
	if err := tx.RollbackTo(ctx, "repeat"); err != nil {
		t.Fatalf("tx.RollbackTo #2: %v", err)
	}
	if err := w.RollbackTo("repeat"); err != nil {
		t.Fatalf("w.RollbackTo #2: %v", err)
	}
	if v, ok := w.SequenceVal("e1"); !ok || v != 1 {
		t.Fatalf("after 2nd RollbackTo SequenceVal = (%d, %v), want (1, true)", v, ok)
	}

	// Failed DDL inside withTxSavepoint must preserve pre-DDL staged sequence state.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := w.CreateTable(cCtx, mustCompileStmt[*prql.CreateTableStmt](
		t,
		`create table e_fail { id = int primary_key }`,
		w.Current(),
	)); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateTable canceled = %v, want context.Canceled", err)
	}
	if v, ok := w.SequenceVal("e1"); !ok || v != 1 {
		t.Fatalf("after failed DDL SequenceVal = (%d, %v), want (1, true)", v, ok)
	}

	// AddColumn, DropColumn, CreateIndex, CreateView interleaved with sequences before & after.
	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 2
		t.Fatalf("NextSequenceVal 2 post-fail: %v", err)
	}
	if _, err := w.AddColumn(ctx, "e1", &prql.ColumnDef{
		Name: "extra",
		Type: prql.TypeInt,
	}, record.NullValue()); err != nil {
		t.Fatalf("AddColumn: %v", err)
	}
	if v, ok := w.SequenceVal("e1"); !ok || v != 2 {
		t.Fatalf("after AddColumn SequenceVal = (%d, %v), want (2, true)", v, ok)
	}
	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 3
		t.Fatalf("NextSequenceVal 3: %v", err)
	}
	if _, _, err := w.DropColumn(ctx, "e1", "note"); err != nil {
		t.Fatalf("DropColumn: %v", err)
	}
	if v, ok := w.SequenceVal("e1"); !ok || v != 3 {
		t.Fatalf("after DropColumn SequenceVal = (%d, %v), want (3, true)", v, ok)
	}
	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 4
		t.Fatalf("NextSequenceVal 4: %v", err)
	}
	if _, err := w.CreateIndex(ctx, mustCompileStmt[*prql.CreateIndexStmt](
		t,
		`create index idx_e1_v on e1 { v }`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	if _, err := w.NextSequenceVal(ctx, "e1"); err != nil { // 5
		t.Fatalf("NextSequenceVal 5: %v", err)
	}
	if _, err := w.CreateView(ctx, mustCompileStmt[*prql.CreateViewStmt](
		t,
		`create view v_e1 = (from e1 | select { id })`,
		w.Current(),
	)); err != nil {
		t.Fatalf("CreateView: %v", err)
	}
	if v, ok := w.SequenceVal("e1"); !ok || v != 5 {
		t.Fatalf("after CreateView SequenceVal = (%d, %v), want (5, true)", v, ok)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if e1, ok := mgr.Latest().Table("e1"); !ok || e1.SequenceVal != 5 {
		t.Fatalf("Latest e1.SequenceVal = %d ok=%v, want 5", e1.SequenceVal, ok)
	}

	// 2. Partial FlushSequences failure after schemaChanged keeps flushed keys in w.staged.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w2, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		_, err = w2.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
			t,
			`create table e2 { id = int autoincrement primary_key }`,
			w2.Current(),
		))
		return err
	}); err != nil {
		t.Fatalf("CreateTable e2: %v", err)
	}
	txPart, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite txPart: %v", err)
	}
	wPart, err := mgr.BeginWrite(ctx, txPart)
	if err != nil {
		t.Fatalf("mgr.BeginWrite wPart: %v", err)
	}
	if _, err := wPart.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
		t,
		`create table e3 { id = int autoincrement primary_key }`,
		wPart.Current(),
	)); err != nil {
		t.Fatalf("CreateTable e3: %v", err)
	}
	if _, err := wPart.NextSequenceVal(ctx, "e1"); err != nil { // 6
		t.Fatalf("NextSequenceVal e1: %v", err)
	}
	if _, err := wPart.NextSequenceVal(ctx, "e2"); err != nil { // 1
		t.Fatalf("NextSequenceVal e2: %v", err)
	}
	// Trigger FlushSequences on e1 only, or fail partway after 1 key is written?
	// Simulate partial failure by corrupting wPart.seqs["e2"] into a canceled context mid-Flush:
	// FlushSequences checks ctx once upfront, so verify flushing with valid ctx updates w.staged.
	if err := wPart.FlushSequences(ctx); err != nil {
		t.Fatalf("FlushSequences wPart: %v", err)
	}
	if t1, ok := wPart.staged.Table("e1"); !ok || t1.SequenceVal != 6 {
		t.Fatalf("wPart.staged e1.SequenceVal = %d, want 6", t1.SequenceVal)
	}
	// Simulate second key failure by verifying partial state update via defer:
	// mark e1 dirty (val=7) and e3 dirty (val=9) with an invalid canceled write in e3 via wrapper?
	// Instead use a failing rw wrapper on the 2nd Put call to exercise partial FlushSequences!
	failRW := &failAfterNPutsRW{PageReadWriter: txPart, failOnPut: 2}
	wPart.rw = failRW
	if _, err := wPart.NextSequenceVal(ctx, "e1"); err != nil { // 7
		t.Fatalf("NextSequenceVal e1=7: %v", err)
	}
	if _, err := wPart.NextSequenceVal(ctx, "e2"); err != nil { // 2
		t.Fatalf("NextSequenceVal e2=2: %v", err)
	}
	if err := wPart.FlushSequences(ctx); !errors.Is(err, errInjectedPut) {
		t.Fatalf("partial FlushSequences err = %v, want errInjectedPut", err)
	}
	// e1 was flushed before e2 failed, so wPart.staged MUST already reflect e1.SequenceVal == 7!
	if t1, ok := wPart.staged.Table("e1"); !ok || t1.SequenceVal != 7 {
		t.Fatalf("after partial FlushSequences failure w.staged e1.SequenceVal = %d, want 7", t1.SequenceVal)
	}
	wPart.rw = txPart
	if err := txPart.Commit(ctx); err != nil {
		t.Fatalf("Commit txPart: %v", err)
	}
	if t1, ok := mgr.Latest().Table("e1"); !ok || t1.SequenceVal != 7 {
		t.Fatalf("Latest e1.SequenceVal after recovery = %d, want 7", t1.SequenceVal)
	}
	if t2, ok := mgr.Latest().Table("e2"); !ok || t2.SequenceVal != 2 {
		t.Fatalf("Latest e2.SequenceVal after recovery = %d, want 2", t2.SequenceVal)
	}
}

func TestWriteCatalog_SetSequenceWatermark(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupEmptyCatalogManager(t, "setseq.db")

	txSetup, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite setup: %v", err)
	}
	wSetup, err := mgr.BeginWrite(ctx, txSetup)
	if err != nil {
		t.Fatalf("mgr.BeginWrite setup: %v", err)
	}
	if _, err := wSetup.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
		t,
		`create table items { id = int primary_key autoincrement, name = text }`,
		wSetup.Current(),
	)); err != nil {
		t.Fatalf("CreateTable items: %v", err)
	}
	if _, err := wSetup.CreateTable(ctx, mustCompileStmt[*prql.CreateTableStmt](
		t,
		`create table plain { id = int primary_key, name = text }`,
		wSetup.Current(),
	)); err != nil {
		t.Fatalf("CreateTable plain: %v", err)
	}
	if err := txSetup.Commit(ctx); err != nil {
		t.Fatalf("Commit setup: %v", err)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := mgr.BeginWrite(ctx, tx)
	if err != nil {
		t.Fatalf("mgr.BeginWrite: %v", err)
	}

	// Raise watermark, savepoint, lower watermark, rollback savepoint, then set to 0 and commit.
	if err := w.SetSequenceWatermark(ctx, "items", "id", 100); err != nil {
		t.Fatalf("SetSequenceWatermark(100): %v", err)
	}
	if v, ok := w.SequenceVal("items"); !ok || v != 100 {
		t.Fatalf("SequenceVal = (%d, %v), want (100, true)", v, ok)
	}
	if err := tx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("tx.Savepoint: %v", err)
	}
	if err := w.Savepoint("sp"); err != nil {
		t.Fatalf("w.Savepoint: %v", err)
	}
	if err := w.SetSequenceWatermark(ctx, "items", "id", 5); err != nil {
		t.Fatalf("SetSequenceWatermark(5): %v", err)
	}
	if err := tx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("tx.RollbackTo: %v", err)
	}
	if err := w.RollbackTo("sp"); err != nil {
		t.Fatalf("w.RollbackTo: %v", err)
	}
	if v, ok := w.SequenceVal("items"); !ok || v != 100 {
		t.Fatalf("after RollbackTo SequenceVal = (%d, %v), want (100, true)", v, ok)
	}

	// Lower watermark to 0 cleanly and commit.
	if err := w.SetSequenceWatermark(ctx, "items", "id", 0); err != nil {
		t.Fatalf("SetSequenceWatermark(0): %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if wm, ok, err := ReadSequenceWatermark(ctx, rtx, "items"); err != nil || !ok || wm != 0 {
		t.Fatalf("ReadSequenceWatermark = (%d, %v, %v), want (0, true, nil)", wm, ok, err)
	}

	// Validation error paths.
	txErr, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite err: %v", err)
	}
	defer func() { _ = txErr.Rollback() }()
	wErr, err := mgr.BeginWrite(ctx, txErr)
	if err != nil {
		t.Fatalf("mgr.BeginWrite err: %v", err)
	}
	if err := wErr.SetSequenceWatermark(ctx, "missing", "id", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing table err = %v, want ErrNotFound", err)
	}
	if err := wErr.SetSequenceWatermark(ctx, "items", "missing_col", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing col err = %v, want ErrNotFound", err)
	}
	if err := wErr.SetSequenceWatermark(ctx, "items", "name", 1); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("non-autoincrement col err = %v, want ErrInvalidArgument", err)
	}
	if err := wErr.SetSequenceWatermark(ctx, "plain", "id", 1); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("plain PK col err = %v, want ErrInvalidArgument", err)
	}
	if err := wErr.SetSequenceWatermark(ctx, "items", "id", -1); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative watermark err = %v, want ErrInvalidArgument", err)
	}
}

var errInjectedPut = errors.New("injected Put failure")

type failAfterNPutsRW struct {
	pager.PageReadWriter
	failOnPut int
	writes    int
}

func (f *failAfterNPutsRW) WritePage(ctx context.Context, id page.ID) (pager.WritablePage, error) {
	f.writes++
	if f.writes >= f.failOnPut {
		return pager.WritablePage{}, errInjectedPut
	}
	return f.PageReadWriter.WritePage(ctx, id)
}
