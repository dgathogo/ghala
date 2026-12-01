package main

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

type scaleMetric struct {
	op          string
	n           int
	engine      string
	p50         time.Duration
	p99         time.Duration
	allocsPerOp uint64
	heapInuseMB float64
	rssMB       float64
	diskMB      float64
	envelope    string
}

func runScaleSuite(ctx context.Context, cfg suiteConfig) error {
	fmt.Printf("=== Scale-Curve Suite ===\n")
	fmt.Printf("engines=%v scales=%v iters=%d warmup=%d\n", cfg.engines, cfg.scales, cfg.iters, cfg.warmup)

	var all []scaleMetric
	baseByKey := make(map[string]scaleMetric)

	for _, n := range cfg.scales {
		stations := generateStations(n)
		for _, eng := range cfg.engines {
			metrics, err := measureScalePoint(ctx, cfg, eng, stations)
			if err != nil {
				return fmt.Errorf("scale n=%d engine=%s: %w", n, eng, err)
			}
			for _, m := range metrics {
				key := m.engine + ":" + m.op
				if base, ok := baseByKey[key]; ok {
					m.envelope = checkScaleEnvelope(m.op, base, m)
				} else {
					baseByKey[key] = m
					m.envelope = "baseline"
				}
				all = append(all, m)
			}
		}
	}

	fmt.Printf("\n%-10s %-18s %8s %10s %10s %10s %9s %9s %9s %s\n",
		"engine", "op", "rows", "p50", "p99", "allocs/op", "heapMB", "rssMB", "diskMB", "envelope")
	for _, m := range all {
		fmt.Printf("%-10s %-18s %8d %10s %10s %10d %9.1f %9.1f %9.2f %s\n",
			m.engine, m.op, m.n, dur(m.p50), dur(m.p99), m.allocsPerOp,
			m.heapInuseMB, m.rssMB, m.diskMB, m.envelope)
	}
	return nil
}

func checkScaleEnvelope(op string, base, cur scaleMetric) string {
	if base.p50 <= 0 || cur.n <= base.n {
		return "ok"
	}
	ratioN := float64(cur.n) / float64(base.n)
	ratioTime := float64(cur.p50) / float64(max(base.p50.Nanoseconds(), 1))
	switch op {
	case "pk_point", "index_range":
		allowed := (math.Log2(float64(cur.n)) / math.Log2(float64(max(base.n, 2)))) * 2.5
		if ratioTime > max(allowed, 3.0) {
			return fmt.Sprintf("WARN %.2fx (>O(log N) %.2fx)", ratioTime, allowed)
		}
		return fmt.Sprintf("ok (%.2fx)", ratioTime)
	default:
		allowed := ratioN * (math.Log2(float64(cur.n)) / math.Log2(float64(max(base.n, 2)))) * 2.5
		if ratioTime > max(allowed, 3.0) {
			return fmt.Sprintf("WARN %.2fx (>O(N log N) %.2fx)", ratioTime, allowed)
		}
		return fmt.Sprintf("ok (%.2fx)", ratioTime)
	}
}

func measureScalePoint(
	ctx context.Context,
	cfg suiteConfig,
	eng string,
	stations []station,
) ([]scaleMetric, error) {
	dir, err := os.MkdirTemp("", "ghala-scale-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	dbPath := filepath.Join(dir, eng+".ghala")
	db, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	if err := applySchema(ctx, db, eng); err != nil {
		return nil, err
	}

	var peakHeap uint64
	recordHeap := func() {
		if h := heapInuseBytes(); h > peakHeap {
			peakHeap = h
		}
	}

	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	loadStart := time.Now()
	if err := loadAll(ctx, db, eng, stations); err != nil {
		return nil, err
	}
	loadDur := time.Since(loadStart)
	runtime.ReadMemStats(&ms1)
	recordHeap()

	n := len(stations)
	var out []scaleMetric
	addMetric := func(op string, st stats) {
		recordHeap()
		out = append(out, scaleMetric{
			op:          op,
			n:           n,
			engine:      eng,
			p50:         st.p50,
			p99:         st.p99,
			allocsPerOp: st.allocsPerOp,
			heapInuseMB: float64(peakHeap) / (1024 * 1024),
			rssMB:       float64(currentRSSBytes()) / (1024 * 1024),
			diskMB:      float64(dbFileBytes(dbPath)) / (1024 * 1024),
		})
	}

	addMetric("bulk_load", stats{
		p50:         loadDur,
		p99:         loadDur,
		allocsPerOp: (ms1.Mallocs - ms0.Mallocs),
	})

	readIters := max(cfg.iters, 20)
	scanIters := max(min(cfg.iters, 15), 5)
	uuidAt := func(i int) string { return stations[i%n].UUID }
	countryAt := func(i int) string { return stations[i%n].Country }

	st, err := measureLoop(cfg.warmup, readIters, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, name FROM stations WHERE stationuuid = ?`,
			`from stations | filter stationuuid == $1 | select { stationuuid, name }`,
			uuidAt(i))
	})
	if err != nil {
		return nil, err
	}
	addMetric("pk_point", st)

	st, err = measureLoop(cfg.warmup, readIters, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, name FROM stations WHERE country = ? LIMIT 20`,
			`from stations | filter country == $1 | select { stationuuid, name } | take 20`,
			countryAt(i))
	})
	if err != nil {
		return nil, err
	}
	addMetric("index_range", st)

	st, err = measureLoop(min(cfg.warmup, 2), scanIters, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, clickcount FROM stations ORDER BY clickcount DESC LIMIT 20`,
			`from stations | sort { -clickcount } | take 20 | select { stationuuid, clickcount }`)
	})
	if err != nil {
		return nil, err
	}
	addMetric("sort_top_n", st)

	st, err = measureLoop(min(cfg.warmup, 2), scanIters, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, name FROM stations ORDER BY name`,
			`from stations | sort { name } | select { stationuuid, name }`)
	})
	if err != nil {
		return nil, err
	}
	addMetric("sort_full", st)

	st, err = measureLoop(min(cfg.warmup, 2), scanIters, nil, func(i int) error {
		return drainQuery(
			ctx,
			db,
			eng,
			`SELECT s.stationuuid, l.language FROM stations s JOIN station_languages l ON s.stationuuid = l.stationuuid`,
			`from stations | join station_languages (==stationuuid) | select { stationuuid = stations.stationuuid, language = station_languages.language }`,
		)
	})
	if err != nil {
		return nil, err
	}
	addMetric("hash_join", st)

	st, err = measureLoop(min(cfg.warmup, 2), scanIters, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, COUNT(*) FROM station_tags GROUP BY stationuuid`,
			`from station_tags | group {stationuuid} (aggregate { n = count })`)
	})
	if err != nil {
		return nil, err
	}
	addMetric("group_high_card", st)

	// Measure CREATE INDEX on populated table.
	idxIter := 0
	st, err = measureLoop(1, 3, func() error {
		idxName := fmt.Sprintf("idx_scale_votes_%d", idxIter)
		if isSQLiteDialect(eng) {
			_, _ = db.ExecContext(ctx, "DROP INDEX IF EXISTS "+idxName)
		} else {
			_, _ = db.ExecContext(ctx, "drop index if exists "+idxName)
		}
		return nil
	}, func(i int) error {
		idxIter++
		idxName := fmt.Sprintf("idx_scale_votes_%d", idxIter)
		if isSQLiteDialect(eng) {
			return execQuery(ctx, db, eng, "CREATE INDEX "+idxName+" ON stations(votes)", "")
		}
		return execQuery(ctx, db, eng, "", "create index "+idxName+" on stations { votes }")
	})
	if err != nil {
		return nil, err
	}
	addMetric("create_index", st)

	// Checkpoint after dirty writes.
	dirtyIter := 0
	st, err = measureLoop(1, 3, func() error {
		dirtyIter++
		return execQuery(ctx, db, eng,
			`UPDATE stations SET votes = votes + 1 WHERE stationuuid = ?`,
			`from stations | filter stationuuid == $1 | update { votes = votes + 1 }`,
			uuidAt(dirtyIter))
	}, func(i int) error {
		if isSQLiteDialect(eng) {
			_, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
			return err
		}
		_, err := db.ExecContext(ctx, `checkpoint`)
		return err
	})
	if err != nil {
		return nil, err
	}
	addMetric("checkpoint_dirty", st)

	// Recovery/reopen after close.
	_ = db.Close()
	snapPath := filepath.Join(dir, eng+"_reopen_src.ghala")
	if err := copyFileBytes(dbPath, snapPath); err != nil {
		return nil, err
	}
	var openHandle *sql.DB
	reopenSeq := 0
	st, err = measureLoop(1, 3, func() error {
		if openHandle != nil {
			_ = openHandle.Close()
			openHandle = nil
		}
		reopenSeq++
		dst := filepath.Join(dir, fmt.Sprintf("%s_reopen_%d.ghala", eng, reopenSeq))
		return copyFileBytes(snapPath, dst)
	}, func(i int) error {
		dst := filepath.Join(dir, fmt.Sprintf("%s_reopen_%d.ghala", eng, reopenSeq))
		h, oerr := openEngineConfigured(ctx, eng, dst, cfg.durability, cfg.sqliteSync, 0, 0)
		if oerr != nil {
			return oerr
		}
		openHandle = h
		return nil
	})
	if openHandle != nil {
		_ = openHandle.Close()
	}
	if err != nil {
		return nil, err
	}
	addMetric("recovery_reopen", st)

	return out, nil
}
