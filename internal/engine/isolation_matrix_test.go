package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openIsolationDB(t *testing.T, timeout time.Duration) *Database {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "isolation.ghala")
	db, err := GetOrCreateWithOptions(dbPath, Options{BusyTimeout: timeout})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func querySingleInt(t *testing.T, db *Database, ctx context.Context, q string, params ...any) int64 {
	t.Helper()
	plan, err := db.Query(ctx, q, params...)
	if err != nil {
		t.Fatalf("Query %q: %v", q, err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("Next %q: %v", q, err)
	}
	v, ok := tup.Values[0].(int64)
	if !ok {
		t.Fatalf("value type = %T, want int64", tup.Values[0])
	}
	return v
}

func sessionQuerySingleInt(sess *Session, ctx context.Context, q string) (int64, error) {
	rows, err := sess.Query(ctx, q, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		return 0, err
	}
	v, ok := dest[0].(int64)
	if !ok {
		return 0, fmt.Errorf("value type = %T, want int64", dest[0])
	}
	return v, nil
}

func queryIntPairs(t *testing.T, db *Database, ctx context.Context, q string) [][2]int64 {
	t.Helper()
	plan, err := db.Query(ctx, q)
	if err != nil {
		t.Fatalf("Query %q: %v", q, err)
	}
	defer func() { _ = plan.Close() }()
	var out [][2]int64
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next %q: %v", q, err)
		}
		out = append(out, [2]int64{tup.Values[0].(int64), tup.Values[1].(int64)})
	}
	return out
}

func TestEngine_IsolationMatrix(t *testing.T) {
	t.Run("G0_DirtyWrite_Prevented", func(t *testing.T) {
		db := openIsolationDB(t, 40*time.Millisecond)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table kv { id = int primary_key, v = int }
insert kv [ { id = 1, v = 0 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		tx1, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx 1: %v", err)
		}
		if _, err := tx1.Exec(ctx, `from kv | filter id == 1 | update { v = 10 }`); err != nil {
			t.Fatalf("tx1 update: %v", err)
		}

		// Second writer cannot start while T1 holds writerMu.
		if _, err := db.BeginTx(ctx); !errors.Is(err, ErrDatabaseBusy) {
			t.Fatalf("concurrent BeginTx err = %v, want ErrDatabaseBusy", err)
		}
		if err := tx1.Commit(); err != nil {
			t.Fatalf("tx1 Commit: %v", err)
		}

		// Sequential second writer sees committed state and overwrites cleanly.
		tx2, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx 2: %v", err)
		}
		if got := querySingleInt(t, db, ctx, `from kv | filter id == 1 | select { v }`); got != 10 {
			t.Fatalf("read after tx1 commit = %d, want 10", got)
		}
		if _, err := tx2.Exec(ctx, `from kv | filter id == 1 | update { v = 20 }`); err != nil {
			t.Fatalf("tx2 update: %v", err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatalf("tx2 Commit: %v", err)
		}
		if got := querySingleInt(t, db, ctx, `from kv | filter id == 1 | select { v }`); got != 20 {
			t.Fatalf("final v = %d, want 20", got)
		}
	})

	t.Run("G1a_AbortedRead_Prevented", func(t *testing.T) {
		db := openIsolationDB(t, 2*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table kv { id = int primary_key, v = int }
insert kv [ { id = 1, v = 1 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		stop := make(chan struct{})
		readErr := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				rows := queryIntPairs(t, db, ctx, `from kv | sort { id } | select { id, v }`)
				if len(rows) != 1 || rows[0][0] != 1 || rows[0][1] != 1 {
					select {
					case readErr <- fmt.Errorf("observed aborted/uncommitted rows %v", rows):
					default:
					}
					return
				}
			}
		})

		for range 10 {
			tx, err := db.BeginTx(ctx)
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			if _, err := tx.Exec(ctx, `from kv | filter id == 1 | update { v = 999 }`); err != nil {
				t.Fatalf("update: %v", err)
			}
			if _, err := tx.Exec(ctx, `insert kv [ { id = 2, v = 777 } ]`); err != nil {
				t.Fatalf("insert: %v", err)
			}
			if _, err := tx.Exec(ctx, `savepoint sp1`); err != nil {
				t.Fatalf("savepoint: %v", err)
			}
			if _, err := tx.Exec(ctx, `insert kv [ { id = 3, v = 888 } ]`); err != nil {
				t.Fatalf("insert sp: %v", err)
			}
			if _, err := tx.Exec(ctx, `rollback to sp1`); err != nil {
				t.Fatalf("rollback to sp1: %v", err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
		}

		close(stop)
		wg.Wait()
		select {
		case err := <-readErr:
			t.Fatal(err)
		default:
		}
	})

	t.Run("G1b_IntermediateRead_Prevented", func(t *testing.T) {
		db := openIsolationDB(t, 2*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table kv { id = int primary_key, v = int }
insert kv [ { id = 1, v = 1 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		stop := make(chan struct{})
		badVal := make(chan int64, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				v := querySingleInt(t, db, ctx, `from kv | filter id == 1 | select { v }`)
				if v != 1 && v != 2 {
					select {
					case badVal <- v:
					default:
					}
					return
				}
			}
		})

		for i := range 20 {
			final := int64(1 + (i % 2))
			tx, err := db.BeginTx(ctx)
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			if _, err := tx.Exec(ctx, `from kv | filter id == 1 | update { v = 999 }`); err != nil {
				t.Fatalf("intermediate update: %v", err)
			}
			if _, err := tx.Exec(ctx, `from kv | filter id == 1 | update { v = $1 }`, final); err != nil {
				t.Fatalf("final update: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
		}

		close(stop)
		wg.Wait()
		select {
		case v := <-badVal:
			t.Fatalf("reader observed uncommitted intermediate value v=%d", v)
		default:
		}
	})

	t.Run("G1c_CircularInformationFlow_Prevented", func(t *testing.T) {
		db := openIsolationDB(t, 5*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table accounts { id = int primary_key, bal = int }
insert accounts [ { id = 1, bal = 500 }, { id = 2, bal = 500 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		const total = int64(1000)
		stop := make(chan struct{})
		sumErr := make(chan error, 1)
		var wg sync.WaitGroup

		for range 2 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					rows := queryIntPairs(t, db, ctx, `from accounts | sort { id } | select { id, bal }`)
					if len(rows) != 2 || rows[0][1]+rows[1][1] != total {
						select {
						case sumErr <- fmt.Errorf("invariant broken: rows=%v (sum != %d)", rows, total):
						default:
						}
						return
					}
				}
			})
		}

		var wwg sync.WaitGroup
		for worker := range 2 {
			wwg.Go(func() {
				fromID := int64(1 + (worker % 2))
				toID := int64(2 - (worker % 2))
				for range 15 {
					tx, err := db.BeginTx(ctx)
					if err != nil {
						select {
						case sumErr <- fmt.Errorf("BeginTx: %w", err):
						default:
						}
						return
					}
					if _, err := tx.Exec(
						ctx,
						`from accounts | filter id == $1 | update { bal = bal - 10 }`,
						fromID,
					); err != nil {
						_ = tx.Rollback()
						select {
						case sumErr <- fmt.Errorf("debit: %w", err):
						default:
						}
						return
					}
					if _, err := tx.Exec(
						ctx,
						`from accounts | filter id == $1 | update { bal = bal + 10 }`,
						toID,
					); err != nil {
						_ = tx.Rollback()
						select {
						case sumErr <- fmt.Errorf("credit: %w", err):
						default:
						}
						return
					}
					if err := tx.Commit(); err != nil {
						select {
						case sumErr <- fmt.Errorf("commit: %w", err):
						default:
						}
						return
					}
				}
			})
		}

		wwg.Wait()
		close(stop)
		wg.Wait()
		select {
		case err := <-sumErr:
			t.Fatal(err)
		default:
		}
	})

	t.Run("P4_LostUpdate_And_G2Item_WriteSkew", func(t *testing.T) {
		db := openIsolationDB(t, 5*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table counters { id = int primary_key, v = int }
insert counters [ { id = 1, v = 0 } ]
create table pair_acct { id = int primary_key, bal = int }
insert pair_acct [ { id = 1, bal = 60 }, { id = 2, bal = 60 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		// 1. Inside BeginTx: concurrent RMW increments serialize with zero lost updates.
		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for range 2 {
			wg.Go(func() {
				sess := db.NewSession()
				defer func() { _ = sess.Close() }()
				for range 10 {
					tx, err := sess.BeginTx(ctx)
					if err != nil {
						errCh <- err
						return
					}
					cur, err := sessionQuerySingleInt(sess, ctx, `from counters | filter id == 1 | select { v }`)
					if err != nil {
						_ = tx.Rollback()
						sess.EndTx()
						errCh <- err
						return
					}
					if _, err := tx.Exec(ctx, `from counters | filter id == 1 | update { v = $1 }`, cur+1); err != nil {
						_ = tx.Rollback()
						sess.EndTx()
						errCh <- err
						return
					}
					if err := tx.Commit(); err != nil {
						sess.EndTx()
						errCh <- err
						return
					}
					sess.EndTx()
				}
			})
		}
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatalf("tx RMW error: %v", err)
		default:
		}
		if got := querySingleInt(t, db, ctx, `from counters | filter id == 1 | select { v }`); got != 20 {
			t.Fatalf("counter after serialized tx RMW = %d, want 20 (zero lost updates)", got)
		}

		// 2. Inside BeginTx: write-skew guard checking (bal1 + bal2 >= 80) allows only one withdrawal.
		var succeeded atomic.Int64
		for id := int64(1); id <= 2; id++ {
			wg.Go(func() {
				sess := db.NewSession()
				defer func() { _ = sess.Close() }()
				tx, err := sess.BeginTx(ctx)
				if err != nil {
					errCh <- err
					return
				}
				total, err := sessionQuerySingleInt(sess, ctx, `from pair_acct | aggregate { s = sum bal }`)
				if err != nil {
					_ = tx.Rollback()
					errCh <- err
					return
				}
				if total >= 80 {
					if _, err := tx.Exec(
						ctx,
						`from pair_acct | filter id == $1 | update { bal = bal - 80 }`,
						id,
					); err != nil {
						_ = tx.Rollback()
						errCh <- err
						return
					}
					succeeded.Add(1)
				}
				if err := tx.Commit(); err != nil {
					errCh <- err
					return
				}
			})
		}
		wg.Wait()
		select {
		case err := <-errCh:
			t.Fatalf("tx write-skew test error: %v", err)
		default:
		}
		if got := succeeded.Load(); got != 1 {
			t.Fatalf("withdrawals succeeded = %d, want 1 (G2-item write skew prevented inside BeginTx)", got)
		}
		if sum := querySingleInt(t, db, ctx, `from pair_acct | aggregate { s = sum bal }`); sum != 40 {
			t.Fatalf("total pair_acct balance = %d, want 40", sum)
		}

		// 3. Pin autocommit Read Committed semantics: unbracketed read-then-write does not hold locks between statements.
		r1 := querySingleInt(t, db, ctx, `from counters | filter id == 1 | select { v }`)
		r2 := querySingleInt(t, db, ctx, `from counters | filter id == 1 | select { v }`)
		if _, err := db.Exec(ctx, `from counters | filter id == 1 | update { v = $1 }`, r1+1); err != nil {
			t.Fatalf("autocommit write 1: %v", err)
		}
		if _, err := db.Exec(ctx, `from counters | filter id == 1 | update { v = $1 }`, r2+1); err != nil {
			t.Fatalf("autocommit write 2: %v", err)
		}
		if got := querySingleInt(t, db, ctx, `from counters | filter id == 1 | select { v }`); got != 21 {
			t.Fatalf("unbracketed autocommit read-then-write v = %d, want 21 (Read Committed contract)", got)
		}
	})

	t.Run("P2_NonRepeatableRead_And_P3_PhantomRead", func(t *testing.T) {
		db := openIsolationDB(t, 2*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table items { id = int primary_key, v = int }
insert items [ { id = 1, v = 10 }, { id = 2, v = 20 } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		// 1. Single active query stream holds a consistent read snapshot against concurrent commit apply burst.
		plan, err := db.Query(ctx, `from items | sort { id } | select { id, v }`)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		first, err := plan.Next(ctx)
		if err != nil {
			_ = plan.Close()
			t.Fatalf("Next 1: %v", err)
		}
		if first.Values[0].(int64) != 1 || first.Values[1].(int64) != 10 {
			_ = plan.Close()
			t.Fatalf("first row = %v, want [1 10]", first.Values)
		}

		writerDone := make(chan error, 1)
		go func() {
			_, werr := db.Exec(ctx, `insert items [ { id = 3, v = 30 } ]`)
			writerDone <- werr
		}()
		select {
		case werr := <-writerDone:
			_ = plan.Close()
			t.Fatalf("writer completed commit while active scan held read gate (err=%v)", werr)
		case <-time.After(25 * time.Millisecond):
		}

		second, err := plan.Next(ctx)
		if err != nil {
			_ = plan.Close()
			t.Fatalf("Next 2: %v", err)
		}
		if second.Values[0].(int64) != 2 || second.Values[1].(int64) != 20 {
			_ = plan.Close()
			t.Fatalf("second row = %v, want [2 20]", second.Values)
		}
		if _, err := plan.Next(ctx); !errors.Is(err, io.EOF) {
			_ = plan.Close()
			t.Fatalf("expected EOF without phantom row 3, got %v", err)
		}
		_ = plan.Close()

		if werr := <-writerDone; werr != nil {
			t.Fatalf("writer commit after plan.Close: %v", werr)
		}

		// 2. Separate autocommit queries observe newly committed row (Read Committed across statements).
		after := queryIntPairs(t, db, ctx, `from items | sort { id } | select { id, v }`)
		if len(after) != 3 {
			t.Fatalf("autocommit query after commit saw %v, want 3 rows", after)
		}

		// 3. Repeated queries inside BeginTx see identical results (writer holds writerMu).
		sess := db.NewSession()
		defer func() { _ = sess.Close() }()
		tx, err := sess.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		c1, err := sessionQuerySingleInt(sess, ctx, `from items | aggregate { n = count }`)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("tx Query 1: %v", err)
		}
		c2, err := sessionQuerySingleInt(sess, ctx, `from items | aggregate { n = count }`)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("tx Query 2: %v", err)
		}
		_ = tx.Rollback()
		if c1 != 3 || c2 != 3 {
			t.Fatalf("repeated reads inside BeginTx diverged: %d vs %d", c1, c2)
		}
	})

	t.Run("ConcurrentSnapshotStability_CheckpointBackupDDL", func(t *testing.T) {
		db := openIsolationDB(t, 5*time.Second)
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table docs { id = int primary_key, k = text, body = text }
create index idx_docs_k on docs { k }
create table aux { id = int primary_key }
insert docs [ { id = 1, k = "seed", body = "initial" } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		backupDir := t.TempDir()
		largePayload := strings.Repeat("snapshot-stability-", 450)
		var (
			wg      sync.WaitGroup
			errCh   = make(chan error, 8)
			stopCh  = make(chan struct{})
			nextID  atomic.Int64
			ddlDone atomic.Bool
		)
		nextID.Store(1)

		recordErr := func(err error) {
			if err == nil {
				return
			}
			select {
			case errCh <- err:
			default:
			}
		}

		// Readers polling scans and index probes continuously across checkpoints, backups, and DDL.
		for range 3 {
			wg.Go(func() {
				for {
					select {
					case <-stopCh:
						return
					default:
					}
					plan, err := db.Query(ctx, `from docs | filter k == "hot" | sort { id } | select { id }`)
					if err != nil {
						recordErr(err)
						return
					}
					var prev int64
					for {
						tup, nerr := plan.Next(ctx)
						if errors.Is(nerr, io.EOF) {
							break
						}
						if nerr != nil {
							_ = plan.Close()
							recordErr(nerr)
							return
						}
						cur := tup.Values[0].(int64)
						if cur <= prev {
							_ = plan.Close()
							recordErr(fmt.Errorf("out-of-order id %d <= %d", cur, prev))
							return
						}
						prev = cur
					}
					_ = plan.Close()
				}
			})
		}

		// Writers performing inline + overflow inserts & updates while checkpoints/backups/DDL execute.
		var wwg sync.WaitGroup
		wwg.Go(func() {
			for i := range 25 {
				id := nextID.Add(1)
				body := "inline-row"
				if i%4 == 0 {
					body = largePayload
				}
				if _, err := db.Exec(ctx, `insert docs [ { id = $1, k = "hot", body = $2 } ]`, id, body); err != nil {
					recordErr(err)
					return
				}
				if i%3 == 0 {
					if _, err := db.Exec(
						ctx,
						`from docs | filter id == $1 | update { body = "shrunk" }`,
						id,
					); err != nil {
						recordErr(err)
						return
					}
				}
			}
		})

		// Checkpoint + backup + auxiliary DDL worker running concurrently with writers and readers.
		wwg.Go(func() {
			for i := range 5 {
				_ = db.runForcedCheckpoint()
				if err := db.backupTo(filepath.Join(backupDir, fmt.Sprintf("snap-%d.ghala", i))); err != nil {
					recordErr(err)
					return
				}
				if i == 2 && !ddlDone.Swap(true) {
					if _, err := db.Exec(ctx, `alter table aux add tag = text`); err != nil {
						recordErr(err)
						return
					}
					if _, err := db.Exec(ctx, `create index idx_aux_tag on aux { tag }`); err != nil {
						recordErr(err)
						return
					}
				}
			}
		})

		wwg.Wait()
		close(stopCh)
		wg.Wait()

		select {
		case err := <-errCh:
			t.Fatal(err)
		default:
		}

		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after concurrent stress: %v", err)
		}

		snap, err := Open(filepath.Join(backupDir, "snap-4.ghala"))
		if err != nil {
			t.Fatalf("open backup snapshot: %v", err)
		}
		defer func() { _ = snap.Close() }()
		if _, err := snap.VerifyIntegrity(); err != nil {
			t.Fatalf("snap VerifyIntegrity: %v", err)
		}
	})
}
