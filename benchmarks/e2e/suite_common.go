package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"slices"
	"time"

	"ghala.dev"
)

type suiteConfig struct {
	engines     []string
	n           int
	iters       int
	warmup      int
	concurrency int
	durability  string
	sqliteSync  string
	filter      string
	out         string
	compare     string
	cpuprofile  string
	membase     string
	memprofile  string
}

func startSuiteProfiles(cfg suiteConfig) (func(), error) {
	if err := writeHeapProfile(cfg.membase); err != nil {
		return nil, fmt.Errorf("membase: %w", err)
	}
	stopCPU, err := startCPUProfile(cfg.cpuprofile)
	if err != nil {
		return nil, fmt.Errorf("cpuprofile: %w", err)
	}
	return stopCPU, nil
}

func finishSuiteProfilesAndReport(cfg suiteConfig, stopCPU func(), rep report) error {
	if stopCPU != nil {
		stopCPU()
	}
	if err := writeHeapProfile(cfg.memprofile); err != nil {
		return fmt.Errorf("memprofile: %w", err)
	}
	if cfg.compare != "" {
		if err := compareWithFile(cfg.compare, rep); err != nil {
			return fmt.Errorf("compare: %w", err)
		}
	}
	if cfg.out != "-" && cfg.out != "" {
		if err := writeReportFile(cfg.out, rep); err != nil {
			return fmt.Errorf("write results: %w", err)
		}
		fmt.Printf("\nwrote %s\n", cfg.out)
	}
	return nil
}

func isSQLiteDialect(engine string) bool {
	return engine != "ghala"
}

// openEngine opens one engine handle. SQLite runs in WAL mode with the requested
// synchronous level; Ghala takes its durability mode through the DSN.
func openEngine(ctx context.Context, engine, path, durability, sqliteSync string) (*sql.DB, error) {
	var (
		db  *sql.DB
		err error
	)
	switch engine {
	case "sqlite":
		dsn := path + "?_foreign_keys=1&_busy_timeout=5000&_synchronous=" + sqliteSync + "&_journal_mode=WAL"
		db, err = sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
	case "ghala":
		db, err = ghala.OpenSQL(path + "?durability=" + durability)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown engine %q", engine)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func dbFileBytes(basePath string) int64 {
	var total int64
	for _, p := range []string{basePath, basePath + ".wal", basePath + "-wal", basePath + "-shm"} {
		if fi, err := os.Stat(p); err == nil {
			total += fi.Size()
		}
	}
	return total
}

func measureLoop(warmup, iters int, fn func(i int) error) (stats, error) {
	for i := range warmup {
		if err := fn(i); err != nil {
			return stats{}, err
		}
	}
	durs := make([]time.Duration, iters)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	for i := range iters {
		start := time.Now()
		err := fn(i)
		durs[i] = time.Since(start)
		if err != nil {
			return stats{}, err
		}
	}
	runtime.ReadMemStats(&m1)
	totalAllocs := m1.Mallocs - m0.Mallocs
	totalBytes := m1.TotalAlloc - m0.TotalAlloc
	slices.Sort(durs)
	var sum time.Duration
	for _, d := range durs {
		sum += d
	}
	out := stats{
		p50:  percentile(durs, 50),
		p95:  percentile(durs, 95),
		p99:  percentile(durs, 99),
		mean: sum / time.Duration(max(iters, 1)),
	}
	if iters > 0 {
		out.allocsPerOp = totalAllocs / uint64(iters)
		out.bytesPerOp = totalBytes / uint64(iters)
	}
	return out, nil
}
