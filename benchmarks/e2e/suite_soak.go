package main

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	zenith "github.com/dgathogo/zenithdb"
)

func runSoakSuite(ctx context.Context, cfg suiteConfig) error {
	soakDur := cfg.soakDuration
	if soakDur <= 0 {
		soakDur = 30 * time.Second
	}
	sampleEvery := cfg.soakSample
	if sampleEvery <= 0 {
		sampleEvery = 5 * time.Second
	}
	if sampleEvery > soakDur {
		sampleEvery = soakDur
	}

	fmt.Printf("=== Long-Running Soak & Chaos Suite (ZenithDB) ===\n")
	fmt.Printf("duration=%s sample=%s durability=%s\n", soakDur, sampleEvery, cfg.durability)

	dir, err := os.MkdirTemp("", "zenith-soak-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	dbPath := filepath.Join(dir, "soak.zdb")
	db, err := openEngineConfigured(ctx, "zenith", dbPath, cfg.durability, cfg.sqliteSync, 0, 0)
	if err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `
create table soak_rows {
  id = int primary_key,
  grp = int not_null,
  body = text not_null
}
create index idx_soak_grp on soak_rows { grp }
insert soak_rows [
  { id = 1, grp = 1, body = "seed-1" },
  { id = 2, grp = 2, body = "seed-2" },
  { id = 3, grp = 3, body = "seed-3" },
  { id = 4, grp = 4, body = "seed-4" }
]
checkpoint
`); err != nil {
		_ = db.Close()
		return err
	}

	const keySpace = 2000
	smallBody := strings.Repeat("soak-inline-", 6)
	largeBody := strings.Repeat("soak-overflow-segment-", 420) // ~9.2 KiB

	// Pre-seed bounded keyspace so readers & writers contend steadily without unbounded table growth.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return err
	}
	for start := 5; start <= keySpace; start += 200 {
		end := min(start+200, keySpace+1)
		var sb strings.Builder
		sb.WriteString(`insert soak_rows [ `)
		args := make([]any, 0, (end-start)*3)
		for id := start; id < end; id++ {
			if id > start {
				sb.WriteByte(',')
			}
			body := smallBody
			if id%16 == 0 {
				body = largeBody
			}
			p := len(args)
			fmt.Fprintf(&sb, `{ id = $%d, grp = $%d, body = $%d }`, p+1, p+2, p+3)
			args = append(args, id, id%32, body)
		}
		sb.WriteString(` ]`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return err
	}

	baseGoroutines := runtime.NumGoroutine()
	baseFDs := openFDCount()

	soakCtx, cancel := context.WithTimeout(ctx, soakDur)
	defer cancel()

	var (
		wg           sync.WaitGroup
		errMu        sync.Mutex
		firstErr     error
		intervalMu   sync.Mutex
		intervalDurs []time.Duration
		intervalOps  atomic.Int64
		totalOps     atomic.Int64
		backupMu     sync.Mutex
		latestBackup string
	)

	recordErr := func(src string, werr error) {
		if werr == nil || soakCtx.Err() != nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", src, werr)
		}
		errMu.Unlock()
		cancel()
	}

	recordOp := func(d time.Duration) {
		totalOps.Add(1)
		intervalOps.Add(1)
		intervalMu.Lock()
		intervalDurs = append(intervalDurs, d)
		intervalMu.Unlock()
	}

	// 3 concurrent readers (point PK, indexed range, aggregate).
	for r := range 3 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			//nolint:gosec // deterministic soak worker PRNG
			rng := rand.New(rand.NewSource(int64(1000 + worker)))
			for {
				if soakCtx.Err() != nil {
					return
				}
				t0 := time.Now()
				var qerr error
				switch worker % 3 {
				case 0:
					id := rng.Intn(keySpace) + 1
					qerr = drainQuery(soakCtx, db, "zenith", "",
						`from soak_rows | filter id == $1 | select { id, grp, body }`, id)
				case 1:
					grp := rng.Intn(32)
					qerr = drainQuery(soakCtx, db, "zenith", "",
						`from soak_rows | filter grp == $1 | select { id, grp } | take 25`, grp)
				default:
					qerr = drainQuery(soakCtx, db, "zenith", "",
						`from soak_rows | group {grp} (aggregate { n = count })`)
				}
				if qerr != nil {
					recordErr(fmt.Sprintf("reader-%d", worker), qerr)
					return
				}
				recordOp(time.Since(t0))
			}
		}(r)
	}

	// 2 mixed writers (upserts, inline/overflow updates, batched tx, savepoints/rollbacks).
	for w := range 2 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			//nolint:gosec // deterministic soak writer PRNG
			rng := rand.New(rand.NewSource(int64(2000 + worker)))
			iter := 0
			for {
				if soakCtx.Err() != nil {
					return
				}
				iter++
				t0 := time.Now()
				var werr error
				switch iter % 4 {
				case 0: // Savepoint + rollback then commit partial
					wtx, berr := db.BeginTx(soakCtx, nil)
					if berr != nil {
						werr = berr
						break
					}
					id := (rng.Intn(keySpace/2) * 2) + 1 + worker
					if id > keySpace {
						id = keySpace - worker
					}
					if _, e := wtx.ExecContext(soakCtx,
						`from soak_rows | filter id == $1 | update { body = $2 }`,
						id, fmt.Sprintf("commit-part-%d", iter)); e != nil {
						_ = wtx.Rollback()
						werr = e
						break
					}
					if _, e := wtx.ExecContext(soakCtx, `savepoint sp_soak`); e != nil {
						_ = wtx.Rollback()
						werr = e
						break
					}
					if _, e := wtx.ExecContext(soakCtx,
						`from soak_rows | filter id == $1 | update { body = $2 }`,
						id, largeBody); e != nil {
						_ = wtx.Rollback()
						werr = e
						break
					}
					if _, e := wtx.ExecContext(soakCtx, `rollback to sp_soak`); e != nil {
						_ = wtx.Rollback()
						werr = e
						break
					}
					werr = wtx.Commit()
				case 1: // Batched 10-row upsert transaction (inline + occasional overflow)
					wtx, berr := db.BeginTx(soakCtx, nil)
					if berr != nil {
						werr = berr
						break
					}
					var sb strings.Builder
					sb.WriteString(`insert soak_rows [ `)
					args := make([]any, 0, 30)
					for k := range 10 {
						if k > 0 {
							sb.WriteByte(',')
						}
						id := ((rng.Intn(keySpace/2) * 2) + 1 + worker)
						if id > keySpace {
							id = keySpace - worker
						}
						// Ensure unique IDs inside single batch by spacing.
						id = ((worker*100 + k*2 + iter*7) % keySpace) + 1
						body := smallBody
						if (iter+k)%15 == 0 {
							body = largeBody
						}
						p := len(args)
						fmt.Fprintf(&sb, `{ id = $%d, grp = $%d, body = $%d }`, p+1, p+2, p+3)
						args = append(args, id, id%32, body)
					}
					sb.WriteString(` ] on conflict id do update { grp = excluded.grp, body = excluded.body }`)
					if _, e := wtx.ExecContext(soakCtx, sb.String(), args...); e != nil {
						_ = wtx.Rollback()
						werr = e
						break
					}
					werr = wtx.Commit()
				case 2: // Explicit full rollback
					wtx, berr := db.BeginTx(soakCtx, nil)
					if berr != nil {
						werr = berr
						break
					}
					id := rng.Intn(keySpace) + 1
					_, _ = wtx.ExecContext(soakCtx,
						`from soak_rows | filter id == $1 | update { body = $2 }`, id, "will-rollback")
					werr = wtx.Rollback()
				default: // Single-row autocommit upsert toggling inline/overflow
					id := ((iter*31 + worker) % keySpace) + 1
					body := fmt.Sprintf("single-%d-%s", iter, smallBody)
					if iter%11 == 0 {
						body = largeBody
					}
					_, werr = db.ExecContext(soakCtx,
						`insert soak_rows [ { id = $1, grp = $2, body = $3 } ] on conflict id do update { body = excluded.body }`,
						id, id%32, body)
				}
				if werr != nil {
					recordErr(fmt.Sprintf("writer-%d", worker), werr)
					return
				}
				recordOp(time.Since(t0))
			}
		}(w)
	}

	// Maintenance worker running periodic checkpoint + online backup.
	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := 0
		ticker := time.NewTicker(max(sampleEvery/2, 1*time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-soakCtx.Done():
				return
			case <-ticker.C:
				seq++
				if _, cerr := db.ExecContext(soakCtx, `checkpoint`); cerr != nil {
					recordErr("checkpoint", cerr)
					return
				}
				bPath := filepath.Join(dir, fmt.Sprintf("soak_backup_%d.zdb", seq))
				if _, berr := db.ExecContext(soakCtx, `backup to $1`, bPath); berr != nil {
					recordErr("backup", berr)
					return
				}
				backupMu.Lock()
				prev := latestBackup
				latestBackup = bPath
				backupMu.Unlock()
				if prev != "" {
					_ = os.Remove(prev)
				}
			}
		}
	}()

	fmt.Printf("\n%-8s %8s %8s %8s %6s %5s %8s %8s %9s %10s\n",
		"elapsed", "heapMB", "inuseMB", "rssMB", "gorou", "fds", "zdbMB", "walMB", "ops/s", "p99.9")

	startTime := time.Now()
	sampleTicker := time.NewTicker(sampleEvery)
	defer sampleTicker.Stop()

	lastSample := startTime
	for {
		select {
		case <-soakCtx.Done():
			goto doneSampling
		case now := <-sampleTicker.C:
			dt := now.Sub(lastSample).Seconds()
			lastSample = now
			ops := intervalOps.Swap(0)
			intervalMu.Lock()
			durs := intervalDurs
			intervalDurs = nil
			intervalMu.Unlock()
			slices.Sort(durs)
			var zdbSize, walSize int64
			if fi, serr := os.Stat(dbPath); serr == nil {
				zdbSize = fi.Size()
			}
			if fi, serr := os.Stat(dbPath + ".wal"); serr == nil {
				walSize = fi.Size()
			}
			fmt.Printf("%-8s %8.1f %8.1f %8.1f %6d %5d %8.2f %8.2f %9.0f %10s\n",
				now.Sub(startTime).Round(time.Second),
				float64(heapAllocBytes())/(1024*1024),
				float64(heapInuseBytes())/(1024*1024),
				float64(currentRSSBytes())/(1024*1024),
				runtime.NumGoroutine(),
				openFDCount(),
				float64(zdbSize)/(1024*1024),
				float64(walSize)/(1024*1024),
				float64(ops)/max(dt, 1e-6),
				dur(percentilePermille(durs, 999)))
		}
	}

doneSampling:
	wg.Wait()
	if firstErr != nil {
		_ = db.Close()
		return firstErr
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("close db after soak: %w", err)
	}

	if _, err := zenith.VerifyFile(dbPath); err != nil {
		return fmt.Errorf("VerifyFile(main db) after soak: %w", err)
	}
	backupMu.Lock()
	snap := latestBackup
	backupMu.Unlock()
	if snap != "" {
		if _, err := zenith.VerifyFile(snap); err != nil {
			return fmt.Errorf("VerifyFile(backup %s) after soak: %w", snap, err)
		}
	}

	endGoroutines := runtime.NumGoroutine()
	endFDs := openFDCount()
	fmt.Printf("soak completed cleanly: total_ops=%d goroutines=%d->%d fds=%d->%d verify_db=true verify_backup=%v\n",
		totalOps.Load(), baseGoroutines, endGoroutines, baseFDs, endFDs, snap != "")

	if endGoroutines > baseGoroutines+4 {
		return fmt.Errorf("goroutine leak detected: base=%d end=%d", baseGoroutines, endGoroutines)
	}
	if baseFDs >= 0 && endFDs > baseFDs+8 {
		return fmt.Errorf("file descriptor leak detected: base=%d end=%d", baseFDs, endFDs)
	}
	return nil
}
