package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type largeTxMetric struct {
	engine string
	rows   int
	phase  string
	dur    time.Duration
	heapMB float64
	allocs uint64
}

func runLargeTxSuite(ctx context.Context, cfg suiteConfig) error {
	fmt.Printf("=== Large Single-Transaction DML & Rollback Suite ===\n")
	fmt.Printf("engines=%v rows=%v\n", cfg.engines, cfg.largeTxRows)

	dir, err := os.MkdirTemp("", "ghala-largetx-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var results []largeTxMetric
	for _, n := range cfg.largeTxRows {
		for _, eng := range cfg.engines {
			res, err := measureLargeTx(ctx, cfg, dir, eng, n)
			if err != nil {
				return fmt.Errorf("largetx n=%d eng=%s: %w", n, eng, err)
			}
			results = append(results, res...)
		}
	}

	fmt.Printf("\n%-8s %8s %-20s %10s %8s %12s\n",
		"engine", "rows", "phase", "dur", "heapMB", "allocs")
	for _, r := range results {
		fmt.Printf("%-8s %8d %-20s %10s %8.1f %12d\n",
			r.engine, r.rows, r.phase, dur(r.dur), r.heapMB, r.allocs)
	}
	return nil
}

func measureLargeTx(
	ctx context.Context,
	cfg suiteConfig,
	dir, eng string,
	n int,
) ([]largeTxMetric, error) {
	dbPath := filepath.Join(dir, fmt.Sprintf("%s_largetx_%d.ghala", eng, n))
	db, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	ddl := `
create table big_tx { id = int primary_key, k = text not_null, v = int not_null }
create index idx_big_tx_k on big_tx { k }
`
	if isSQLiteDialect(eng) {
		ddl = `
CREATE TABLE big_tx (id INTEGER PRIMARY KEY, k TEXT NOT NULL, v INTEGER NOT NULL);
CREATE INDEX idx_big_tx_k ON big_tx(k);
`
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return nil, err
	}

	var out []largeTxMetric
	record := func(phase string, d time.Duration, allocs uint64) {
		out = append(out, largeTxMetric{
			engine: eng,
			rows:   n,
			phase:  phase,
			dur:    d,
			heapMB: float64(heapInuseBytes()) / (1024 * 1024),
			allocs: allocs,
		})
	}

	insertRangeInTx := func(tx *sql.Tx, startID, count int) error {
		const batch = 500
		for off := 0; off < count; off += batch {
			end := min(off+batch, count)
			var sb strings.Builder
			args := make([]any, 0, (end-off)*3)
			if isSQLiteDialect(eng) {
				sb.WriteString(`INSERT INTO big_tx (id, k, v) VALUES `)
				for j := off; j < end; j++ {
					if j > off {
						sb.WriteByte(',')
					}
					id := startID + j
					sb.WriteString(`(?,?,?)`)
					args = append(args, id, fmt.Sprintf("k-%06d", id), id)
				}
			} else {
				sb.WriteString(`insert big_tx [ `)
				for j := off; j < end; j++ {
					if j > off {
						sb.WriteByte(',')
					}
					id := startID + j
					p := len(args)
					fmt.Fprintf(&sb, `{ id = $%d, k = $%d, v = $%d }`, p+1, p+2, p+3)
					args = append(args, id, fmt.Sprintf("k-%06d", id), id)
				}
				sb.WriteString(` ]`)
			}
			if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
				return err
			}
		}
		return nil
	}

	// 1. Single-tx bulk insert + commit.
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 := time.Now()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := insertRangeInTx(tx, 1, n); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	insertDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)
	record("insert_commit", insertDur, ms1.Mallocs-ms0.Mallocs)

	// 2. RYOW indexed point probe inside an open tx staging N new uncommitted rows.
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := insertRangeInTx(tx, n+1, n); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 = time.Now()
	const ryowProbes = 100
	for p := range ryowProbes {
		targetID := n + 1 + ((p * 97) % n)
		q := `from big_tx | filter id == $1 | select { id, v }`
		if isSQLiteDialect(eng) {
			q = `SELECT id, v FROM big_tx WHERE id = ?`
		}
		var gotID, gotV int64
		if serr := tx.QueryRowContext(ctx, q, targetID).Scan(&gotID, &gotV); serr != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("ryow probe %d: %w", targetID, serr)
		}
	}
	ryowDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)
	if err := tx.Rollback(); err != nil {
		return nil, err
	}
	record("ryow_100_probes", ryowDur, ms1.Mallocs-ms0.Mallocs)

	// 3. Single-tx bulk update + commit.
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 = time.Now()
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	uq := `from big_tx | update { v = v + 1 }`
	if isSQLiteDialect(eng) {
		uq = `UPDATE big_tx SET v = v + 1`
	}
	if _, err := tx.ExecContext(ctx, uq); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)
	record("update_commit", updDur, ms1.Mallocs-ms0.Mallocs)

	// 4. Single-tx bulk delete + rollback.
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	dq := `from big_tx | delete`
	if isSQLiteDialect(eng) {
		dq = `DELETE FROM big_tx`
	}
	if _, err := tx.ExecContext(ctx, dq); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 = time.Now()
	if err := tx.Rollback(); err != nil {
		return nil, err
	}
	rbDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)
	record("delete_rollback", rbDur, ms1.Mallocs-ms0.Mallocs)

	cnt, err := countBigTx(ctx, db, eng)
	if err != nil {
		return nil, fmt.Errorf("post-rollback count query: %w", err)
	}
	if cnt != int64(n) {
		return nil, fmt.Errorf("post-rollback count = %d, want %d", cnt, n)
	}

	// 5. Single-tx bulk delete + commit.
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 = time.Now()
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, dq); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	delDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)
	record("delete_commit", delDur, ms1.Mallocs-ms0.Mallocs)

	cnt, err = countBigTx(ctx, db, eng)
	if err != nil {
		return nil, fmt.Errorf("post-commit count query: %w", err)
	}
	if cnt != 0 {
		return nil, fmt.Errorf("post-commit count = %d, want 0", cnt)
	}

	return out, nil
}

func countBigTx(ctx context.Context, db *sql.DB, eng string) (int64, error) {
	q := `from big_tx | aggregate { n = count }`
	if isSQLiteDialect(eng) {
		q = `SELECT COUNT(*) FROM big_tx`
	}
	var cnt int64
	err := db.QueryRowContext(ctx, q).Scan(&cnt)
	return cnt, err
}
