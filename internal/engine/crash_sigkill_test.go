package engine

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	crashCyclesEnv        = "ZENITH_SIGKILL_CYCLES"
	crashCommitLinePrefix = "ZENITH_COMMIT "
)

var (
	crashWorkerFlag     = flag.Bool("zenith.crash-worker", false, "internal subprocess crash worker")
	crashDBFlag         = flag.String("zenith.crash-db", "", "internal subprocess db path")
	crashDurabilityFlag = flag.String("zenith.crash-durability", "process_crash", "internal subprocess durability mode")
	crashStartSeqFlag   = flag.Int64("zenith.crash-start-seq", 1, "internal subprocess start sequence")
)

func TestEngine_SIGKILLCrashLoop(t *testing.T) {
	if *crashWorkerFlag {
		runCrashWorker(t)
		return
	}

	cycles := 4
	if testing.Short() {
		cycles = 2
	}
	if raw := os.Getenv(crashCyclesEnv); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			t.Fatalf("invalid %s=%q", crashCyclesEnv, raw)
		}
		cycles = n
	}

	modes := []struct {
		name string
		mode Durability
	}{
		{name: "power_loss", mode: DurabilityPowerLoss},
		{name: "process_crash", mode: DurabilityProcessCrash},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			runSIGKILLCyclesForMode(t, m.name, m.mode, cycles)
		})
	}
}

func runSIGKILLCyclesForMode(t *testing.T, modeName string, mode Durability, cycles int) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash.zdb")
	testBinary := os.Args[0]
	rng := rand.New(rand.NewPCG(uint64(len(modeName)+1), 0x9e3779b97f4a7c15))

	nextStartSeq := int64(1)
	maxVerifiedSeq := int64(0)

	for cycle := range cycles {
		killAfterCommits := 1 + rng.IntN(3)
		delay := time.Duration(rng.IntN(1500)) * time.Microsecond

		cmd := exec.Command(
			testBinary,
			"-test.run=^TestEngine_SIGKILLCrashLoop$",
			"-zenith.crash-worker",
			"-zenith.crash-db="+dbPath,
			"-zenith.crash-durability="+modeName,
			fmt.Sprintf("-zenith.crash-start-seq=%d", nextStartSeq),
		)

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("cycle %d StdoutPipe: %v", cycle, err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatalf("cycle %d StderrPipe: %v", cycle, err)
		}

		if err := cmd.Start(); err != nil {
			t.Fatalf("cycle %d Start: %v", cycle, err)
		}

		ackedCh := make(chan int64, 32)
		var outBuf strings.Builder
		readDone := make(chan error, 1)
		go func() {
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				line := scanner.Text()
				if seqStr, ok := strings.CutPrefix(line, crashCommitLinePrefix); ok {
					if seq, perr := strconv.ParseInt(strings.TrimSpace(seqStr), 10, 64); perr == nil {
						ackedCh <- seq
					}
				} else {
					outBuf.WriteString(line)
					outBuf.WriteByte('\n')
				}
			}
			readDone <- scanner.Err()
		}()
		stderrCh := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(stderr)
			stderrCh <- string(b)
		}()

		cycleAcked := int64(0)
		commitCount := 0
		timeout := time.After(20 * time.Second)
		for commitCount < killAfterCommits {
			select {
			case seq := <-ackedCh:
				commitCount++
				if seq > cycleAcked {
					cycleAcked = seq
				}
			case err := <-readDone:
				stderrOut := <-stderrCh
				_ = cmd.Wait()
				t.Fatalf(
					"cycle %d worker exited prematurely (err=%v): stdout:\n%sstderr:\n%s",
					cycle,
					err,
					outBuf.String(),
					stderrOut,
				)
			case <-timeout:
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("cycle %d timed out waiting for %d commits (got %d)", cycle, killAfterCommits, commitCount)
			}
		}

		if delay > 0 {
			time.Sleep(delay)
		}
		if err := cmd.Process.Kill(); err != nil {
			_ = cmd.Wait()
			t.Fatalf("cycle %d SIGKILL failed: %v", cycle, err)
		}
		_ = cmd.Wait()

		// Drain any extra commit lines flushed before SIGKILL landed.
	drain:
		for {
			select {
			case seq := <-ackedCh:
				if seq > cycleAcked {
					cycleAcked = seq
				}
			default:
				break drain
			}
		}
		if cycleAcked > maxVerifiedSeq {
			maxVerifiedSeq = cycleAcked
		}

		if err := VerifyWALReplayIdempotency(dbPath); err != nil {
			t.Fatalf("cycle %d (mode=%s) WAL replay idempotency failed: %v", cycle, modeName, err)
		}

		db, err := GetOrCreateWithOptions(dbPath, Options{Durability: mode})
		if err != nil {
			t.Fatalf("cycle %d reopen after SIGKILL: %v", cycle, err)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			_ = db.Close()
			t.Fatalf("cycle %d VerifyIntegrity failed: %v", cycle, err)
		}

		actualMaxSeq := verifyCommittedLogSequences(t, db, maxVerifiedSeq)
		if err := db.Close(); err != nil {
			t.Fatalf("cycle %d close: %v", cycle, err)
		}

		maxVerifiedSeq = max(maxVerifiedSeq, actualMaxSeq)
		nextStartSeq = maxVerifiedSeq + 1
	}
}

func verifyCommittedLogSequences(t *testing.T, db *Database, minExpectedMax int64) int64 {
	t.Helper()
	ctx := context.Background()
	plan, err := db.Query(ctx, `from commit_log | sort { seq } | select { seq }`)
	if err != nil {
		t.Fatalf("query commit_log: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var seen []int64
	for {
		row, rerr := plan.Next(ctx)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("iterate commit_log: %v", rerr)
		}
		seq, ok := row.Values[0].(int64)
		if !ok {
			t.Fatalf("commit_log seq type = %T, want int64", row.Values[0])
		}
		seen = append(seen, seq)
	}

	seenSet := make(map[int64]struct{}, len(seen))
	var maxSeq int64
	for _, s := range seen {
		seenSet[s] = struct{}{}
		if s > maxSeq {
			maxSeq = s
		}
	}
	for expected := int64(1); expected <= minExpectedMax; expected++ {
		if _, ok := seenSet[expected]; !ok {
			t.Fatalf("committed seq %d missing after SIGKILL (max seen=%d)", expected, maxSeq)
		}
	}
	// Verify every committed seq > minExpectedMax is strictly contiguous (no skipped sequences).
	for expected := int64(1); expected <= maxSeq; expected++ {
		if _, ok := seenSet[expected]; !ok {
			t.Fatalf("gap in commit_log at seq %d (max seen=%d)", expected, maxSeq)
		}
	}
	return maxSeq
}

func runCrashWorker(t *testing.T) {
	t.Helper()
	dbPath := *crashDBFlag
	modeName := *crashDurabilityFlag
	startSeq := max(*crashStartSeqFlag, 1)

	mode := DurabilityProcessCrash
	if modeName == "power_loss" {
		mode = DurabilityPowerLoss
	}

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: mode})
	if err != nil {
		t.Fatalf("worker open %s: %v", dbPath, err)
	}
	ctx := context.Background()

	if _, err := db.provider.GetPhysical("commit_log"); err != nil {
		ddl := `
create table commit_log { seq = int primary_key, tag = text }
create table parents { id = int primary_key, code = text }
create table children {
  id = int primary_key,
  parent_id = int references parents (id) on delete cascade,
  code = text,
  tag = text
}
create table docs { id = int primary_key, body = text }
create unique index idx_parents_code on parents { code }
create index idx_children_comp on children { code, tag }
create text index idx_docs_fts on docs { body }
`
		if _, derr := db.Exec(ctx, ddl); derr != nil {
			t.Fatalf("worker DDL: %v", derr)
		}
	}

	largeA := strings.Repeat("overflow-alpha-0123456789-", 480)
	largeB := strings.Repeat("overflow-bravo-0123456789-", 540)
	backupDir := filepath.Dir(dbPath)

	for seq := startSeq; ; seq++ {
		tx, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("worker BeginTx %d: %v", seq, err)
		}

		parentID := seq
		code := fmt.Sprintf("C-%d", seq)
		if seq%5 == 0 {
			code = fmt.Sprintf("Z-%d", seq)
		}
		if _, err := tx.Exec(ctx, `insert parents [ { id = $1, code = $2 } ]`, parentID, code); err != nil {
			t.Fatalf("insert parent %d: %v", seq, err)
		}

		var childCode any = code
		var childTag any = fmt.Sprintf("tag-%d", seq%4)
		if seq%3 == 0 {
			childCode = ""
			childTag = nil
		}
		if _, err := tx.Exec(ctx, `
insert children [
  { id = $1, parent_id = $2, code = $3, tag = $4 },
  { id = $5, parent_id = $2, code = null, tag = "sub" }
]
`, seq*2, parentID, childCode, childTag, seq*2+1); err != nil {
			t.Fatalf("insert children %d: %v", seq, err)
		}

		// Savepoint + rollback-to exercises staged workspace savepoint undo alongside committed writes.
		if _, err := tx.Exec(ctx, `savepoint sp_roll`); err != nil {
			t.Fatalf("savepoint %d: %v", seq, err)
		}
		if _, err := tx.Exec(ctx, `insert children [ { id = $1, parent_id = $2, code = "ABORT", tag = "tmp" } ]`,
			900000000+seq, parentID); err != nil {
			t.Fatalf("insert savepoint row %d: %v", seq, err)
		}
		if _, err := tx.Exec(ctx, `rollback to sp_roll`); err != nil {
			t.Fatalf("rollback to savepoint %d: %v", seq, err)
		}

		if seq%2 == 0 {
			if _, err := tx.Exec(ctx, `insert docs [ { id = $1, body = $2 } ]`, seq, largeA); err != nil {
				t.Fatalf("insert overflow doc %d: %v", seq, err)
			}
		} else {
			if _, err := tx.Exec(ctx, `insert docs [ { id = $1, body = "jazz acoustic radio" } ]`, seq); err != nil {
				t.Fatalf("insert inline doc %d: %v", seq, err)
			}
		}
		if seq > 2 && seq%4 == 0 {
			prevID := seq - 2
			if _, err := tx.Exec(
				ctx,
				`from docs | filter id == $1 | update { body = $2 }`,
				prevID,
				largeB,
			); err != nil {
				t.Fatalf("grow overflow doc %d: %v", prevID, err)
			}
		}
		if seq > 3 && seq%6 == 0 {
			delParent := seq - 3
			if _, err := tx.Exec(ctx, `from parents | filter id == $1 | delete`, delParent); err != nil {
				t.Fatalf("cascade delete parent %d: %v", delParent, err)
			}
		}

		if _, err := tx.Exec(ctx, `insert commit_log [ { seq = $1, tag = $2 } ]`, seq, modeName); err != nil {
			t.Fatalf("insert commit_log %d: %v", seq, err)
		}

		if err := tx.Commit(); err != nil {
			t.Fatalf("commit %d: %v", seq, err)
		}

		_, _ = fmt.Fprintf(os.Stdout, "%s%d\n", crashCommitLinePrefix, seq)

		if seq%4 == 0 {
			_ = db.forcedCheckpoint()
		}
		if seq%7 == 0 {
			_ = db.backupTo(filepath.Join(backupDir, fmt.Sprintf("snap-%d.zdb", seq)))
		}
	}
}
