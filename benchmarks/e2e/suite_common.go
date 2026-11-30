package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	zenith "github.com/dgathogo/zenithdb"
)

type suiteConfig struct {
	engines           []string
	n                 int
	iters             int
	warmup            int
	concurrency       int
	durability        string
	sqliteSync        string
	scales            []int
	poolFrames        int
	churnOps          int
	walMB             []int
	matrixConcurrency []int
	largeTxRows       []int
	soakDuration      time.Duration
	soakSample        time.Duration
}

func isSQLiteDialect(engine string) bool {
	return engine != "zenith"
}

func openEngineConfigured(
	ctx context.Context,
	engine, path, durability, sqliteSync string,
	poolFrames, maxPoolFrames int,
) (*sql.DB, error) {
	var (
		db  *sql.DB
		err error
	)
	switch engine {
	case "sqlite", "cgosqlite":
		dsn := path + "?_foreign_keys=1&_busy_timeout=5000&_synchronous=" + sqliteSync + "&_journal_mode=WAL"
		driverName := engine
		db, err = sql.Open(driverName, dsn)
		if err != nil {
			return nil, err
		}
		if engine == "cgosqlite" {
			// Ensure PRAGMAs execute cleanly on the pooled connection.
			db.SetMaxOpenConns(1)
			for _, pragma := range []string{
				"PRAGMA foreign_keys = ON",
				"PRAGMA busy_timeout = 5000",
				"PRAGMA journal_mode = WAL",
				"PRAGMA synchronous = " + sqliteSync,
			} {
				if _, perr := db.ExecContext(ctx, pragma); perr != nil {
					_ = db.Close()
					return nil, perr
				}
			}
		}
		if poolFrames > 0 {
			// Each ZenithDB frame is 8 KiB; negative cache_size sets SQLite's page cache in KiB.
			cacheKiB := poolFrames * 8
			if _, perr := db.ExecContext(ctx, fmt.Sprintf("PRAGMA cache_size = -%d", cacheKiB)); perr != nil {
				_ = db.Close()
				return nil, perr
			}
		}
	case "zenith":
		dsn := path + "?durability=" + durability
		if poolFrames > 0 {
			dsn += fmt.Sprintf("&buffer_pool_frames=%d", poolFrames)
		}
		if maxPoolFrames > 0 {
			dsn += fmt.Sprintf("&max_buffer_pool_frames=%d", maxPoolFrames)
		}
		db, err = zenith.Open(dsn)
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

func parseIntCSV(s string) ([]int, error) {
	var out []int
	for part := range strings.SplitSeq(s, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		v, err := strconv.Atoi(trimmed)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("invalid positive integer list entry %q in %q", trimmed, s)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty integer list %q", s)
	}
	return out, nil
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

func currentRSSBytes() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil || ru.Maxrss <= 0 {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return uint64(ru.Maxrss)
	}
	return uint64(ru.Maxrss) * 1024
}

func heapInuseBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapInuse
}

func heapAllocBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func openFDCount() int {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

func readZenithTelemetry(ctx context.Context, db *sql.DB) (map[string]int64, error) {
	rows, err := db.QueryContext(ctx, `from information_schema.telemetry | select { metric_name, value }`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]int64, 16)
	for rows.Next() {
		var name string
		var val int64
		if err := rows.Scan(&name, &val); err != nil {
			return nil, err
		}
		out[name] = val
	}
	return out, rows.Err()
}

func copyFileBytes(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	//nolint:gosec // benchmark harness copies temporary database files inside os.MkdirTemp
	return os.WriteFile(dst, data, 0o600)
}

func measureLoop(
	warmup, iters int,
	reset func() error,
	fn func(i int) error,
) (stats, error) {
	for i := range warmup {
		if reset != nil {
			if err := reset(); err != nil {
				return stats{}, err
			}
		}
		if err := fn(i); err != nil {
			return stats{}, err
		}
	}
	durs := make([]time.Duration, iters)
	var m0, m1 runtime.MemStats
	if reset == nil {
		runtime.GC()
		runtime.ReadMemStats(&m0)
	}
	var totalAllocs, totalBytes uint64
	for i := range iters {
		if reset != nil {
			if err := reset(); err != nil {
				return stats{}, err
			}
			var mb, ma runtime.MemStats
			runtime.ReadMemStats(&mb)
			start := time.Now()
			err := fn(i)
			durs[i] = time.Since(start)
			runtime.ReadMemStats(&ma)
			if err != nil {
				return stats{}, err
			}
			totalAllocs += ma.Mallocs - mb.Mallocs
			totalBytes += ma.TotalAlloc - mb.TotalAlloc
		} else {
			start := time.Now()
			err := fn(i)
			durs[i] = time.Since(start)
			if err != nil {
				return stats{}, err
			}
		}
	}
	if reset == nil {
		runtime.ReadMemStats(&m1)
		totalAllocs = m1.Mallocs - m0.Mallocs
		totalBytes = m1.TotalAlloc - m0.TotalAlloc
	}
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

func percentilePermille(sorted []time.Duration, pm int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := len(sorted) * pm / 1000
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
