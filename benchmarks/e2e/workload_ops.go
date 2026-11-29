package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	zenith "github.com/dgathogo/zenithdb"
)

func opsWorkload(stations []station) []benchCase {
	n := len(stations)
	uuidAt := func(i int) string { return stations[i%n].UUID }
	countryAt := func(i int) string { return stations[i%n].Country }

	const (
		pkSQLite    = `SELECT stationuuid, name FROM stations WHERE stationuuid = ?`
		pkZenith    = `from stations | filter stationuuid == $1 | select { stationuuid, name }`
		rangeSQLite = `SELECT stationuuid FROM stations WHERE country = ? LIMIT 20`
		rangeZenith = `from stations | filter country == $1 | select { stationuuid } | take 20`
	)

	var (
		backupDir  string
		backupPath string
		mixedIDs   engineIDs
		cpIDs      engineIDs
	)

	// Snapshot artifacts for recovery_reopen (prepared in reset once, restored
	// per iteration in resetEach).
	var (
		recDir      string
		recDBBytes  []byte
		recWALBytes []byte
		recIter     int
		openRecDB   *sql.DB
		openRecPath string
	)

	cleanupLastRec := func() {
		if openRecDB != nil {
			_ = openRecDB.Close()
			openRecDB = nil
		}
		if openRecPath != "" {
			_ = os.Remove(openRecPath)
			_ = os.Remove(openRecPath + ".wal")
			openRecPath = ""
		}
	}

	return []benchCase{
		{
			// 4 concurrent readers (point + range) + 2 concurrent writers committing
			// inserts/updates into bench_scratch, measuring read/write contention
			// and write-gate / group-commit throughput.
			name: "mixed_rw_concurrent", kind: kFeature,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 500)
				if err != nil {
					return err
				}
				mixedIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				const opsPerWorker = 10
				var (
					wg       sync.WaitGroup
					mu       sync.Mutex
					firstErr error
				)
				recordErr := func(err error) {
					if err == nil {
						return
					}
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
				for r := range 4 {
					wg.Add(1)
					go func(r int) {
						defer wg.Done()
						for k := range opsPerWorker {
							idx := i*opsPerWorker + r + k
							if k%2 == 0 {
								if err := drainQuery(ctx, db, engine, pkSQLite, pkZenith, uuidAt(idx)); err != nil {
									recordErr(err)
									return
								}
							} else {
								if err := drainQuery(
									ctx,
									db,
									engine,
									rangeSQLite,
									rangeZenith,
									countryAt(idx),
								); err != nil {
									recordErr(err)
									return
								}
							}
						}
					}(r)
				}
				ids := mixedIDs.get(engine)
				for w := range 2 {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						for k := range opsPerWorker {
							idx := i*100 + w*opsPerWorker + k
							id := ids[idx%len(ids)]
							if k%2 == 0 {
								if err := execExpectRows(ctx, db, engine,
									`UPDATE bench_scratch SET n = ? WHERE id = ?`,
									`from bench_scratch | filter id == $1 | update { n = $2 }`,
									1,
									updateArgsForID(engine, id, int64(idx+10000))...); err != nil {
									recordErr(err)
									return
								}
							} else {
								if err := execQuery(ctx, db, engine,
									`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
									`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`,
									uuidAt(idx), idx); err != nil {
									recordErr(err)
									return
								}
							}
						}
					}(w)
				}
				wg.Wait()
				return firstErr
			},
		},
		{
			// Unique trailing comment per iteration guarantees statement+plan cache misses.
			name: "cold_query_cache_miss", kind: kFeature, zenithOnly: true,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				q := pkZenith + " # " + strconv.Itoa(i)
				return drainQuery(ctx, db, engine, "", q, uuidAt(i))
			},
		},
		{
			name: "checkpoint_dirty", kind: kFeature, zenithOnly: true,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				stmt, err := tx.PrepareContext(ctx,
					`from bench_scratch | filter id == $1 | update { n = $2 }`)
				if err != nil {
					return err
				}
				defer func() { _ = stmt.Close() }()
				ids := cpIDs.get(engine)
				for k := range 50 {
					id := ids[k%len(ids)]
					if _, err := stmt.ExecContext(ctx, id, int64((k+1)*3)); err != nil {
						return err
					}
				}
				return tx.Commit()
			},
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 200)
				if err != nil {
					return err
				}
				cpIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				_, err := db.ExecContext(ctx, `checkpoint`)
				return err
			},
		},
		{
			name: "backup_snapshot", kind: kFeature, zenithOnly: true,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				if backupDir == "" {
					dir, err := os.MkdirTemp("", "zenith-e2e-backup-")
					if err != nil {
						return err
					}
					backupDir = dir
				}
				backupPath = filepath.Join(backupDir, "snap.zdb")
				return nil
			},
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				_ = os.Remove(backupPath)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				_, err := db.ExecContext(ctx, `backup to $1`, backupPath)
				return err
			},
			cleanup: func() {
				if backupDir != "" {
					_ = os.RemoveAll(backupDir)
					backupDir = ""
				}
			},
		},
		{
			// Prepare a 300-tx uncheckpointed WAL snapshot once in reset, restore
			// it to a fresh path in resetEach (closing the prior opened DB first),
			// and time only Open + Ping + initial point lookup.
			name: "recovery_reopen", kind: kFeature, zenithOnly: true,
			reset: func(ctx context.Context, _ *sql.DB, _ string) error {
				cleanupLastRec()
				if recDir != "" {
					_ = os.RemoveAll(recDir)
				}
				dir, err := os.MkdirTemp("", "zenith-e2e-recovery-")
				if err != nil {
					return err
				}
				recDir = dir
				seedPath := filepath.Join(dir, "seed.zdb")
				seedDB, err := zenith.Open(seedPath + "?durability=os-crash")
				if err != nil {
					return err
				}
				if _, err := seedDB.ExecContext(
					ctx,
					`create table rec { id = int primary_key, v = text }`,
				); err != nil {
					_ = seedDB.Close()
					return err
				}
				for k := range 300 {
					if _, err := seedDB.ExecContext(ctx,
						`insert rec [ { id = $1, v = $2 } ]`, k, fmt.Sprintf("rec-row-%d", k)); err != nil {
						_ = seedDB.Close()
						return err
					}
				}
				// Hold an empty transaction open so the WAL stays uncheckpointed
				// while we copy the base + WAL files out.
				holdTx, err := seedDB.BeginTx(ctx, nil)
				if err != nil {
					_ = seedDB.Close()
					return err
				}
				recDBBytes, err = os.ReadFile(seedPath)
				if err != nil {
					_ = holdTx.Rollback()
					_ = seedDB.Close()
					return err
				}
				recWALBytes, err = os.ReadFile(seedPath + ".wal")
				if err != nil {
					_ = holdTx.Rollback()
					_ = seedDB.Close()
					return err
				}
				_ = holdTx.Rollback()
				return seedDB.Close()
			},
			resetEach: func(ctx context.Context, _ *sql.DB, _ string) error {
				cleanupLastRec()
				recIter++
				p := filepath.Join(recDir, fmt.Sprintf("run-%d.zdb", recIter))
				if err := os.WriteFile(p, recDBBytes, 0o600); err != nil {
					return err
				}
				if err := os.WriteFile(p+".wal", recWALBytes, 0o600); err != nil {
					return err
				}
				openRecPath = p
				return nil
			},
			run: func(ctx context.Context, _ *sql.DB, _ string, i int) error {
				rdb, err := zenith.Open(openRecPath)
				if err != nil {
					return err
				}
				openRecDB = rdb
				if err := rdb.PingContext(ctx); err != nil {
					return err
				}
				return drainQuery(ctx, rdb, "zenith", "", `from rec | filter id == $1 | select { v }`, i%300)
			},
			cleanup: func() {
				cleanupLastRec()
				if recDir != "" {
					_ = os.RemoveAll(recDir)
					recDir = ""
				}
			},
		},
	}
}
