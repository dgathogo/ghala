package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type durabilityMetric struct {
	mode     string
	engine   string
	writers  int
	tps      float64
	p50      time.Duration
	p99      time.Duration
	p999     time.Duration
	busyErrs int64
	gateBusy int64
	readP50  time.Duration
	readP99  time.Duration
}

func runDurabilitySuite(ctx context.Context, cfg suiteConfig) error {
	fmt.Printf("=== Durability & Multi-Writer Group-Commit Matrix ===\n")
	fmt.Printf("engines=%v concurrency=%v iters_per_writer=%d\n",
		cfg.engines, cfg.matrixConcurrency, cfg.iters)

	modes := []struct {
		label      string
		durability string
		sqliteSync string
	}{
		{label: "power-loss", durability: "power-loss", sqliteSync: "FULL"},
		{label: "process-crash", durability: "process-crash", sqliteSync: "NORMAL"},
	}

	dir, err := os.MkdirTemp("", "zenith-durability-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var results []durabilityMetric
	for _, m := range modes {
		for _, w := range cfg.matrixConcurrency {
			for _, eng := range cfg.engines {
				res, err := measureDurabilityPoint(ctx, dir, eng, m.label, m.durability, m.sqliteSync, w, cfg.iters)
				if err != nil {
					return fmt.Errorf("durability mode=%s w=%d eng=%s: %w", m.label, w, eng, err)
				}
				results = append(results, res)
			}
		}
	}

	fmt.Printf("\n%-14s %-8s %7s %9s %10s %10s %10s %8s %8s %10s %10s\n",
		"mode", "engine", "writers", "tps", "w_p50", "w_p99", "w_p99.9", "busyErr", "gateBsy", "r_p50", "r_p99")
	for _, r := range results {
		gateStr := "-"
		if r.engine == "zenith" {
			gateStr = strconv.FormatInt(r.gateBusy, 10)
		}
		fmt.Printf("%-14s %-8s %7d %9.0f %10s %10s %10s %8d %8s %10s %10s\n",
			r.mode, r.engine, r.writers, r.tps,
			dur(r.p50), dur(r.p99), dur(r.p999),
			r.busyErrs, gateStr, dur(r.readP50), dur(r.readP99))
	}
	return nil
}

func measureDurabilityPoint(
	ctx context.Context,
	dir, eng, modeLabel, durability, sqliteSync string,
	writers, itersPerWriter int,
) (durabilityMetric, error) {
	dbPath := filepath.Join(dir, fmt.Sprintf("%s_%s_w%d.zdb", eng, modeLabel, writers))
	db, err := openEngineConfigured(ctx, eng, dbPath, durability, sqliteSync, 0, 0)
	if err != nil {
		return durabilityMetric{}, err
	}
	defer func() { _ = db.Close() }()

	if isSQLiteDialect(eng) {
		db.SetMaxOpenConns(max(writers+4, 8))
	}

	ddl := `
create table kv_mtx { id = int primary_key, v = int not_null }
create table append_mtx { id = int primary_key autoincrement, w = int not_null, seq = int not_null }
`
	if isSQLiteDialect(eng) {
		ddl = `
CREATE TABLE kv_mtx (id INTEGER PRIMARY KEY, v INTEGER NOT NULL);
CREATE TABLE append_mtx (id INTEGER PRIMARY KEY AUTOINCREMENT, w INTEGER NOT NULL, seq INTEGER NOT NULL);
`
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return durabilityMetric{}, err
	}

	const readRows = 256
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return durabilityMetric{}, err
	}
	for id := range readRows {
		q := `insert kv_mtx [ { id = $1, v = $2 } ]`
		if isSQLiteDialect(eng) {
			q = `INSERT INTO kv_mtx (id, v) VALUES (?, ?)`
		}
		if _, err := tx.ExecContext(ctx, q, id+1, id); err != nil {
			_ = tx.Rollback()
			return durabilityMetric{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return durabilityMetric{}, err
	}

	var beforeGateBusy int64
	if eng == "zenith" {
		if m, merr := readZenithTelemetry(ctx, db); merr == nil {
			beforeGateBusy = m["gate_busy_total"]
		}
	}

	readStop := make(chan struct{})
	var (
		readMu    sync.Mutex
		readDurs  []time.Duration
		readWG    sync.WaitGroup
		writeErrs atomic.Int64
		committed atomic.Int64
	)
	for r := range 2 {
		readWG.Add(1)
		go func(worker int) {
			defer readWG.Done()
			var local []time.Duration
			i := worker
			for {
				select {
				case <-readStop:
					readMu.Lock()
					readDurs = append(readDurs, local...)
					readMu.Unlock()
					return
				default:
				}
				t0 := time.Now()
				_ = drainQuery(ctx, db, eng,
					`SELECT v FROM kv_mtx WHERE id = ?`,
					`from kv_mtx | filter id == $1 | select { v }`,
					(i%readRows)+1)
				local = append(local, time.Since(t0))
				i += 2
			}
		}(r)
	}

	writeSamples := make([][]time.Duration, writers)
	var writeWG sync.WaitGroup
	start := time.Now()
	for w := range writers {
		writeWG.Add(1)
		go func(worker int) {
			defer writeWG.Done()
			durs := make([]time.Duration, 0, itersPerWriter)
			for seq := range itersPerWriter {
				t0 := time.Now()
				err := execQuery(ctx, db, eng,
					`INSERT INTO append_mtx (w, seq) VALUES (?, ?)`,
					`insert append_mtx [ { w = $1, seq = $2 } ]`,
					worker, seq)
				if err != nil {
					writeErrs.Add(1)
					continue
				}
				durs = append(durs, time.Since(t0))
				committed.Add(1)
			}
			writeSamples[worker] = durs
		}(w)
	}
	writeWG.Wait()
	elapsed := time.Since(start)
	close(readStop)
	readWG.Wait()

	var afterGateBusy int64
	if eng == "zenith" {
		if m, merr := readZenithTelemetry(ctx, db); merr == nil {
			afterGateBusy = m["gate_busy_total"]
		}
	}

	var allWrite []time.Duration
	for _, ws := range writeSamples {
		allWrite = append(allWrite, ws...)
	}
	slices.Sort(allWrite)
	slices.Sort(readDurs)

	return durabilityMetric{
		mode:     modeLabel,
		engine:   eng,
		writers:  writers,
		tps:      float64(committed.Load()) / max(elapsed.Seconds(), 1e-9),
		p50:      percentile(allWrite, 50),
		p99:      percentile(allWrite, 99),
		p999:     percentilePermille(allWrite, 999),
		busyErrs: writeErrs.Load(),
		gateBusy: afterGateBusy - beforeGateBusy,
		readP50:  percentile(readDurs, 50),
		readP99:  percentile(readDurs, 99),
	}, nil
}
