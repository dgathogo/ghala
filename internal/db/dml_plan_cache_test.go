package db

import (
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/vfs"
)

func TestDMLPlanCacheAndPreparedStatements(t *testing.T) {
	ctx := t.Context()
	eng, err := Open(ctx, "dml_cache.db", Options{
		FS:            vfs.NewMemFS(),
		PlanCacheSize: 64,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `create table t { id = int primary_key, v = int, note = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// 1. Autocommit DML hits planCache on repeat calls.
	insQ := `insert t [{id = $1, v = $2, note = "a"}]`
	if _, err := eng.Exec(ctx, insQ, 1, 10); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	hitsBefore := eng.Stats().PlanCacheHits
	for i := 2; i <= 6; i++ {
		if _, err := eng.Exec(ctx, insQ, i, i*10); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	hitsAfter := eng.Stats().PlanCacheHits
	if hitsAfter-hitsBefore < 4 {
		t.Fatalf("autocommit DML cache hits delta = %d, want >= 4", hitsAfter-hitsBefore)
	}

	// 2. WriteTx DML & queries hit planCache, and uncommitted DDL bypasses stale cache.
	if err := eng.Update(ctx, func(wtx *WriteTx) error {
		txHits0 := eng.Stats().PlanCacheHits
		updQ := `from t | filter id == $1 | update { v = $2 }`
		if _, err := wtx.Exec(ctx, updQ, 1, 100); err != nil {
			return err
		}
		if _, err := wtx.Exec(ctx, updQ, 2, 200); err != nil {
			return err
		}
		txHits1 := eng.Stats().PlanCacheHits
		if txHits1 <= txHits0 {
			t.Fatalf("WriteTx DML repeat hits = %d -> %d, want increment", txHits0, txHits1)
		}

		// Uncommitted ALTER TABLE inside WriteTx must bypass old epoch cache.
		if _, err := wtx.Exec(ctx, `alter table t add extra = int default 7`); err != nil {
			return err
		}
		if _, err := wtx.Exec(ctx, insQ, 99, 990); err != nil {
			return err
		}
		rows, err := wtx.Query(ctx, `from t | filter id == 99 | select { id, v, extra }`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			t.Fatalf("expected row 99")
		}
		var id, v, extra int64
		if err := rows.Scan(&id, &v, &extra); err != nil {
			return err
		}
		if extra != 7 {
			t.Fatalf("extra default = %d, want 7", extra)
		}
		return nil
	}); err != nil {
		t.Fatalf("Update tx: %v", err)
	}

	// 3. Engine.Prepare works across autocommit, ReadTx, WriteTx, and schema epoch bumps.
	psIns, err := eng.Prepare(ctx, insQ)
	if err != nil {
		t.Fatalf("Prepare insert: %v", err)
	}
	defer func() { _ = psIns.Close() }()

	if _, err := psIns.Exec(ctx, 100, 1000); err != nil {
		t.Fatalf("Prepared Exec: %v", err)
	}

	psSel, err := eng.Prepare(ctx, `from t | filter id == $1 | select { id, v, extra }`)
	if err != nil {
		t.Fatalf("Prepare select: %v", err)
	}
	defer func() { _ = psSel.Close() }()

	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	rows, err := psSel.QueryReadTx(ctx, rtx, 100)
	if err != nil {
		_ = rtx.Close()
		t.Fatalf("QueryReadTx: %v", err)
	}
	if !rows.Next() {
		_ = rows.Close()
		_ = rtx.Close()
		t.Fatalf("QueryReadTx missing row 100")
	}
	var gotID, gotV, gotExtra int64
	if err := rows.Scan(&gotID, &gotV, &gotExtra); err != nil {
		_ = rows.Close()
		_ = rtx.Close()
		t.Fatalf("Scan: %v", err)
	}
	_ = rows.Close()
	_ = rtx.Close()
	if gotID != 100 || gotV != 1000 || gotExtra != 7 {
		t.Fatalf("got (%d, %d, %d), want (100, 1000, 7)", gotID, gotV, gotExtra)
	}

	// Schema bump via DDL transparently refreshes PreparedStmt on next execution.
	if _, err := eng.Exec(ctx, `alter table t add tag = text default "z"`); err != nil {
		t.Fatalf("alter add tag: %v", err)
	}
	if _, err := psIns.Exec(ctx, 101, 1010); err != nil {
		t.Fatalf("Prepared Exec after DDL: %v", err)
	}
	qRows, err := eng.Query(ctx, `from t | filter id == 101 | select { tag }`)
	if err != nil {
		t.Fatalf("Query after prepared post-DDL: %v", err)
	}
	defer func() { _ = qRows.Close() }()
	if !qRows.Next() {
		t.Fatalf("missing row 101")
	}
	var tag string
	if err := qRows.Scan(&tag); err != nil || tag != "z" {
		t.Fatalf("tag = (%q, %v), want \"z\"", tag, err)
	}

	_ = psIns.Close()
	if _, err := psIns.Exec(ctx, 102, 1020); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed PreparedStmt.Exec err = %v, want ErrClosed", err)
	}

	// Concurrent PreparedStmt Query/Exec + DDL schema epoch bumps stay race-free.
	psConcIns, err := eng.Prepare(ctx, `insert t [{id = $1, v = $2, note = "c"}]`)
	if err != nil {
		t.Fatalf("Prepare conc ins: %v", err)
	}
	defer func() { _ = psConcIns.Close() }()
	psConcQ, err := eng.Prepare(ctx, `from t | filter id == $1 | select { v }`)
	if err != nil {
		t.Fatalf("Prepare conc q: %v", err)
	}
	defer func() { _ = psConcQ.Close() }()

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 200; i < 220; i++ {
			if _, err := psConcIns.Exec(ctx, i, i*10); err != nil {
				t.Errorf("concurrent psConcIns.Exec(%d): %v", i, err)
				return
			}
		}
	})
	wg.Go(func() {
		for i := range 20 {
			rows, err := psConcQ.Query(ctx, 100)
			if err != nil {
				t.Errorf("concurrent psConcQ.Query(%d): %v", i, err)
				return
			}
			for rows.Next() {
			}
			if rerr := rows.Err(); rerr != nil {
				_ = rows.Close()
				t.Errorf("concurrent psConcQ rows.Err: %v", rerr)
				return
			}
			_ = rows.Close()
		}
	})
	wg.Go(func() {
		for i := range 2 {
			idxSQL := `create index idx_conc_0 on t { note }`
			if i == 1 {
				idxSQL = `create index idx_conc_1 on t { v }`
			}
			if _, err := eng.Exec(ctx, idxSQL); err != nil {
				t.Errorf("concurrent DDL %d: %v", i, err)
				return
			}
		}
	})
	wg.Wait()

	// 4. Cached DML without returning must yield non-nil empty *Rows from Engine.Query.
	emptyRows, err := eng.Query(ctx, insQ, 300, 3000)
	if err != nil {
		t.Fatalf("eng.Query cached DML: %v", err)
	}
	if emptyRows == nil {
		t.Fatalf("eng.Query on cached DML returned nil *Rows, want empty non-nil *Rows")
	}
	if emptyRows.Next() {
		_ = emptyRows.Close()
		t.Fatalf("expected 0 rows from cached DML without returning")
	}
	_ = emptyRows.Close()

	// 5. Session.Execute preserves RowsAffected / LastInsertID on cached DML hits.
	sess1 := eng.NewSession()
	if _, _, err := sess1.Execute(ctx, insQ, 301, 3010); err != nil {
		t.Fatalf("sess1 miss insert: %v", err)
	}
	_, sRes, err := sess1.Execute(ctx, insQ, 302, 3020)
	if err != nil || sRes.RowsAffected != 1 {
		t.Fatalf("sess1 cached DML result = %+v, err=%v, want RowsAffected=1", sRes, err)
	}

	// 6. Session-local `let`-bound DML must NEVER poison Engine.planCache for other sessions or Engine.Exec.
	letDML := `insert t [{id = $1, v = x_let}]`
	if _, _, err := sess1.Execute(ctx, `let x_let = 10`); err != nil {
		t.Fatalf("sess1 let: %v", err)
	}
	if _, _, err := sess1.Execute(ctx, letDML, 401); err != nil {
		t.Fatalf("sess1 insert with let: %v", err)
	}

	sess2 := eng.NewSession()
	if _, _, err := sess2.Execute(ctx, `let x_let = 77`); err != nil {
		t.Fatalf("sess2 let: %v", err)
	}
	if _, _, err := sess2.Execute(ctx, letDML, 402); err != nil {
		t.Fatalf("sess2 insert with let: %v", err)
	}
	// Also test let inside an active write transaction on Session.
	if _, _, err := sess2.Execute(ctx, `begin`); err != nil {
		t.Fatalf("sess2 begin: %v", err)
	}
	if _, _, err := sess2.Execute(ctx, letDML, 403); err != nil {
		t.Fatalf("sess2 tx insert with let: %v", err)
	}
	if _, _, err := sess2.Execute(ctx, `commit`); err != nil {
		t.Fatalf("sess2 commit: %v", err)
	}
	// Engine.Exec without `let x_let` must fail (not reuse sess1's x_let=10 entry).
	if _, err := eng.Exec(ctx, letDML, 404); err == nil {
		t.Fatalf("expected error running unbound x_let on Engine.Exec, got nil (cache poisoned)")
	}
	// Row 402 and 403 must have v == 77, not 10.
	chkRows, err := eng.Query(ctx, `from t | filter id == 402 || id == 403 | sort id | select { id, v }`)
	if err != nil {
		t.Fatalf("check let rows: %v", err)
	}
	defer func() { _ = chkRows.Close() }()
	for _, wantID := range []int64{402, 403} {
		if !chkRows.Next() {
			t.Fatalf("missing row %d", wantID)
		}
		var rid, rv int64
		if err := chkRows.Scan(&rid, &rv); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if rid != wantID || rv != 77 {
			t.Fatalf("row (%d, %d), want (%d, 77)", rid, rv, wantID)
		}
	}
}
