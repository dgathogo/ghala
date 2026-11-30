package main

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	zenith "github.com/dgathogo/zenithdb"
)

type churnReport struct {
	engine         string
	ops            int
	liveRows       int
	logicalBytes   int64
	initialDiskB   int64
	finalDiskB     int64
	spaceAmp       float64
	walFrames      int64
	walBytesPerOp  float64
	preScanP50     time.Duration
	postScanP50    time.Duration
	scanRatio      float64
	preRangeP50    time.Duration
	postRangeP50   time.Duration
	rangeRatio     float64
	postSortP50    time.Duration
	postJoinP50    time.Duration
	postIdxDur     time.Duration
	peakHeapMB     float64
	rssMB          float64
	integrityClean bool
}

func runChurnSuite(ctx context.Context, cfg suiteConfig) error {
	ops := max(cfg.churnOps, 1000)
	initRows := max(min(cfg.n, 3000), 1000)
	fmt.Printf("=== Steady-State Churn & Space/Write Amplification Suite ===\n")
	fmt.Printf("engines=%v init_rows=%d churn_ops=%d\n", cfg.engines, initRows, ops)

	dir, err := os.MkdirTemp("", "zenith-churn-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var reps []churnReport
	for _, eng := range cfg.engines {
		rep, err := runChurnEngine(ctx, cfg, dir, eng, initRows, ops)
		if err != nil {
			return fmt.Errorf("churn (%s): %w", eng, err)
		}
		reps = append(reps, rep)
	}

	fmt.Printf(
		"\n%-8s %8s %9s %9s %8s %10s %10s %7s %10s %10s %10s %7s %7s %s\n",
		"engine",
		"live",
		"logicMB",
		"diskMB",
		"spaceX",
		"walB/op",
		"preScan",
		"scanX",
		"preRng",
		"postSort",
		"postJoin",
		"heapMB",
		"rssMB",
		"verify",
	)
	for _, r := range reps {
		verifyStr := "-"
		if r.engine == "zenith" {
			verifyStr = strconv.FormatBool(r.integrityClean)
		}
		fmt.Printf("%-8s %8d %9.2f %9.2f %8.2f %10.0f %10s %7.2fx %10s %10s %10s %7.1f %7.1f %s\n",
			r.engine, r.liveRows,
			float64(r.logicalBytes)/(1024*1024),
			float64(r.finalDiskB)/(1024*1024),
			r.spaceAmp,
			r.walBytesPerOp,
			dur(r.preScanP50),
			r.scanRatio,
			dur(r.preRangeP50),
			dur(r.postSortP50),
			dur(r.postJoinP50),
			r.peakHeapMB,
			r.rssMB,
			verifyStr)
	}
	return nil
}

func runChurnEngine(
	ctx context.Context,
	cfg suiteConfig,
	dir, eng string,
	initRows, ops int,
) (churnReport, error) {
	dbPath := filepath.Join(dir, eng+"_churn.zdb")
	db, err := openEngineConfigured(ctx, eng, dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return churnReport{}, err
	}

	ddl := `
create table churn_items {
  id = int primary_key,
  bucket = int not_null,
  tag = text not_null,
  body = text not_null
}
create index idx_churn_bucket on churn_items { bucket }
create table churn_dim { bucket = int primary_key, label = text not_null }
`
	if isSQLiteDialect(eng) {
		ddl = `
CREATE TABLE churn_items (
  id INTEGER PRIMARY KEY,
  bucket INTEGER NOT NULL,
  tag TEXT NOT NULL,
  body TEXT NOT NULL
);
CREATE INDEX idx_churn_bucket ON churn_items(bucket);
CREATE TABLE churn_dim (bucket INTEGER PRIMARY KEY, label TEXT NOT NULL);
`
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		_ = db.Close()
		return churnReport{}, err
	}

	const bucketMod = 64
	smallBody := strings.Repeat("inline-row-payload-", 4)     // ~76 B
	largeBody := strings.Repeat("overflow-row-payload-", 480) // ~10 KiB

	// Seed dimension table + initial churn_items.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	for b := range bucketMod {
		q := `insert churn_dim [ { bucket = $1, label = $2 } ]`
		if isSQLiteDialect(eng) {
			q = `INSERT INTO churn_dim (bucket, label) VALUES (?, ?)`
		}
		if _, err := tx.ExecContext(ctx, q, b, fmt.Sprintf("bucket-%02d", b)); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return churnReport{}, err
		}
	}
	live := make(map[int]int, initRows*2) // id -> payload byte len
	liveOrder := make([]int, 0, initRows*2)
	nextID := 1
	for start := 0; start < initRows; start += 100 {
		end := min(start+100, initRows)
		var sb strings.Builder
		args := make([]any, 0, (end-start)*4)
		if isSQLiteDialect(eng) {
			sb.WriteString(`INSERT INTO churn_items (id, bucket, tag, body) VALUES `)
			for j := start; j < end; j++ {
				if j > start {
					sb.WriteByte(',')
				}
				body := smallBody
				if j%12 == 0 {
					body = largeBody
				}
				sb.WriteString(`(?,?,?,?)`)
				args = append(args, nextID, nextID%bucketMod, fmt.Sprintf("tag-%03d", nextID%256), body)
				live[nextID] = len(body)
				liveOrder = append(liveOrder, nextID)
				nextID++
			}
		} else {
			sb.WriteString(`insert churn_items [ `)
			for j := start; j < end; j++ {
				if j > start {
					sb.WriteByte(',')
				}
				body := smallBody
				if j%12 == 0 {
					body = largeBody
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ id = $%d, bucket = $%d, tag = $%d, body = $%d }`, p+1, p+2, p+3, p+4)
				args = append(args, nextID, nextID%bucketMod, fmt.Sprintf("tag-%03d", nextID%256), body)
				live[nextID] = len(body)
				liveOrder = append(liveOrder, nextID)
				nextID++
			}
			sb.WriteString(` ]`)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return churnReport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	if isSQLiteDialect(eng) {
		_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	} else {
		_, _ = db.ExecContext(ctx, `checkpoint`)
	}

	initDisk := dbFileBytes(dbPath)
	preScan, err := measureChurnScan(ctx, db, eng)
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	preRange, err := measureChurnRange(ctx, db, eng, bucketMod)
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}

	var beforeFrames int64
	if eng == "zenith" {
		m, merr := readZenithTelemetry(ctx, db)
		if merr != nil {
			_ = db.Close()
			return churnReport{}, merr
		}
		beforeFrames = m["wal_frames_written_total"]
	}

	// Execute mixed insert/delete/inline-update/overflow-grow-shrink churn loop.
	//nolint:gosec // deterministic churn PRNG
	rng := rand.New(rand.NewSource(777))
	cpEvery := max(ops/10, 250)
	for op := range ops {
		r := rng.Intn(100)
		switch {
		case r < 30 || len(liveOrder) < initRows/2:
			body := smallBody
			if rng.Intn(10) == 0 {
				body = largeBody
			}
			if err := execQuery(ctx, db, eng,
				`INSERT INTO churn_items (id, bucket, tag, body) VALUES (?, ?, ?, ?)`,
				`insert churn_items [ { id = $1, bucket = $2, tag = $3, body = $4 } ]`,
				nextID, nextID%bucketMod, fmt.Sprintf("tag-%03d", nextID%256), body); err != nil {
				_ = db.Close()
				return churnReport{}, err
			}
			live[nextID] = len(body)
			liveOrder = append(liveOrder, nextID)
			nextID++
		case r < 60:
			idx := rng.Intn(len(liveOrder))
			id := liveOrder[idx]
			liveOrder[idx] = liveOrder[len(liveOrder)-1]
			liveOrder = liveOrder[:len(liveOrder)-1]
			if err := execQuery(ctx, db, eng,
				`DELETE FROM churn_items WHERE id = ?`,
				`from churn_items | filter id == $1 | delete`,
				id); err != nil {
				_ = db.Close()
				return churnReport{}, err
			}
			delete(live, id)
		case r < 80:
			id := liveOrder[rng.Intn(len(liveOrder))]
			body := fmt.Sprintf("updated-%d-%s", op, smallBody)
			if err := execQuery(ctx, db, eng,
				`UPDATE churn_items SET body = ? WHERE id = ?`,
				`from churn_items | filter id == $2 | update { body = $1 }`,
				body, id); err != nil {
				_ = db.Close()
				return churnReport{}, err
			}
			live[id] = len(body)
		default:
			id := liveOrder[rng.Intn(len(liveOrder))]
			body := smallBody
			if live[id] < 1024 {
				body = largeBody
			}
			if err := execQuery(ctx, db, eng,
				`UPDATE churn_items SET body = ? WHERE id = ?`,
				`from churn_items | filter id == $2 | update { body = $1 }`,
				body, id); err != nil {
				_ = db.Close()
				return churnReport{}, err
			}
			live[id] = len(body)
		}

		if (op+1)%cpEvery == 0 {
			if isSQLiteDialect(eng) {
				_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
			} else {
				_, _ = db.ExecContext(ctx, `checkpoint`)
			}
		}
	}

	if isSQLiteDialect(eng) {
		_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	} else {
		_, _ = db.ExecContext(ctx, `checkpoint`)
	}

	var walFrames int64
	if eng == "zenith" {
		m, merr := readZenithTelemetry(ctx, db)
		if merr != nil {
			_ = db.Close()
			return churnReport{}, merr
		}
		walFrames = m["wal_frames_written_total"] - beforeFrames
	}

	var logicalBytes int64
	for _, bLen := range live {
		logicalBytes += int64(bLen) + 16
	}
	finalDisk := dbFileBytes(dbPath)
	spaceAmp := float64(finalDisk) / float64(max(logicalBytes, 1))

	var peakHeap uint64
	trackHeap := func() {
		if h := heapInuseBytes(); h > peakHeap {
			peakHeap = h
		}
	}

	postScan, err := measureChurnScan(ctx, db, eng)
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	trackHeap()
	postRange, err := measureChurnRange(ctx, db, eng, bucketMod)
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	trackHeap()

	sortSt, err := measureLoop(1, 5, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT id, bucket FROM churn_items ORDER BY body`,
			`from churn_items | sort { body } | select { id, bucket }`)
	})
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	trackHeap()

	joinSt, err := measureLoop(1, 5, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT c.id, d.label FROM churn_items c JOIN churn_dim d ON c.bucket = d.bucket`,
			`from churn_items | join churn_dim (==bucket) | select { id = churn_items.id, label = churn_dim.label }`)
	})
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	trackHeap()

	idxStart := time.Now()
	if isSQLiteDialect(eng) {
		_, err = db.ExecContext(ctx, `CREATE INDEX idx_churn_tag ON churn_items(tag)`)
	} else {
		_, err = db.ExecContext(ctx, `create index idx_churn_tag on churn_items { tag }`)
	}
	if err != nil {
		_ = db.Close()
		return churnReport{}, err
	}
	postIdxDur := time.Since(idxStart)
	trackHeap()

	if err := db.Close(); err != nil {
		return churnReport{}, err
	}

	verified := false
	if eng == "zenith" {
		if _, verr := zenith.VerifyFile(dbPath); verr != nil {
			return churnReport{}, fmt.Errorf("post-churn VerifyFile failed: %w", verr)
		}
		verified = true
	}

	scanRatio := 0.0
	if preScan.p50 > 0 {
		scanRatio = float64(postScan.p50) / float64(preScan.p50)
	}
	rangeRatio := 0.0
	if preRange.p50 > 0 {
		rangeRatio = float64(postRange.p50) / float64(preRange.p50)
	}

	return churnReport{
		engine:         eng,
		ops:            ops,
		liveRows:       len(live),
		logicalBytes:   logicalBytes,
		initialDiskB:   initDisk,
		finalDiskB:     finalDisk,
		spaceAmp:       spaceAmp,
		walFrames:      walFrames,
		walBytesPerOp:  float64(walFrames*8192) / float64(max(ops, 1)),
		preScanP50:     preScan.p50,
		postScanP50:    postScan.p50,
		scanRatio:      scanRatio,
		preRangeP50:    preRange.p50,
		postRangeP50:   postRange.p50,
		rangeRatio:     rangeRatio,
		postSortP50:    sortSt.p50,
		postJoinP50:    joinSt.p50,
		postIdxDur:     postIdxDur,
		peakHeapMB:     float64(peakHeap) / (1024 * 1024),
		rssMB:          float64(currentRSSBytes()) / (1024 * 1024),
		integrityClean: verified,
	}, nil
}

func measureChurnScan(ctx context.Context, db *sql.DB, eng string) (stats, error) {
	return measureLoop(2, 8, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT id, bucket FROM churn_items`,
			`from churn_items | select { id, bucket }`)
	})
}

func measureChurnRange(ctx context.Context, db *sql.DB, eng string, bucketMod int) (stats, error) {
	return measureLoop(5, 30, nil, func(i int) error {
		return drainQuery(ctx, db, eng,
			`SELECT id FROM churn_items WHERE bucket = ? LIMIT 30`,
			`from churn_items | filter bucket == $1 | select { id } | take 30`,
			i%bucketMod)
	})
}
