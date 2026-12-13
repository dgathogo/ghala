package ghala_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev"
)

func TestChaosSoakConcurrentOps(t *testing.T) {
	runChaosSoakSubtest(t, "plaintext", nil)
	runChaosSoakSubtest(t, "encrypted", compatTestKey)
}

func runChaosSoakSubtest(t *testing.T, name string, key []byte) {
	t.Run(name, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "soak.ghala")
		backupPath := filepath.Join(dir, "soak_backup.ghala")

		opts := []ghala.Option{
			ghala.WithDurability(ghala.DurabilityProcessCrash),
			ghala.WithAutoCheckpoint(16),
		}
		if len(key) > 0 {
			opts = append(opts, ghala.WithEncryption(key))
		}
		db, err := ghala.Open(dbPath, opts...)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		const ddl = `
			create table soak {
				id = int primary_key,
				bucket = int not_null,
				body = text not_null
			}
			create index idx_soak_bucket on soak { bucket }
		`
		if _, err := db.Exec(ctx, ddl); err != nil {
			_ = db.Close()
			t.Fatalf("DDL: %v", err)
		}
		if _, err := db.Exec(ctx, `create text index tidx_soak on soak { body } tokenizer:words`); err != nil {
			_ = db.Close()
			t.Fatalf("FTS DDL: %v", err)
		}

		if err := db.Update(ctx, func(tx *ghala.WriteTx) error {
			for i := 1; i <= 40; i++ {
				if _, err := tx.Exec(
					ctx,
					`insert soak [{ id = $1, bucket = $2, body = $3 }]`,
					i, i%8, fmt.Sprintf("alpha token row %d", i),
				); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			_ = db.Close()
			t.Fatalf("seed: %v", err)
		}

		dur := 400 * time.Millisecond
		if testing.Short() {
			dur = 150 * time.Millisecond
		}
		soakCtx, cancel := context.WithTimeout(ctx, dur)
		defer cancel()

		var errMu sync.Mutex
		var firstErr error
		recordErr := func(err error) {
			if err == nil {
				return
			}
			if soakCtx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				return
			}
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			errMu.Unlock()
			cancel()
		}

		var wg sync.WaitGroup
		// 3 concurrent MVCC readers performing point lookups, index range scans, and FTS search.
		for r := range 3 {
			worker := r
			wg.Go(func() {
				iter := 0
				for soakCtx.Err() == nil {
					iter++
					err := db.View(soakCtx, func(tx *ghala.ReadTx) error {
						switch (iter + worker) % 3 {
						case 0:
							var n int64
							return tx.QueryRow(
								soakCtx,
								`from soak | filter bucket == $1 | aggregate { n = count }`,
								iter%8,
							).Scan(&n)
						case 1:
							rows, qErr := tx.Query(
								soakCtx,
								`from soak | search "alpha" | take 5 | select { id }`,
							)
							if qErr != nil {
								return qErr
							}
							defer func() { _ = rows.Close() }()
							for rows.Next() {
								var id int64
								if sErr := rows.Scan(&id); sErr != nil {
									return sErr
								}
							}
							return rows.Err()
						default:
							rows, qErr := tx.Query(soakCtx, `from soak | filter id <= 10 | select { id }`)
							if qErr != nil {
								return qErr
							}
							defer func() { _ = rows.Close() }()
							for rows.Next() {
								var id int64
								if sErr := rows.Scan(&id); sErr != nil {
									return sErr
								}
							}
							return rows.Err()
						}
					})
					recordErr(err)
				}
			})
		}

		// Writer goroutine performing insert/update/delete churn + periodic Checkpoint/Backup/Vacuum.
		var hasBackup atomic.Bool
		wg.Go(func() {
			nextID := int64(41)
			for step := 1; soakCtx.Err() == nil; step++ {
				err := db.Update(soakCtx, func(tx *ghala.WriteTx) error {
					switch step % 4 {
					case 0:
						nextID++
						_, e := tx.Exec(
							soakCtx,
							`insert soak [{ id = $1, bucket = $2, body = $3 }]`,
							nextID, step%8, fmt.Sprintf("alpha gamma soak %d", nextID),
						)
						return e
					case 1:
						_, e := tx.Exec(
							soakCtx,
							`from soak | filter id == $1 | update { body = $2 }`,
							1+(step%40), fmt.Sprintf("alpha beta updated %d", step),
						)
						return e
					case 2:
						if nextID > 45 {
							_, e := tx.Exec(soakCtx, `from soak | filter id == $1 | delete`, nextID)
							if e == nil {
								nextID--
							}
							return e
						}
						return nil
					default:
						q := `insert soak [{ id = $1, bucket = $2, body = "alpha upsert" }] ` +
							`on conflict id do update { body = excluded.body }`
						_, e := tx.Exec(soakCtx, q, 1+(step%40), step%8)
						return e
					}
				})
				recordErr(err)

				if step%6 == 0 && soakCtx.Err() == nil {
					_, cErr := db.Checkpoint(soakCtx, ghala.CheckpointPassive)
					recordErr(cErr)
				}
				if step%10 == 0 && soakCtx.Err() == nil {
					if bErr := db.Backup(soakCtx, backupPath); bErr == nil {
						hasBackup.Store(true)
					} else {
						recordErr(bErr)
					}
				}
				if step%14 == 0 && soakCtx.Err() == nil {
					recordErr(db.Vacuum(soakCtx))
				}
			}
		})

		wg.Wait()
		errMu.Lock()
		soakErr := firstErr
		errMu.Unlock()
		if soakErr != nil {
			_ = db.Close()
			t.Fatalf("concurrent soak error: %v", soakErr)
		}

		// Ensure at least one Backup snapshot is produced and verified even on slower runs.
		if !hasBackup.Load() {
			if err := db.Backup(ctx, backupPath); err != nil {
				_ = db.Close()
				t.Fatalf("final Backup: %v", err)
			}
		}

		// Final structural verification online + offline VerifyFile on both DB and backup.
		if rep, err := db.Verify(ctx); err != nil || rep.TotalPages == 0 ||
			rep.VerifiedTables != 1 || rep.VerifiedIndexes < 1 || rep.VerifiedTextIndexes < 1 {
			_ = db.Close()
			t.Fatalf("online Verify: rep=%+v err=%v", rep, err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		var vOpts []ghala.Option
		if len(key) > 0 {
			vOpts = append(vOpts, ghala.WithEncryption(key))
		}
		if rep, err := ghala.VerifyFile(ctx, dbPath, vOpts...); err != nil ||
			rep.TotalPages == 0 || rep.VerifiedTables != 1 ||
			rep.VerifiedIndexes < 1 || rep.VerifiedTextIndexes < 1 {
			t.Fatalf("VerifyFile(%s): rep=%+v err=%v", dbPath, rep, err)
		}
		if rep, err := ghala.VerifyFile(ctx, backupPath, vOpts...); err != nil ||
			rep.TotalPages == 0 || rep.VerifiedTables != 1 ||
			rep.VerifiedIndexes < 1 || rep.VerifiedTextIndexes < 1 {
			t.Fatalf("VerifyFile backup(%s): rep=%+v err=%v", backupPath, rep, err)
		}
	})
}
