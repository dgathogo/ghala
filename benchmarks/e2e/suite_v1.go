package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ghala.dev"
)

type nativeGeo struct {
	Lat float64 `ghala:"lat"`
	Lon float64 `ghala:"lon"`
}

type nativeCase struct {
	name   string
	kind   kind
	before func() error
	fn     func(i int) error
	after  func() error
}

func runNativeCase(nc nativeCase, warmup, iters int) stats {
	if nc.before != nil {
		if err := nc.before(); err != nil {
			return stats{
				name:   nc.name,
				kind:   nc.kind,
				engine: "ghala-native",
				err:    err,
			}
		}
	}
	var st stats
	var fnErr, afterErr error
	func() {
		if nc.after != nil {
			defer func() {
				afterErr = nc.after()
			}()
		}
		st, fnErr = measureLoop(warmup, iters, nc.fn)
	}()
	st.name = nc.name
	st.kind = nc.kind
	st.engine = "ghala-native"
	if fnErr != nil {
		st.err = fnErr
	} else {
		st.err = afterErr
	}
	return st
}

type nativeStationRow struct {
	ID   int64     `ghala:"id"`
	Tier int64     `ghala:"tier"`
	Geo  nativeGeo `ghala:"geo"`
	Name string    `ghala:"name"`
}

func runNativeSuite(ctx context.Context, cfg suiteConfig) error {
	dir, err := os.MkdirTemp("", "ghala-e2e-native-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	dbPath := filepath.Join(dir, "native.ghala")
	dur, err := parseGhalaDurability(cfg.durability)
	if err != nil {
		return err
	}
	db, err := ghala.Open(dbPath, ghala.WithDurability(dur))
	if err != nil {
		return fmt.Errorf("ghala.Open: %w", err)
	}
	defer func() { _ = db.Close() }()

	if err := setupNativeWorkloadDB(ctx, db, cfg.n); err != nil {
		return fmt.Errorf("setup native DB: %w", err)
	}

	sqlDB := db.SQLDB()

	poolPath := filepath.Join(dir, "pool32.ghala")
	poolDB, err := ghala.Open(poolPath, ghala.WithDurability(dur), ghala.WithCacheSize(32<<20))
	if err != nil {
		return fmt.Errorf("open 32MiB pool DB: %w", err)
	}
	defer func() { _ = poolDB.Close() }()
	if err := setupNativeWorkloadDB(ctx, poolDB, cfg.n); err != nil {
		return fmt.Errorf("setup 32MiB DB: %w", err)
	}

	largePath := filepath.Join(dir, "large_tx.ghala")
	largeDB, err := ghala.Open(largePath, ghala.WithDurability(dur), ghala.WithMaxWALSize(16<<20))
	if err != nil {
		return fmt.Errorf("open large-tx DB: %w", err)
	}
	defer func() { _ = largeDB.Close() }()
	if _, err := largeDB.Exec(ctx, `create table batch_log { id = int primary_key, payload = text }`); err != nil {
		return err
	}

	mvccDBPath := filepath.Join(dir, "mvcc.ghala")
	mvccDB, err := ghala.Open(mvccDBPath, ghala.WithDurability(dur))
	if err != nil {
		return err
	}
	defer func() { _ = mvccDB.Close() }()
	if err := setupNativeWorkloadDB(ctx, mvccDB, cfg.n); err != nil {
		return err
	}

	n := max(cfg.n, 1)
	allCases := []nativeCase{
		{
			name: "native_query_pk_point",
			kind: kLookup,
			fn: func(i int) error {
				id := 1 + (i % n)
				var nm string
				return db.QueryRow(ctx, `from stations | filter id == $1 | select { name }`, id).Scan(&nm)
			},
		},
		{
			name: "native_scan_struct",
			kind: kScan,
			fn: func(i int) error {
				lo := 1 + (i % max(n-10, 1))
				rows, qErr := db.Query(
					ctx,
					`from stations | filter id >= $1 | take 10 | select { id, tier, geo, name }`,
					lo,
				)
				if qErr != nil {
					return qErr
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var row nativeStationRow
					if err := rows.ScanStruct(&row); err != nil {
						return err
					}
				}
				return rows.Err()
			},
		},
		{
			name: "native_read_write_tx",
			kind: kLookup,
			fn: func(i int) error {
				key := 1 + (i % n)
				return db.Update(ctx, func(tx *ghala.WriteTx) error {
					var v int64
					if err := tx.QueryRow(ctx, `from stations | filter id == $1 | select { votes }`, key).Scan(&v); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `from stations | filter id == $1 | update { votes = $2 }`, key, v+1)
					return err
				})
			},
		},
	}

	var (
		stopWriter     chan struct{}
		stopWriterOnce sync.Once
		writerWG       sync.WaitGroup
		writerMu       sync.Mutex
		writerErr      error
	)
	allCases = append(allCases,
		nativeCase{
			name: "native_mvcc_reader_under_writer",
			kind: kFeature,
			before: func() error {
				stopWriter = make(chan struct{})
				stopWriterOnce = sync.Once{}
				writerMu.Lock()
				writerErr = nil
				writerMu.Unlock()
				ready := make(chan struct{})
				var readyOnce sync.Once
				signalReady := func() { readyOnce.Do(func() { close(ready) }) }
				writerWG.Go(func() {
					defer signalReady()
					step := 0
					for {
						select {
						case <-stopWriter:
							return
						default:
							step++
							if uErr := mvccDB.Update(ctx, func(tx *ghala.WriteTx) error {
								id := 1 + (step % n)
								_, e := tx.Exec(
									ctx,
									`from stations | filter id == $1 | update { votes = $2 }`,
									id,
									step,
								)
								return e
							}); uErr != nil {
								if ctx.Err() == nil {
									writerMu.Lock()
									if writerErr == nil {
										writerErr = uErr
									}
									writerMu.Unlock()
								}
								return
							}
							signalReady()
						}
					}
				})
				<-ready
				return nil
			},
			fn: func(i int) error {
				writerMu.Lock()
				wErr := writerErr
				writerMu.Unlock()
				if wErr != nil {
					return wErr
				}
				key := 1 + (i % n)
				return mvccDB.View(ctx, func(tx *ghala.ReadTx) error {
					var nm string
					return tx.QueryRow(ctx, `from stations | filter id == $1 | select { name }`, key).Scan(&nm)
				})
			},
			after: func() error {
				if stopWriter != nil {
					stopWriterOnce.Do(func() { close(stopWriter) })
				}
				writerWG.Wait()
				writerMu.Lock()
				wErr := writerErr
				writerMu.Unlock()
				if wErr != nil {
					return fmt.Errorf("mvcc writer: %w", wErr)
				}
				return nil
			},
		},
		nativeCase{
			name: "native_pool_32mb_constrained",
			kind: kFeature,
			fn: func(i int) error {
				lo := 1 + (i % max(n-20, 1))
				rows, qErr := poolDB.Query(ctx, `from stations | filter id >= $1 | take 20 | select { id, name }`, lo)
				if qErr != nil {
					return qErr
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var id int64
					var nm string
					if err := rows.Scan(&id, &nm); err != nil {
						return err
					}
				}
				return rows.Err()
			},
		},
		nativeCase{
			name: "native_large_tx_bounded_wal",
			kind: kFeature,
			fn: func(i int) error {
				base := int64(i * 200)
				if err := largeDB.Update(ctx, func(tx *ghala.WriteTx) error {
					for k := range 200 {
						if _, e := tx.Exec(
							ctx,
							`insert batch_log [{ id = $1, payload = $2 }] on conflict id do update { payload = excluded.payload }`,
							base+int64(k),
							"payload-bounded-wal-row-text",
						); e != nil {
							return e
						}
					}
					return nil
				}); err != nil {
					return err
				}
				st := largeDB.Stats()
				if st.Pager.WALSizeBytes > 32<<20 {
					return fmt.Errorf("WAL size exceeded bound: %d bytes", st.Pager.WALSizeBytes)
				}
				return nil
			},
		},
		nativeCase{
			name: "native_fts_search_and_trigram",
			kind: kFeature,
			fn: func(i int) error {
				rows, qErr := db.Query(ctx, `from stations | search "jazz" | take 10 | select { id, name }`)
				if qErr != nil {
					return qErr
				}
				for rows.Next() {
					var id int64
					var nm string
					if err := rows.Scan(&id, &nm); err != nil {
						_ = rows.Close()
						return err
					}
				}
				if rErr := rows.Err(); rErr != nil {
					_ = rows.Close()
					return rErr
				}
				if rErr := rows.Close(); rErr != nil {
					return rErr
				}
				rows2, tErr := db.Query(ctx, `from stations | filter name ~ "jaz" | take 10 | select { id }`)
				if tErr != nil {
					return tErr
				}
				defer func() { _ = rows2.Close() }()
				for rows2.Next() {
					var id int64
					if err := rows2.Scan(&id); err != nil {
						return err
					}
				}
				return rows2.Err()
			},
		},
		nativeCase{
			name: "native_driver_overhead",
			kind: kLookup,
			fn: func(i int) error {
				id := 1 + (i % n)
				var nm string
				return sqlDB.QueryRowContext(ctx, `from stations | filter id == $1 | select { name }`, id).Scan(&nm)
			},
		},
	)

	var selected []nativeCase
	for _, nc := range allCases {
		if matchesFilter(nc.name, nc.kind.String(), cfg.filter) {
			selected = append(selected, nc)
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("no native cases matched -filter %q", cfg.filter)
	}

	stopCPU, err := startSuiteProfiles(cfg)
	if err != nil {
		return err
	}
	profileStopped := false
	defer func() {
		if !profileStopped && stopCPU != nil {
			stopCPU()
		}
	}()

	results := make([]stats, 0, len(selected))
	for _, nc := range selected {
		results = append(results, runNativeCase(nc, cfg.warmup, cfg.iters))
	}
	stopCPU()
	profileStopped = true

	fmt.Printf(
		"ghala native suite: rows=%d iters=%d warmup=%d durability=%s\n",
		n, cfg.iters, cfg.warmup, cfg.durability,
	)
	fmt.Printf("%-34s %10s %10s %10s %10s %9s %10s\n",
		"case", "p50", "p95", "p99", "mean", "allocs/op", "bytes/op")
	repCases := make([]benchCase, 0, len(results))
	byEng := map[string]map[string]stats{"ghala-native": make(map[string]stats, len(results))}
	for _, st := range results {
		if st.err != nil {
			return fmt.Errorf("case %s: %w", st.name, st.err)
		}
		fmt.Printf("%-34s %10s %10s %10s %10s %9d %10d\n",
			st.name, st.p50.Round(time.Microsecond), st.p95.Round(time.Microsecond),
			st.p99.Round(time.Microsecond), st.mean.Round(time.Microsecond), st.allocsPerOp, st.bytesPerOp)
		repCases = append(repCases, benchCase{name: st.name, kind: st.kind})
		byEng["ghala-native"][st.name] = st
	}
	rep := buildReport(repCases, byEng, []string{"ghala-native"}, n, cfg.iters, cfg.warmup, 1, cfg.durability, cfg.sqliteSync)
	return finishSuiteProfilesAndReport(cfg, nil, rep)
}

func parseGhalaDurability(s string) (ghala.DurabilityMode, error) {
	switch s {
	case "process-crash", "":
		return ghala.DurabilityProcessCrash, nil
	case "os-crash":
		return ghala.DurabilityOSCrash, nil
	case "power-loss":
		return ghala.DurabilityPowerLoss, nil
	default:
		return 0, fmt.Errorf("invalid durability %q", s)
	}
}

func setupNativeWorkloadDB(ctx context.Context, db *ghala.DB, n int) error {
	const ddl = `
		create enum station_tier { community = 1, featured = 2 }
		create type geo_point = { lat = float, lon = float }
		create table stations {
			id = int primary_key,
			tier = station_tier not_null,
			geo = geo_point not_null,
			name = text not_null,
			votes = int not_null
		}
		create index idx_stations_votes on stations { votes }
	`
	if _, err := db.Exec(ctx, ddl); err != nil {
		return err
	}
	if err := db.Update(ctx, func(tx *ghala.WriteTx) error {
		for i := 1; i <= max(n, 1); i++ {
			tier := "station_tier.community"
			nm := fmt.Sprintf("radio %d", i)
			if i%5 == 0 {
				tier = "station_tier.featured"
				nm = fmt.Sprintf("jazz solar station %d", i)
			}
			q := fmt.Sprintf(
				`insert stations [{ id = $1, tier = %s, geo = { lat = $2, lon = $3 }, name = $4, votes = $5 }]`,
				tier,
			)
			if _, err := tx.Exec(
				ctx,
				q,
				i, 37.5+float64(i%10)*0.1, -122.0+float64(i%10)*0.1, nm, i%100,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := db.Exec(
		ctx,
		`create text index tidx_stations_words on stations { name } tokenizer:words`,
	); err != nil {
		return err
	}
	_, err := db.Exec(
		ctx,
		`create text index tidx_stations_tri on stations { name } tokenizer:trigram`,
	)
	return err
}

func hasMatchingAnchorCase(filter string) bool {
	specs := []struct {
		name string
		kind kind
	}{
		{"pk_point", kLookup},
		{"index_range", kLookup},
		{"ycsb", kLookup},
		{"autocommit_insert", kLookup},
		{"batch_insert_1k", kLookup},
		{"upsert_batch", kLookup},
		{"scan_filter_project", kScan},
		{"group_agg", kAggregate},
		{"hash_join", kAggregate},
		{"jsonb_extract_filter", kFeature},
		{"fts_bm25_top_k", kFeature},
		{"churn_space_amp", kFeature},
	}
	for _, s := range specs {
		if matchesFilter(s.name, s.kind.String(), filter) {
			return true
		}
	}
	return false
}

func runAnchorSuite(ctx context.Context, cfg suiteConfig) error {
	if !hasMatchingAnchorCase(cfg.filter) {
		return fmt.Errorf("no anchor cases matched -filter %q", cfg.filter)
	}
	dir, err := os.MkdirTemp("", "ghala-e2e-anchor-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	n := max(cfg.n, 100)
	type anchorEngineHandle struct {
		eng     string
		dbPath  string
		db      *sql.DB
		gdb     *ghala.DB
		closeDB func()
	}
	handles := make([]anchorEngineHandle, 0, len(cfg.engines))
	defer func() {
		for _, h := range handles {
			if h.closeDB != nil {
				h.closeDB()
			}
		}
	}()

	for _, eng := range cfg.engines {
		dbPath := filepath.Join(dir, eng+".db")
		var h anchorEngineHandle
		h.eng = eng
		h.dbPath = dbPath
		if isSQLiteDialect(eng) {
			sqDB, err := openEngine(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync)
			if err != nil {
				return fmt.Errorf("open %s: %w", eng, err)
			}
			h.db = sqDB
			h.closeDB = func() { _ = sqDB.Close() }
		} else {
			dur, err := parseGhalaDurability(cfg.durability)
			if err != nil {
				return err
			}
			opened, err := ghala.Open(dbPath, ghala.WithDurability(dur))
			if err != nil {
				return fmt.Errorf("open %s: %w", eng, err)
			}
			h.gdb = opened
			h.db = opened.SQLDB()
			h.closeDB = func() { _ = opened.Close() }
		}
		if err := setupAnchorDB(ctx, h.db, eng, n); err != nil {
			h.closeDB()
			return fmt.Errorf("setup %s: %w", eng, err)
		}
		handles = append(handles, h)
	}

	stopCPU, err := startSuiteProfiles(cfg)
	if err != nil {
		return err
	}
	profileStopped := false
	defer func() {
		if !profileStopped && stopCPU != nil {
			stopCPU()
		}
	}()

	byEngine := make(map[string][]stats, len(handles))
	dbSizeBytes := make(map[string]int64, len(handles))
	for _, h := range handles {
		res, sizeB, err := runAnchorCases(ctx, h.db, h.gdb, h.eng, h.dbPath, n, cfg.warmup, cfg.iters, cfg.filter)
		if err != nil {
			return fmt.Errorf("run %s: %w", h.eng, err)
		}
		byEngine[h.eng] = res
		dbSizeBytes[h.eng] = sizeB
	}
	stopCPU()
	profileStopped = true

	fmt.Printf("ghala 12-case external anchor: rows=%d iters=%d warmup=%d engines=%v\n",
		n, cfg.iters, cfg.warmup, cfg.engines)
	byEngineMap := make(map[string]map[string]stats, len(handles))
	var repCases []benchCase
	for idx, eng := range cfg.engines {
		fmt.Printf("\n[%s] checkpointed_bytes=%d\n", eng, dbSizeBytes[eng])
		fmt.Printf("%-24s %10s %10s %10s %10s %9s\n", "case", "p50", "p95", "p99", "mean", "allocs/op")
		byEngineMap[eng] = make(map[string]stats, len(byEngine[eng]))
		for _, st := range byEngine[eng] {
			if st.err != nil {
				return fmt.Errorf("%s/%s: %w", eng, st.name, st.err)
			}
			fmt.Printf("%-24s %10s %10s %10s %10s %9d\n",
				st.name, st.p50.Round(time.Microsecond), st.p95.Round(time.Microsecond),
				st.p99.Round(time.Microsecond), st.mean.Round(time.Microsecond), st.allocsPerOp)
			byEngineMap[eng][st.name] = st
			if idx == 0 {
				repCases = append(repCases, benchCase{name: st.name, kind: st.kind})
			}
		}
	}
	rep := buildReport(repCases, byEngineMap, cfg.engines, n, cfg.iters, cfg.warmup, 1, cfg.durability, cfg.sqliteSync)
	return finishSuiteProfilesAndReport(cfg, nil, rep)
}

func setupAnchorDB(ctx context.Context, db *sql.DB, engine string, n int) error {
	if isSQLiteDialect(engine) {
		// Isolate FTS5 index on fts_docs so write workloads on `items` compare pure B+Tree writes fairly.
		ddl := `
			CREATE TABLE depts (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
			CREATE TABLE items (
				id INTEGER PRIMARY KEY,
				dept_id INTEGER NOT NULL,
				score INTEGER NOT NULL,
				title TEXT NOT NULL,
				payload TEXT NOT NULL
			);
			CREATE INDEX idx_items_score ON items(score);
			CREATE TABLE fts_docs (id INTEGER PRIMARY KEY, title TEXT NOT NULL);
			CREATE VIRTUAL TABLE fts_docs_fts USING fts5(title, content='fts_docs', content_rowid='id');
		`
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		insStmt := `INSERT INTO depts (id, name) VALUES (1,'eng'),(2,'ops'),(3,'lab'),(4,'core')`
		if _, err := tx.ExecContext(ctx, insStmt); err != nil {
			return err
		}
		ins, err := tx.PrepareContext(ctx, `INSERT INTO items (id, dept_id, score, title, payload) VALUES (?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = ins.Close() }()
		ftsIns, err := tx.PrepareContext(ctx, `INSERT INTO fts_docs (id, title) VALUES (?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = ftsIns.Close() }()
		for i := 1; i <= n; i++ {
			title := fmt.Sprintf("item %d radio", i)
			if i%7 == 0 {
				title = fmt.Sprintf("solar turbine item %d", i)
			}
			payload := fmt.Sprintf(`{"kind":%q,"rank":%d}`, []string{"alpha", "beta"}[i%2], i%50)
			if _, err := ins.ExecContext(ctx, i, 1+(i%4), i%100, title, payload); err != nil {
				return err
			}
			if _, err := ftsIns.ExecContext(ctx, i, title); err != nil {
				return err
			}
		}
		ftsFill := `INSERT INTO fts_docs_fts(rowid, title) SELECT id, title FROM fts_docs`
		if _, err := tx.ExecContext(ctx, ftsFill); err != nil {
			return err
		}
		return tx.Commit()
	}

	ddl := `
		create table depts { id = int primary_key, name = text not_null }
		create table items {
			id = int primary_key,
			dept_id = int not_null,
			score = int not_null,
			title = text not_null,
			payload = json not_null
		}
		create index idx_items_score on items { score }
		create table fts_docs { id = int primary_key, title = text not_null }
	`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	deptSeed := `insert depts [{ id = 1, name = "eng" }, { id = 2, name = "ops" }, ` +
		`{ id = 3, name = "lab" }, { id = 4, name = "core" }]`
	if _, err := tx.ExecContext(ctx, deptSeed); err != nil {
		return err
	}
	insStmt := `insert items [{ id = $1, dept_id = $2, score = $3, title = $4, payload = $5 }]`
	ins, err := tx.PrepareContext(ctx, insStmt)
	if err != nil {
		return err
	}
	defer func() { _ = ins.Close() }()
	ftsIns, err := tx.PrepareContext(ctx, `insert fts_docs [{ id = $1, title = $2 }]`)
	if err != nil {
		return err
	}
	defer func() { _ = ftsIns.Close() }()
	for i := 1; i <= n; i++ {
		title := fmt.Sprintf("item %d radio", i)
		if i%7 == 0 {
			title = fmt.Sprintf("solar turbine item %d", i)
		}
		payload := fmt.Sprintf(`{"kind":%q,"rank":%d}`, []string{"alpha", "beta"}[i%2], i%50)
		if _, err := ins.ExecContext(ctx, i, 1+(i%4), i%100, title, payload); err != nil {
			return err
		}
		if _, err := ftsIns.ExecContext(ctx, i, title); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `create text index tidx_fts_docs on fts_docs { title } tokenizer:words`)
	return err
}

func runAnchorCases(
	ctx context.Context,
	db *sql.DB,
	gdb *ghala.DB,
	engine, dbPath string,
	n, warmup, iters int,
	filter string,
) ([]stats, int64, error) {
	sq := isSQLiteDialect(engine)
	type anchorCase struct {
		name string
		kind kind
		fn   func(i int) error
	}
	autoID := int64(n) + 1_000_000
	batchID := int64(n) + 10_000_000

	cases := []anchorCase{
		{
			name: "pk_point",
			kind: kLookup,
			fn: func(i int) error {
				q := `from items | filter id == $1 | select { title }`
				if sq {
					q = `SELECT title FROM items WHERE id = ?`
				}
				var title string
				return db.QueryRowContext(ctx, q, 1+(i%n)).Scan(&title)
			},
		},
		{
			name: "index_range",
			kind: kLookup,
			fn: func(i int) error {
				lo := i % 70
				q := `from items | filter score >= $1 && score <= $2 | take 25 | select { id, score }`
				if sq {
					q = `SELECT id, score FROM items WHERE score >= ? AND score <= ? LIMIT 25`
				}
				return drainRowsSQL(ctx, db, q, lo, lo+10)
			},
		},
		{
			name: "ycsb",
			kind: kLookup,
			fn: func(i int) error {
				id := 1 + (i % n)
				if i%2 == 0 {
					q := `from items | filter id == $1 | select { score }`
					if sq {
						q = `SELECT score FROM items WHERE id = ?`
					}
					var sc int64
					return db.QueryRowContext(ctx, q, id).Scan(&sc)
				}
				q := `from items | filter id == $1 | update { score = $2 }`
				if sq {
					q = `UPDATE items SET score = ? WHERE id = ?`
					_, err := db.ExecContext(ctx, q, (i*7)%100, id)
					return err
				}
				_, err := db.ExecContext(ctx, q, id, (i*7)%100)
				return err
			},
		},
		{
			name: "autocommit_insert",
			kind: kLookup,
			fn: func(i int) error {
				autoID++
				if sq {
					q := `INSERT INTO items (id, dept_id, score, title, payload) ` +
						`VALUES (?, 1, 10, 'auto', '{"kind":"alpha","rank":1}')`
					_, err := db.ExecContext(ctx, q, autoID)
					return err
				}
				q := `insert items [{ id = $1, dept_id = 1, score = 10, title = "auto", ` +
					`payload = "{\"kind\":\"alpha\",\"rank\":1}" }]`
				_, err := db.ExecContext(ctx, q, autoID)
				return err
			},
		},
		{
			name: "batch_insert_1k",
			kind: kLookup,
			fn: func(i int) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				q := `insert items [{ id = $1, dept_id = 2, score = 20, title = "batch", ` +
					`payload = "{\"kind\":\"beta\",\"rank\":2}" }]`
				if sq {
					q = `INSERT INTO items (id, dept_id, score, title, payload) ` +
						`VALUES (?, 2, 20, 'batch', '{"kind":"beta","rank":2}')`
				}
				st, err := tx.PrepareContext(ctx, q)
				if err != nil {
					return err
				}
				defer func() { _ = st.Close() }()
				for range 1000 {
					batchID++
					if _, err := st.ExecContext(ctx, batchID); err != nil {
						return err
					}
				}
				return tx.Commit()
			},
		},
		{
			name: "upsert_batch",
			kind: kLookup,
			fn: func(i int) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				q := `insert items [{ id = $1, dept_id = 1, score = $2, title = "up", ` +
					`payload = "{\"kind\":\"alpha\",\"rank\":3}" }] on conflict id do update { score = excluded.score }`
				if sq {
					q = `INSERT INTO items (id, dept_id, score, title, payload) ` +
						`VALUES (?, 1, ?, 'up', '{"kind":"alpha","rank":3}') ` +
						`ON CONFLICT(id) DO UPDATE SET score = excluded.score`
				}
				st, err := tx.PrepareContext(ctx, q)
				if err != nil {
					return err
				}
				defer func() { _ = st.Close() }()
				for k := range 100 {
					id := 1 + ((i*100 + k) % n)
					if _, err := st.ExecContext(ctx, id, k%100); err != nil {
						return err
					}
				}
				return tx.Commit()
			},
		},
		{
			name: "scan_filter_project",
			kind: kScan,
			fn: func(i int) error {
				q := `from items | filter score >= 50 | select { id, title }`
				if sq {
					q = `SELECT id, title FROM items WHERE score >= 50`
				}
				return drainRowsSQL(ctx, db, q)
			},
		},
		{
			name: "group_agg",
			kind: kAggregate,
			fn: func(i int) error {
				q := `from items | group { dept_id } (aggregate { cnt = count, tot = sum score })`
				if sq {
					q = `SELECT dept_id, COUNT(*), SUM(score) FROM items GROUP BY dept_id`
				}
				return drainRowsSQL(ctx, db, q)
			},
		},
		{
			name: "hash_join",
			kind: kAggregate,
			fn: func(i int) error {
				q := `from items | filter score >= 80 | join depts (items.dept_id == depts.id) | ` +
					`select { items.id, depts.name }`
				if sq {
					q = `SELECT i.id, d.name FROM items i JOIN depts d ON i.dept_id = d.id WHERE i.score >= 80`
				}
				return drainRowsSQL(ctx, db, q)
			},
		},
		{
			name: "jsonb_extract_filter",
			kind: kFeature,
			fn: func(i int) error {
				q := `from items | filter (json.get "$.kind" payload) == "alpha" | take 50 | ` +
					`select { id, k = json.get "$.rank" payload }`
				if sq {
					q = `SELECT id, json_extract(payload, '$.rank') FROM items ` +
						`WHERE json_extract(payload, '$.kind') = 'alpha' LIMIT 50`
				}
				return drainRowsSQL(ctx, db, q)
			},
		},
		{
			name: "fts_bm25_top_k",
			kind: kFeature,
			fn: func(i int) error {
				q := `from fts_docs | search "solar" | take 10 | select { id, title }`
				if sq {
					q = `SELECT rowid, title FROM fts_docs_fts WHERE fts_docs_fts MATCH 'solar' ` +
						`ORDER BY bm25(fts_docs_fts) LIMIT 10`
				}
				return drainRowsSQL(ctx, db, q)
			},
		},
		{
			name: "churn_space_amp",
			kind: kFeature,
			fn: func(i int) error {
				// Update a live row and delete+reinsert a real seeded ID so every churn step exercises both paths.
				updID := 1 + (i % n)
				delID := 1 + ((i + n/2) % n)
				if sq {
					sqUpdQ := `UPDATE items SET score = ? WHERE id = ?`
					if _, err := db.ExecContext(ctx, sqUpdQ, (i+17)%100, updID); err != nil {
						return err
					}
					if _, err := db.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, delID); err != nil {
						return err
					}
					q := `INSERT INTO items (id, dept_id, score, title, payload) ` +
						`VALUES (?, 1, ?, 'churn', '{"kind":"alpha","rank":1}')`
					_, err := db.ExecContext(ctx, q, delID, i%100)
					return err
				}
				updQ := `from items | filter id == $1 | update { score = $2 }`
				if _, err := db.ExecContext(ctx, updQ, updID, (i+17)%100); err != nil {
					return err
				}
				if _, err := db.ExecContext(ctx, `from items | filter id == $1 | delete`, delID); err != nil {
					return err
				}
				q := `insert items [{ id = $1, dept_id = 1, score = $2, title = "churn", ` +
					`payload = "{\"kind\":\"alpha\",\"rank\":1}" }]`
				_, err := db.ExecContext(ctx, q, delID, i%100)
				return err
			},
		},
	}

	out := make([]stats, 0, len(cases))
	for _, c := range cases {
		if !matchesFilter(c.name, c.kind.String(), filter) {
			continue
		}
		st, err := measureLoop(warmup, iters, c.fn)
		st.name = c.name
		st.kind = c.kind
		st.engine = engine
		st.err = err
		out = append(out, st)
	}
	if len(out) == 0 {
		return nil, 0, fmt.Errorf("no anchor cases matched -filter %q", filter)
	}
	if sq {
		if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return nil, 0, err
		}
	} else if gdb != nil {
		if _, err := gdb.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
			return nil, 0, err
		}
	}
	return out, dbFileBytes(dbPath), nil
}

func drainRowsSQL(ctx context.Context, db *sql.DB, q string, args ...any) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
	}
	return rows.Err()
}
