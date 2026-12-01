package main

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// zipfianGenerator produces Gray et al. fast Zipfian samples in [0, items-1],
// optionally scrambled with FNV-1a mixing so hot keys scatter across leaf pages.
type zipfianGenerator struct {
	rng      *rand.Rand
	items    int
	theta    float64
	alpha    float64
	zetan    float64
	eta      float64
	zeta2    float64
	scramble bool
}

func newZipfianGenerator(seed int64, items int, theta float64, scramble bool) *zipfianGenerator {
	if items < 1 {
		items = 1
	}
	z := &zipfianGenerator{
		//nolint:gosec // deterministic workload key generator
		rng:      rand.New(rand.NewSource(seed)),
		items:    items,
		theta:    theta,
		zeta2:    zetaRange(0, 2, theta),
		zetan:    zetaRange(0, items, theta),
		scramble: scramble,
	}
	z.alpha = 1.0 / (1.0 - theta)
	z.eta = (1 - math.Pow(2.0/float64(items), 1-theta)) / (1 - z.zeta2/z.zetan)
	return z
}

func zetaRange(start, n int, theta float64) float64 {
	sum := 0.0
	for i := start; i < n; i++ {
		sum += math.Pow(1.0/float64(i+1), theta)
	}
	return sum
}

func (z *zipfianGenerator) next() int {
	u := z.rng.Float64()
	uz := u * z.zetan
	var raw int
	switch {
	case uz < 1.0:
		raw = 0
	case uz < 1.0+math.Pow(0.5, z.theta):
		raw = 1
	default:
		raw = int(float64(z.items) * math.Pow(z.eta*u-z.eta+1, z.alpha))
	}
	if raw < 0 {
		raw = 0
	} else if raw >= z.items {
		raw = z.items - 1
	}
	if !z.scramble {
		return raw
	}
	var buf [8]byte
	for b := range 8 {
		buf[b] = byte(raw >> (b * 8))
	}
	h := fnv.New64a()
	_, _ = h.Write(buf[:])
	return int(h.Sum64() % uint64(z.items))
}

type ycsbMetric struct {
	workload    string
	dist        string
	engine      string
	p50         time.Duration
	p99         time.Duration
	opsPerSec   float64
	allocsPerOp uint64
}

func runYCSBSuite(ctx context.Context, cfg suiteConfig) error {
	rowCount := max(cfg.n, 2000)
	stations := generateStations(rowCount)
	fmt.Printf("=== YCSB Zipfian & Skew Suite ===\n")
	fmt.Printf("engines=%v rows=%d iters=%d warmup=%d theta=0.99\n",
		cfg.engines, rowCount, cfg.iters, cfg.warmup)

	dir, err := os.MkdirTemp("", "ghala-ycsb-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var results []ycsbMetric
	for _, eng := range cfg.engines {
		res, err := measureYCSBEngine(ctx, cfg, dir, eng, stations)
		if err != nil {
			return fmt.Errorf("ycsb (%s): %w", eng, err)
		}
		results = append(results, res...)
	}

	fmt.Printf("\n%-10s %-18s %-8s %10s %10s %10s %10s\n",
		"engine", "workload", "dist", "p50", "p99", "ops/s", "allocs/op")
	for _, r := range results {
		fmt.Printf("%-10s %-18s %-8s %10s %10s %10.0f %10d\n",
			r.engine, r.workload, r.dist, dur(r.p50), dur(r.p99), r.opsPerSec, r.allocsPerOp)
	}
	return nil
}

func measureYCSBEngine(
	ctx context.Context,
	cfg suiteConfig,
	dir, eng string,
	stations []station,
) ([]ycsbMetric, error) {
	dbPath := filepath.Join(dir, eng+"_ycsb.ghala")
	db, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	if err := applySchema(ctx, db, eng); err != nil {
		return nil, err
	}
	if err := loadAll(ctx, db, eng, stations); err != nil {
		return nil, err
	}

	// Create dedicated skewed vs uniform relational tables for join and GROUP BY comparisons.
	if err := seedSkewTables(ctx, db, eng, len(stations)); err != nil {
		return nil, err
	}

	n := len(stations)
	iters := max(cfg.iters, 100)
	var out []ycsbMetric

	runKV := func(name, dist string, zipf bool, opFn func(i, keyIdx int) error) error {
		z := newZipfianGenerator(101, n, 0.99, true)
		//nolint:gosec // uniform comparison baseline
		uRng := rand.New(rand.NewSource(101))
		keys := make([]int, iters+cfg.warmup+16)
		for k := range keys {
			if zipf {
				keys[k] = z.next()
			} else {
				keys[k] = uRng.Intn(n)
			}
		}
		start := time.Now()
		st, err := measureLoop(cfg.warmup, iters, nil, func(i int) error {
			return opFn(i, keys[i%len(keys)])
		})
		if err != nil {
			return err
		}
		elapsed := time.Since(start)
		opsSec := float64(iters+cfg.warmup) / max(elapsed.Seconds(), 1e-9)
		if st.mean > 0 {
			opsSec = float64(time.Second) / float64(st.mean)
		}
		out = append(out, ycsbMetric{
			workload:    name,
			dist:        dist,
			engine:      eng,
			p50:         st.p50,
			p99:         st.p99,
			opsPerSec:   opsSec,
			allocsPerOp: st.allocsPerOp,
		})
		return nil
	}

	readStation := func(idx int) error {
		return drainQuery(ctx, db, eng,
			`SELECT stationuuid, name, votes FROM stations WHERE stationuuid = ?`,
			`from stations | filter stationuuid == $1 | select { stationuuid, name, votes }`,
			stations[idx].UUID)
	}
	updateStation := func(idx, delta int) error {
		return execQuery(ctx, db, eng,
			`UPDATE stations SET votes = votes + ? WHERE stationuuid = ?`,
			`from stations | filter stationuuid == $2 | update { votes = votes + $1 }`,
			delta, stations[idx].UUID)
	}

	for _, dist := range []struct {
		label string
		zipf  bool
	}{
		{"zipf99", true},
		{"uniform", false},
	} {
		// Workload A: 50% read / 50% update.
		if err := runKV("ycsb_a_50r_50u", dist.label, dist.zipf, func(i, idx int) error {
			if i%2 == 0 {
				return readStation(idx)
			}
			return updateStation(idx, 1)
		}); err != nil {
			return nil, err
		}
		// Workload B: 95% read / 5% update.
		if err := runKV("ycsb_b_95r_5u", dist.label, dist.zipf, func(i, idx int) error {
			if i%20 == 0 {
				return updateStation(idx, 1)
			}
			return readStation(idx)
		}); err != nil {
			return nil, err
		}
		// Workload C: 100% read.
		if err := runKV("ycsb_c_100r", dist.label, dist.zipf, func(i, idx int) error {
			return readStation(idx)
		}); err != nil {
			return nil, err
		}
		// Workload D: Read-latest (insert 5%, read weighted toward recent rows).
		dPrefix := "d-" + dist.label
		dSeq := 0
		if err := runKV("ycsb_d_read_latest", dist.label, dist.zipf, func(i, idx int) error {
			if i%20 == 0 {
				dSeq++
				return execQuery(
					ctx,
					db,
					eng,
					`INSERT INTO bench_upsert (id, k, v) VALUES (?, ?, ?) ON CONFLICT(id) DO UPDATE SET v = excluded.v`,
					`insert bench_upsert [ { id = $1, k = $2, v = $3 } ] on conflict id do update { k = excluded.k, v = excluded.v }`,
					n+dSeq,
					dPrefix,
					i,
				)
			}
			// Bias reads toward recently inserted head items when zipf is enabled.
			targetIdx := idx
			if dist.zipf {
				targetIdx = n - 1 - (idx % min(n, 200))
			}
			return readStation(targetIdx)
		}); err != nil {
			return nil, err
		}
		// Workload F: Transactional read-modify-write.
		if err := runKV("ycsb_f_rmw_tx", dist.label, dist.zipf, func(i, idx int) error {
			tx, terr := db.BeginTx(ctx, nil)
			if terr != nil {
				return terr
			}
			uuid := stations[idx].UUID
			var votes int64
			q := `from stations | filter stationuuid == $1 | select { votes }`
			if isSQLiteDialect(eng) {
				q = `SELECT votes FROM stations WHERE stationuuid = ?`
			}
			if rerr := tx.QueryRowContext(ctx, q, uuid).Scan(&votes); rerr != nil {
				_ = tx.Rollback()
				return rerr
			}
			uq := `from stations | filter stationuuid == $2 | update { votes = $1 }`
			if isSQLiteDialect(eng) {
				uq = `UPDATE stations SET votes = ? WHERE stationuuid = ?`
			}
			if _, uerr := tx.ExecContext(ctx, uq, votes+1, uuid); uerr != nil {
				_ = tx.Rollback()
				return uerr
			}
			return tx.Commit()
		}); err != nil {
			return nil, err
		}
	}

	// Skewed vs uniform GROUP BY and JOIN comparisons.
	analIters := max(min(cfg.iters/5, 15), 5)
	for _, spec := range []struct {
		name string
		dist string
		sqlQ string
		prqQ string
	}{
		{
			name: "ycsb_group",
			dist: "zipf99",
			sqlQ: `SELECT zipf_key, COUNT(*) FROM bench_skew GROUP BY zipf_key`,
			prqQ: `from bench_skew | group {zipf_key} (aggregate { n = count })`,
		},
		{
			name: "ycsb_group",
			dist: "uniform",
			sqlQ: `SELECT unif_key, COUNT(*) FROM bench_skew GROUP BY unif_key`,
			prqQ: `from bench_skew | group {unif_key} (aggregate { n = count })`,
		},
		{
			name: "ycsb_join",
			dist: "zipf99",
			sqlQ: `SELECT b.id, d.label FROM bench_skew b JOIN bench_skew_dim d ON b.zipf_key = d.k`,
			prqQ: `from bench_skew | join bench_skew_dim (this.zipf_key == that.k) | select { id = bench_skew.id, label = bench_skew_dim.label }`,
		},
		{
			name: "ycsb_join",
			dist: "uniform",
			sqlQ: `SELECT b.id, d.label FROM bench_skew b JOIN bench_skew_dim d ON b.unif_key = d.k`,
			prqQ: `from bench_skew | join bench_skew_dim (this.unif_key == that.k) | select { id = bench_skew.id, label = bench_skew_dim.label }`,
		},
	} {
		st, err := measureLoop(min(cfg.warmup, 3), analIters, nil, func(i int) error {
			return drainQuery(ctx, db, eng, spec.sqlQ, spec.prqQ)
		})
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", spec.name, spec.dist, err)
		}
		opsSec := 0.0
		if st.mean > 0 {
			opsSec = float64(time.Second) / float64(st.mean)
		}
		out = append(out, ycsbMetric{
			workload:    spec.name,
			dist:        spec.dist,
			engine:      eng,
			p50:         st.p50,
			p99:         st.p99,
			opsPerSec:   opsSec,
			allocsPerOp: st.allocsPerOp,
		})
	}

	return out, nil
}

func seedSkewTables(ctx context.Context, db *sql.DB, eng string, n int) error {
	ddl := `
create table bench_skew_dim { k = int primary_key, label = text not_null }
create table bench_skew { id = int primary_key, zipf_key = int not_null, unif_key = int not_null }
create index idx_bench_skew_z on bench_skew { zipf_key }
create index idx_bench_skew_u on bench_skew { unif_key }
`
	if isSQLiteDialect(eng) {
		ddl = `
CREATE TABLE bench_skew_dim (k INTEGER PRIMARY KEY, label TEXT NOT NULL);
CREATE TABLE bench_skew (id INTEGER PRIMARY KEY, zipf_key INTEGER NOT NULL, unif_key INTEGER NOT NULL);
CREATE INDEX idx_bench_skew_z ON bench_skew(zipf_key);
CREATE INDEX idx_bench_skew_u ON bench_skew(unif_key);
`
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}

	dimSize := min(max(n/10, 100), 500)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for start := 0; start < dimSize; start += 200 {
		end := min(start+200, dimSize)
		var sb strings.Builder
		args := make([]any, 0, (end-start)*2)
		if isSQLiteDialect(eng) {
			sb.WriteString(`INSERT INTO bench_skew_dim (k, label) VALUES `)
			for k := start; k < end; k++ {
				if k > start {
					sb.WriteByte(',')
				}
				sb.WriteString(`(?,?)`)
				args = append(args, k, fmt.Sprintf("dim-%d", k))
			}
		} else {
			sb.WriteString(`insert bench_skew_dim [ `)
			for k := start; k < end; k++ {
				if k > start {
					sb.WriteByte(',')
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ k = $%d, label = $%d }`, p+1, p+2)
				args = append(args, k, fmt.Sprintf("dim-%d", k))
			}
			sb.WriteString(` ]`)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}

	zipfDim := newZipfianGenerator(202, dimSize, 0.99, false)
	for start := 0; start < n; start += 200 {
		end := min(start+200, n)
		var sb strings.Builder
		args := make([]any, 0, (end-start)*3)
		if isSQLiteDialect(eng) {
			sb.WriteString(`INSERT INTO bench_skew (id, zipf_key, unif_key) VALUES `)
			for id := start; id < end; id++ {
				if id > start {
					sb.WriteByte(',')
				}
				sb.WriteString(`(?,?,?)`)
				args = append(args, id+1, zipfDim.next(), id%dimSize)
			}
		} else {
			sb.WriteString(`insert bench_skew [ `)
			for id := start; id < end; id++ {
				if id > start {
					sb.WriteByte(',')
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ id = $%d, zipf_key = $%d, unif_key = $%d }`, p+1, p+2, p+3)
				args = append(args, id+1, zipfDim.next(), id%dimSize)
			}
			sb.WriteString(` ]`)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
