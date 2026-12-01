package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type openMetric struct {
	phase       string
	engine      string
	scaleLabel  string
	p50         time.Duration
	p99         time.Duration
	allocsPerOp uint64
	walMB       float64
	replayed    int64
}

func runOpenSuite(ctx context.Context, cfg suiteConfig) error {
	fmt.Printf("=== Cold-Open Catalog & WAL Recovery Scaling Suite ===\n")
	fmt.Printf("engines=%v wal_mb=%v\n", cfg.engines, cfg.walMB)

	dir, err := os.MkdirTemp("", "ghala-open-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var results []openMetric

	// 1. Catalog scaling across 10, 50, 100 tables.
	for _, tables := range []int{10, 50, 100} {
		for _, eng := range cfg.engines {
			m, err := measureCatalogOpen(ctx, cfg, dir, eng, tables)
			if err != nil {
				return fmt.Errorf("catalog open (tables=%d, eng=%s): %w", tables, eng, err)
			}
			results = append(results, m)
		}
	}

	// 2. Uncheckpointed WAL replay scaling for Ghala (if ghala enabled).
	if slices.Contains(cfg.engines, "ghala") {
		for _, mb := range cfg.walMB {
			m, err := measureWALReplayOpen(ctx, cfg, dir, mb)
			if err != nil {
				return fmt.Errorf("wal replay open (%d MiB): %w", mb, err)
			}
			results = append(results, m)
		}
	}

	fmt.Printf("\n%-12s %-8s %-12s %10s %10s %10s %8s %10s\n",
		"phase", "engine", "scale", "p50", "p99", "allocs/op", "walMB", "replayed")
	for _, r := range results {
		fmt.Printf("%-12s %-8s %-12s %10s %10s %10d %8.2f %10d\n",
			r.phase, r.engine, r.scaleLabel, dur(r.p50), dur(r.p99), r.allocsPerOp, r.walMB, r.replayed)
	}
	return nil
}

func measureCatalogOpen(
	ctx context.Context,
	cfg suiteConfig,
	dir, eng string,
	tableCount int,
) (openMetric, error) {
	srcPath := filepath.Join(dir, fmt.Sprintf("%s_cat_%d_src.ghala", eng, tableCount))
	db, err := openEngineConfigured(ctx, eng, srcPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return openMetric{}, err
	}

	for t := range tableCount {
		var ddl string
		if isSQLiteDialect(eng) {
			ddl = fmt.Sprintf(
				`CREATE TABLE tbl_%03d (id INTEGER PRIMARY KEY, code TEXT NOT NULL, v INTEGER NOT NULL); CREATE INDEX idx_%03d_code ON tbl_%03d(code);`,
				t,
				t,
				t,
			)
		} else {
			ddl = fmt.Sprintf(
				`create table tbl_%03d { id = int primary_key, code = text not_null, v = int not_null }
create index idx_%03d_code on tbl_%03d { code }`,
				t, t, t,
			)
		}
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			_ = db.Close()
			return openMetric{}, err
		}
	}
	if isSQLiteDialect(eng) {
		_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	} else {
		_, _ = db.ExecContext(ctx, `checkpoint`)
	}
	_ = db.Close()

	const opens = 5
	var active *sql.DB
	seq := 0
	st, err := measureLoop(1, opens, func() error {
		if active != nil {
			_ = active.Close()
			active = nil
		}
		seq++
		dst := filepath.Join(dir, fmt.Sprintf("%s_cat_%d_run_%d.ghala", eng, tableCount, seq))
		return copyFileBytes(srcPath, dst)
	}, func(i int) error {
		dst := filepath.Join(dir, fmt.Sprintf("%s_cat_%d_run_%d.ghala", eng, tableCount, seq))
		h, oerr := openEngineConfigured(ctx, eng, dst, cfg.durability, cfg.sqliteSync, 0, 0)
		if oerr != nil {
			return oerr
		}
		active = h
		return nil
	})
	if active != nil {
		_ = active.Close()
	}
	if err != nil {
		return openMetric{}, err
	}
	return openMetric{
		phase:       "catalog",
		engine:      eng,
		scaleLabel:  fmt.Sprintf("%d tables", tableCount),
		p50:         st.p50,
		p99:         st.p99,
		allocsPerOp: st.allocsPerOp,
	}, nil
}

func measureWALReplayOpen(
	ctx context.Context,
	cfg suiteConfig,
	dir string,
	targetMB int,
) (openMetric, error) {
	srcBase := filepath.Join(dir, fmt.Sprintf("ghala_wal_%d_src.ghala", targetMB))
	db, err := openEngineConfigured(ctx, "ghala", srcBase, "process-crash", cfg.sqliteSync, 0, 0)
	if err != nil {
		return openMetric{}, err
	}
	if _, err := db.ExecContext(ctx, `
create table wal_log { id = int primary_key, tag = text not_null, body = text not_null }
create index idx_wal_tag on wal_log { tag }
checkpoint
`); err != nil {
		_ = db.Close()
		return openMetric{}, err
	}

	targetBytes := int64(targetMB) * 1024 * 1024
	payload := strings.Repeat("wal-replay-payload-", 45) // ~855 B inline
	id := 1
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			_ = db.Close()
			return openMetric{}, err
		}
		var sb strings.Builder
		sb.WriteString(`insert wal_log [ `)
		args := make([]any, 0, 150)
		for k := range 50 {
			if k > 0 {
				sb.WriteByte(',')
			}
			p := len(args)
			fmt.Fprintf(&sb, `{ id = $%d, tag = $%d, body = $%d }`, p+1, p+2, p+3)
			args = append(args, id, fmt.Sprintf("tag-%02d", id%32), payload)
			id++
		}
		sb.WriteString(` ]`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return openMetric{}, err
		}
		if err := tx.Commit(); err != nil {
			_ = db.Close()
			return openMetric{}, err
		}
		if fi, serr := os.Stat(srcBase + ".wal"); serr == nil && fi.Size() >= targetBytes {
			break
		}
	}

	// Copy the uncheckpointed .ghala + .wal pair *before* Close (which checkpoints and clears .wal).
	snapBase := filepath.Join(dir, fmt.Sprintf("ghala_wal_%d_snap.ghala", targetMB))
	if err := copyFileBytes(srcBase, snapBase); err != nil {
		_ = db.Close()
		return openMetric{}, err
	}
	if err := copyFileBytes(srcBase+".wal", snapBase+".wal"); err != nil {
		_ = db.Close()
		return openMetric{}, err
	}
	walFI, _ := os.Stat(snapBase + ".wal")
	walBytes := int64(0)
	if walFI != nil {
		walBytes = walFI.Size()
	}
	_ = db.Close()

	var replayedFrames int64
	var active *sql.DB
	seq := 0
	st, err := measureLoop(1, 3, func() error {
		if active != nil {
			_ = active.Close()
			active = nil
		}
		seq++
		dst := filepath.Join(dir, fmt.Sprintf("ghala_wal_%d_run_%d.ghala", targetMB, seq))
		if err := copyFileBytes(snapBase, dst); err != nil {
			return err
		}
		return copyFileBytes(snapBase+".wal", dst+".wal")
	}, func(i int) error {
		dst := filepath.Join(dir, fmt.Sprintf("ghala_wal_%d_run_%d.ghala", targetMB, seq))
		h, oerr := openEngineConfigured(ctx, "ghala", dst, cfg.durability, cfg.sqliteSync, 0, 0)
		if oerr != nil {
			return oerr
		}
		if m, merr := readGhalaTelemetry(ctx, h); merr == nil {
			replayedFrames = m["wal_frames_replayed_total"]
		}
		active = h
		return nil
	})
	if active != nil {
		_ = active.Close()
	}
	if err != nil {
		return openMetric{}, err
	}

	return openMetric{
		phase:       "wal_replay",
		engine:      "ghala",
		scaleLabel:  fmt.Sprintf("%d MiB", targetMB),
		p50:         st.p50,
		p99:         st.p99,
		allocsPerOp: st.allocsPerOp,
		walMB:       float64(walBytes) / (1024 * 1024),
		replayed:    replayedFrames,
	}, nil
}
