package db

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/vfs"
)

func querySingleInt64(t *testing.T, r *Rows, err error) int64 {
	t.Helper()
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	if !r.Next() {
		t.Fatalf("expected 1 row, got none (err=%v)", r.Err())
	}
	var val int64
	if err := r.Scan(&val); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Rows.Err: %v", err)
	}
	return val
}

func TestWriteTx_InformationSchemaSeesStagedSequences(t *testing.T) {
	ctx := t.Context()
	eng, err := Open(ctx, "info_seq_stage.db", Options{
		FS:            vfs.NewMemFS(),
		PlanCacheSize: 32,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `create table items { id = int autoincrement primary_key, v = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	infoQ := `from information_schema.tables | filter table_name == "items" | select { sequence_val }`
	prep, err := eng.Prepare(ctx, infoQ)
	if err != nil {
		t.Fatalf("Prepare infoQ: %v", err)
	}
	defer func() { _ = prep.Close() }()

	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = wtx.Rollback() }()

	if _, err := wtx.Exec(ctx, `insert items [{v = 10}, {v = 20}]`); err != nil {
		t.Fatalf("insert pre-sp: %v", err)
	}
	r0, e0 := wtx.Query(ctx, infoQ)
	if got := querySingleInt64(t, r0, e0); got != 2 {
		t.Fatalf("ad-hoc information_schema sequence_val = %d, want 2", got)
	}
	r1, e1 := prep.QueryWriteTx(ctx, wtx)
	if got := querySingleInt64(t, r1, e1); got != 2 {
		t.Fatalf("prepared information_schema sequence_val = %d, want 2", got)
	}

	if err := wtx.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint: %v", err)
	}
	if _, err := wtx.Exec(ctx, `insert items [{v = 30}, {v = 40}]`); err != nil {
		t.Fatalf("insert post-sp: %v", err)
	}
	r2, e2 := wtx.Query(ctx, infoQ)
	if got := querySingleInt64(t, r2, e2); got != 4 {
		t.Fatalf("post-sp ad-hoc sequence_val = %d, want 4", got)
	}

	if err := wtx.RollbackTo(ctx, "sp"); err != nil {
		t.Fatalf("RollbackTo: %v", err)
	}
	r3, e3 := wtx.Query(ctx, infoQ)
	if got := querySingleInt64(t, r3, e3); got != 2 {
		t.Fatalf("after RollbackTo ad-hoc sequence_val = %d, want 2", got)
	}
	r4, e4 := prep.QueryWriteTx(ctx, wtx)
	if got := querySingleInt64(t, r4, e4); got != 2 {
		t.Fatalf("after RollbackTo prepared sequence_val = %d, want 2", got)
	}

	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	r5, e5 := eng.Query(ctx, infoQ)
	if got := querySingleInt64(t, r5, e5); got != 2 {
		t.Fatalf("post-commit Engine.Query sequence_val = %d, want 2", got)
	}
}

func TestEngine_UpdateGroupCommitConcurrentAutoincrement_Race(t *testing.T) {
	ctx := t.Context()
	eng, err := Open(ctx, "gc_autoinc_race.db", Options{
		FS:            vfs.NewMemFS(),
		PlanCacheSize: 32,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `create table items { id = int autoincrement primary_key, v = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sentinel := errors.New("intentional rollback")
	const workers = 16
	var committedRows atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for g := range workers {
		wg.Go(func() {
			for step := range 5 {
				shouldFail := (g+step)%3 == 0
				uerr := eng.Update(ctx, func(wtx *WriteTx) error {
					if _, ierr := wtx.Exec(ctx, `insert items [{v = $1}, {v = $2}]`, g, step); ierr != nil {
						return ierr
					}
					if shouldFail {
						return sentinel
					}
					return nil
				})
				if shouldFail {
					if !errors.Is(uerr, sentinel) {
						errCh <- uerr
						return
					}
					continue
				}
				if uerr != nil {
					errCh <- uerr
					return
				}
				committedRows.Add(2)
			}
			errCh <- nil
		})
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		if e != nil {
			t.Fatalf("worker err: %v", e)
		}
	}

	rows, err := eng.Query(ctx, `from items | select { id } | sort id`)
	if err != nil {
		t.Fatalf("Query items: %v", err)
	}
	defer func() { _ = rows.Close() }()

	seen := make(map[int64]bool)
	var maxID int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("Scan id: %v", err)
		}
		if seen[id] {
			t.Fatalf("duplicate autoincrement id %d", id)
		}
		seen[id] = true
		if id > maxID {
			maxID = id
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if int64(len(seen)) != committedRows.Load() {
		t.Fatalf("row count = %d, want %d", len(seen), committedRows.Load())
	}

	wmRows, wmErr := eng.Query(
		ctx,
		`from information_schema.tables | filter table_name == "items" | select { sequence_val }`,
	)
	wm := querySingleInt64(t, wmRows, wmErr)
	if wm != maxID {
		t.Fatalf("persisted watermark = %d, want maxID = %d", wm, maxID)
	}
}

func TestEngine_UpdateGroupCommitPostCallbackRollbackAndSessionVisibility(t *testing.T) {
	ctx := t.Context()
	eng, err := Open(ctx, "gc_post_cb_rb.db", Options{
		FS:            vfs.NewMemFS(),
		PlanCacheSize: 32,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `create table items { id = int autoincrement primary_key, v = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	infoQ := `from information_schema.tables | filter table_name == "items" | select { sequence_val }`

	// 1. Session inside explicit WriteTx sees staged sequences via information_schema.
	sess := eng.NewSession()
	defer func() { _ = sess.Close() }()
	if _, _, err := sess.Execute(ctx, `begin`); err != nil {
		t.Fatalf("sess begin: %v", err)
	}
	if _, _, err := sess.Execute(ctx, `insert items [{v = 1}]`); err != nil {
		t.Fatalf("sess insert: %v", err)
	}
	sr, _, serr := sess.Execute(ctx, infoQ)
	if got := querySingleInt64(t, sr, serr); got != 1 {
		t.Fatalf("Session WriteTx information_schema sequence_val = %d, want 1", got)
	}
	if _, _, err := sess.Execute(ctx, `rollback`); err != nil {
		t.Fatalf("sess rollback: %v", err)
	}

	// 2. Group-commit post-callback rollback isolation:
	// Hold pager write lock while queuing A -> B (leaks pin) -> C in ONE batch.
	holdTx, herr := eng.pager.BeginWrite(ctx)
	if herr != nil {
		t.Fatalf("pager BeginWrite hold: %v", herr)
	}

	var wg sync.WaitGroup
	resA := make(chan error, 1)
	resB := make(chan error, 1)
	resC := make(chan error, 1)

	wg.Go(func() {
		resA <- eng.Update(ctx, func(wtx *WriteTx) error {
			_, xerr := wtx.Exec(ctx, `insert items [{v = 10}]`)
			return xerr
		})
	})
	time.Sleep(5 * time.Millisecond)

	wg.Go(func() {
		resB <- eng.Update(ctx, func(wtx *WriteTx) error {
			if _, xerr := wtx.Exec(ctx, `insert items [{v = 20}, {v = 21}]`); xerr != nil {
				return xerr
			}
			// Leak a page pin after returning nil so pager.executeBatchCallback rolls back fnB.
			pv, perr := wtx.tx.ReadPage(ctx, 1)
			if perr != nil {
				return perr
			}
			_ = pv
			return nil
		})
	})
	time.Sleep(5 * time.Millisecond)

	wg.Go(func() {
		resC <- eng.Update(ctx, func(wtx *WriteTx) error {
			if _, xerr := wtx.Exec(ctx, `insert items [{v = 30}]`); xerr != nil {
				return xerr
			}
			// fnC must NOT see fnB's rolled-back sequence advance (2..3).
			qr, qerr := wtx.Query(ctx, infoQ)
			got := querySingleInt64(t, qr, qerr)
			if got > 2 {
				return errors.New("saw leaked aborted sequence from fnB")
			}
			return nil
		})
	})
	time.Sleep(5 * time.Millisecond)

	if rerr := holdTx.Rollback(); rerr != nil {
		t.Fatalf("holdTx Rollback: %v", rerr)
	}
	wg.Wait()

	if err := <-resA; err != nil {
		t.Fatalf("fnA err = %v", err)
	}
	if err := <-resB; err == nil {
		t.Fatal("fnB unexpectedly succeeded despite leaked pin")
	}
	if err := <-resC; err != nil {
		t.Fatalf("fnC err = %v", err)
	}

	rFinal, errFinal := eng.Query(ctx, infoQ)
	finalWM := querySingleInt64(t, rFinal, errFinal)
	rows, qerr := eng.Query(ctx, `from items | select { id } | sort id`)
	if qerr != nil {
		t.Fatalf("Query items: %v", qerr)
	}
	defer func() { _ = rows.Close() }()
	var maxID int64
	var count int
	for rows.Next() {
		var id int64
		if serr := rows.Scan(&id); serr != nil {
			t.Fatalf("Scan: %v", serr)
		}
		maxID = id
		count++
	}
	if count != 2 || finalWM != maxID {
		t.Fatalf("count=%d maxID=%d finalWM=%d, want count=2 and finalWM==maxID", count, maxID, finalWM)
	}
}
