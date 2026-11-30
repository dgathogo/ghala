package main

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type coldResult struct {
	op          string
	engine      string
	p50         time.Duration
	p99         time.Duration
	allocsPerOp uint64
	hits        int64
	misses      int64
	evictions   int64
	hitPct      float64
}

func runColdSuite(ctx context.Context, cfg suiteConfig) error {
	poolFrames := max(cfg.poolFrames, 16)
	poolBudgetBytes := int64(poolFrames) * 8192
	// Ensure working set is well above 6x poolBudgetBytes (~6 KiB overflow rows + base catalog).
	minRowsForBudget := int((poolBudgetBytes * 8) / 6144)
	rowCount := max(cfg.n, minRowsForBudget)
	stations := generateStations(rowCount)
	overflowPayload := strings.Repeat("cold-cache-overflow-block-", 240) // ~6.2 KiB

	fmt.Printf("=== Cold-Cache / Constrained Buffer-Pool Suite ===\n")
	fmt.Printf("engines=%v rows=%d pool_frames=%d (budget=%.1f KiB) iters=%d\n",
		cfg.engines, rowCount, poolFrames, float64(poolBudgetBytes)/1024, cfg.iters)

	dir, err := os.MkdirTemp("", "zenith-cold-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var results []coldResult
	for _, eng := range cfg.engines {
		engRes, err := measureColdEngine(ctx, cfg, dir, eng, stations, overflowPayload, poolFrames, poolBudgetBytes)
		if err != nil {
			return fmt.Errorf("cold suite (%s): %w", eng, err)
		}
		results = append(results, engRes...)
	}

	fmt.Printf("\n%-10s %-20s %10s %10s %10s %9s %9s %9s %7s\n",
		"engine", "op", "p50", "p99", "allocs/op", "hits", "misses", "evicts", "hit%")
	for _, r := range results {
		if r.engine == "zenith" {
			fmt.Printf("%-10s %-20s %10s %10s %10d %9d %9d %9d %6.1f%%\n",
				r.engine, r.op, dur(r.p50), dur(r.p99), r.allocsPerOp,
				r.hits, r.misses, r.evictions, r.hitPct)
		} else {
			fmt.Printf("%-10s %-20s %10s %10s %10d %9s %9s %9s %7s\n",
				r.engine, r.op, dur(r.p50), dur(r.p99), r.allocsPerOp, "-", "-", "-", "-")
		}
	}
	return nil
}

func measureColdEngine(
	ctx context.Context,
	cfg suiteConfig,
	dir, eng string,
	stations []station,
	overflowPayload string,
	poolFrames int,
	poolBudgetBytes int64,
) ([]coldResult, error) {
	dbPath := filepath.Join(dir, eng+"_cold.zdb")
	// Populate with default pool first, checkpoint cleanly, then reopen constrained.
	db, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return nil, err
	}
	if err := applySchema(ctx, db, eng); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := loadAll(ctx, db, eng, stations); err != nil {
		_ = db.Close()
		return nil, err
	}

	// Populate bench_overflow across all rows so random overflow probes spill past cache.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	for start := 0; start < len(stations); start += 100 {
		end := min(start+100, len(stations))
		var sb strings.Builder
		args := make([]any, 0, (end-start)*2)
		if isSQLiteDialect(eng) {
			sb.WriteString(`INSERT INTO bench_overflow (id, payload) VALUES `)
			for id := start; id < end; id++ {
				if id > start {
					sb.WriteByte(',')
				}
				sb.WriteString(`(?,?)`)
				args = append(args, id+1, fmt.Sprintf("%06d:%s", id, overflowPayload))
			}
		} else {
			sb.WriteString(`insert bench_overflow [ `)
			for id := start; id < end; id++ {
				if id > start {
					sb.WriteByte(',')
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ id = $%d, payload = $%d }`, p+1, p+2)
				args = append(args, id+1, fmt.Sprintf("%06d:%s", id, overflowPayload))
			}
			sb.WriteString(` ]`)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if isSQLiteDialect(eng) {
		_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	} else {
		_, _ = db.ExecContext(ctx, `checkpoint`)
	}
	_ = db.Close()

	dbBytes := dbFileBytes(dbPath)
	fmt.Printf("populated %s cold dataset: rows=%d db_size=%.2f MiB (ratio=%.1fx pool)\n",
		eng, len(stations), float64(dbBytes)/(1024*1024), float64(dbBytes)/float64(poolBudgetBytes))

	coldDB, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, poolFrames, poolFrames*2)
	if err != nil {
		return nil, err
	}
	defer func() { _ = coldDB.Close() }()

	//nolint:gosec // deterministic random probe sequence for reproducible cold-cache benchmarking
	rng := rand.New(rand.NewSource(99))
	n := len(stations)
	probeIDs := make([]int, max(cfg.iters+cfg.warmup, 256))
	for i := range probeIDs {
		probeIDs[i] = rng.Intn(n)
	}

	type coldOp struct {
		name  string
		iters int
		fn    func(i int) error
	}
	readIters := max(cfg.iters, 40)
	joinIters := max(min(cfg.iters/5, 10), 4)
	ops := []coldOp{
		{
			name:  "cold_pk_point",
			iters: readIters,
			fn: func(i int) error {
				s := stations[probeIDs[i%len(probeIDs)]]
				return drainQuery(ctx, coldDB, eng,
					`SELECT stationuuid, name, url FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | select { stationuuid, name, url }`,
					s.UUID)
			},
		},
		{
			name:  "cold_overflow_read",
			iters: readIters,
			fn: func(i int) error {
				id := probeIDs[i%len(probeIDs)] + 1
				return drainQuery(ctx, coldDB, eng,
					`SELECT id, payload FROM bench_overflow WHERE id = ?`,
					`from bench_overflow | filter id == $1 | select { id, payload }`,
					id)
			},
		},
		{
			name:  "cold_index_range",
			iters: readIters,
			fn: func(i int) error {
				s := stations[probeIDs[i%len(probeIDs)]]
				return drainQuery(ctx, coldDB, eng,
					`SELECT stationuuid, name FROM stations WHERE country = ? LIMIT 50`,
					`from stations | filter country == $1 | select { stationuuid, name } | take 50`,
					s.Country)
			},
		},
		{
			name:  "cold_hash_join",
			iters: joinIters,
			fn: func(i int) error {
				return drainQuery(
					ctx,
					coldDB,
					eng,
					`SELECT s.stationuuid, l.language FROM stations s JOIN station_languages l ON s.stationuuid = l.stationuuid`,
					`from stations | join station_languages (==stationuuid) | select { stationuuid = stations.stationuuid, language = station_languages.language }`,
				)
			},
		},
	}

	var out []coldResult
	for _, op := range ops {
		var before map[string]int64
		if eng == "zenith" {
			before, err = readZenithTelemetry(ctx, coldDB)
			if err != nil {
				return nil, err
			}
		}
		st, err := measureLoop(cfg.warmup, op.iters, nil, op.fn)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op.name, err)
		}
		res := coldResult{
			op:          op.name,
			engine:      eng,
			p50:         st.p50,
			p99:         st.p99,
			allocsPerOp: st.allocsPerOp,
		}
		if eng == "zenith" {
			after, err := readZenithTelemetry(ctx, coldDB)
			if err != nil {
				return nil, err
			}
			res.hits = after["pool_hits_total"] - before["pool_hits_total"]
			res.misses = after["pool_misses_total"] - before["pool_misses_total"]
			res.evictions = after["pages_evicted_total"] - before["pages_evicted_total"]
			if tot := res.hits + res.misses; tot > 0 {
				res.hitPct = 100 * float64(res.hits) / float64(tot)
			}
		}
		out = append(out, res)
	}
	return out, nil
}
