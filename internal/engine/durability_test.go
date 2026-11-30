package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// countWALSyncs substitutes both storage sync barriers with counters that
// report whether the WAL file was flushed, leaving the real syncs in place for
// the main database file.
func countWALSyncs(t *testing.T) (full, data *atomic.Int64) {
	t.Helper()
	full, data = &atomic.Int64{}, &atomic.Int64{}
	origFull, origData := storage.SyncFile, storage.SyncFileData
	storage.SyncFile = func(f *os.File) error {
		if strings.HasSuffix(f.Name(), ".wal") {
			full.Add(1)
		}
		return f.Sync()
	}
	storage.SyncFileData = func(f *os.File) error {
		if strings.HasSuffix(f.Name(), ".wal") {
			data.Add(1)
		}
		return f.Sync()
	}
	t.Cleanup(func() {
		storage.SyncFile = origFull
		storage.SyncFileData = origData
	})
	return full, data
}

// TestDurability_String pins the mode names, which match the DSN values.
func TestDurability_String(t *testing.T) {
	tests := []struct {
		d    Durability
		want string
	}{
		{DurabilityProcessCrash, "process-crash"},
		{DurabilityOSCrash, "os-crash"},
		{DurabilityPowerLoss, "power-loss"},
		{Durability(99), "process-crash"},
	}
	for _, tt := range tests {
		if got := tt.d.String(); got != tt.want {
			t.Errorf("Durability(%d).String() = %q, want %q", tt.d, got, tt.want)
		}
	}
}

// TestDurability_CommitBarrier pins which barrier a commit applies for each
// mode: none (deferred), the data barrier, or the full barrier.
func TestDurability_CommitBarrier(t *testing.T) {
	tests := []struct {
		name       string
		durability Durability
		wantFull   bool
		wantData   bool
	}{
		{name: "default defers the barrier", durability: DurabilityProcessCrash, wantFull: false, wantData: false},
		{name: "os-crash applies the data barrier", durability: DurabilityOSCrash, wantFull: false, wantData: true},
		{name: "power-loss applies the full barrier", durability: DurabilityPowerLoss, wantFull: true, wantData: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "durability.zdb")
			full, data := countWALSyncs(t)

			db, err := GetOrCreateWithOptions(dbPath, Options{Durability: tt.durability})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer RemoveForTest(dbPath)

			ctx := context.Background()
			if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
				t.Fatalf("create table: %v", err)
			}

			fullBefore, dataBefore := full.Load(), data.Load()
			if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); err != nil {
				t.Fatalf("insert: %v", err)
			}

			if got := full.Load() > fullBefore; got != tt.wantFull {
				t.Errorf("full WAL barrier applied = %v, want %v", got, tt.wantFull)
			}
			if got := data.Load() > dataBefore; got != tt.wantData {
				t.Errorf("data WAL barrier applied = %v, want %v", got, tt.wantData)
			}
		})
	}
}

// TestDurability_DeferredCheckpointSyncsWAL pins the deferred contract: a
// commit does not flush the WAL, but a checkpoint does, so the write-ahead
// invariant holds before any page reaches the base file.
func TestDurability_DeferredCheckpointSyncsWAL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "deferred.zdb")
	full, _ := countWALSyncs(t)

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	before := full.Load()
	if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if full.Load() != before {
		t.Fatal("deferred commit flushed the WAL")
	}

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forced checkpoint: %v", err)
	}
	if full.Load() <= before {
		t.Fatal("checkpoint did not flush the WAL")
	}
}

// TestDurability_DeferredSurvivesReopen verifies a deferred commit is durable
// once a checkpoint has run: the row is present after a clean reopen.
func TestDurability_DeferredSurvivesReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "deferred_reopen.zdb")

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int, v = text }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: "kept" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forced checkpoint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityProcessCrash})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer RemoveForTest(dbPath)

	plan, err := reopened.Query(ctx, `from t | filter id == 1 | select { v }`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next after reopen: %v", err)
	}
	if v := tup.Values[0].(string); v != "kept" {
		t.Errorf("v = %q, want %q", v, "kept")
	}
}

func TestDurability_DDLBaseSync(t *testing.T) {
	for _, tc := range []struct {
		name       string
		durability Durability
		wantSyncs  bool
	}{
		{name: "process-crash skips ddl base sync", durability: DurabilityProcessCrash, wantSyncs: false},
		{name: "power-loss syncs wal and ddl base", durability: DurabilityPowerLoss, wantSyncs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "ddl_sync.zdb")
			var syncs atomic.Int64
			origSync := storage.SyncFile
			storage.SyncFile = func(f *os.File) error {
				syncs.Add(1)
				return origSync(f)
			}
			t.Cleanup(func() { storage.SyncFile = origSync })

			db, err := GetOrCreateWithOptions(dbPath, Options{Durability: tc.durability})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer RemoveForTest(dbPath)

			ctx := context.Background()
			before := syncs.Load()
			if _, err := db.Exec(ctx, "create table t { id = int primary_key }"); err != nil {
				t.Fatalf("create table: %v", err)
			}
			if _, err := db.Exec(ctx, "alter table t add col = int"); err != nil {
				t.Fatalf("alter table: %v", err)
			}
			gotSyncs := syncs.Load() > before
			if gotSyncs != tc.wantSyncs {
				t.Fatalf("ddl syncs occurred = %v (count=%d), want %v", gotSyncs, syncs.Load()-before, tc.wantSyncs)
			}
		})
	}
}
