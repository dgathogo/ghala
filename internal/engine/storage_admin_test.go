package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func TestAdminSentinels_BeginWhileTransactionActive(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_begin.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The statement flows through with the transaction pointer set, so the
	// coordinator sees the open transaction and must refuse the nested begin.
	if _, err := tx.Exec(ctx, "begin"); !errors.Is(err, ErrTransactionActive) {
		t.Fatalf("begin inside open transaction = %v, want ErrTransactionActive", err)
	}
}

func TestAdminSentinels_CommitAndRollbackWithoutTransaction(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_notx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "commit"); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("commit without transaction = %v, want ErrNoTransaction", err)
	}
	if _, err := db.Exec(ctx, "rollback"); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("rollback without transaction = %v, want ErrNoTransaction", err)
	}
}

func TestAdminSentinels_UnsupportedAdminStatement(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "admin_bogus.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// The parser only emits the five known kinds; the coordinator's default
	// case is defensive. Drive it directly with a hand-built statement.
	bogus := &prql.AdminStmt{Kind: "bogus"}
	_, err = db.executeSingleStmt(context.Background(), nil, bogus, nil, nil, nil)
	if !errors.Is(err, ErrUnsupportedAdminStmt) {
		t.Fatalf("unsupported admin kind = %v, want ErrUnsupportedAdminStmt", err)
	}
}

func TestEngineDirtySource_ReportsOnlyChangedPages(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dirtysource.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, name = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Populate enough rows that the table spans many pages.
	const rows = 4000
	name := strings.Repeat("x", 200)
	for start := 0; start < rows; start += 500 {
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+500; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, name: "%s" }`, i, name)
		}
		sb.WriteString(" ]")
		if _, err := db.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("insert at %d: %v", start, err)
		}
	}

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	src := &engineDirtySource{cat: db.cat, provider: db.provider, pool: db.pool}

	// After a checkpoint only the always-written catalog pages remain.
	const catalogPages = 5
	if got := src.DirtyPages(); len(got) > catalogPages {
		t.Fatalf("dirty pages after checkpoint = %d, want at most %d", len(got), catalogPages)
	}

	// One small insert must dirty a handful of pages, not the whole table.
	if _, err := db.Exec(ctx, `insert t [ { id = 999999, name: "y" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got := src.DirtyPages()
	if len(got) == 0 {
		t.Fatal("dirty pages after one insert = 0, want the insert's pages")
	}
	if len(got) > catalogPages+8 {
		t.Fatalf("dirty pages after one insert = %d, want a handful (table spans many pages)", len(got))
	}
}

func TestRederiveOrphans(t *testing.T) {
	tests := []struct {
		name       string
		watermark  uint32
		pageCount  uint32
		referenced map[uint32]struct{}
		want       []uint32
	}{
		{
			name:      "watermark at or below the first root page yields nothing",
			watermark: firstRootPageID,
			pageCount: 20,
			want:      nil,
		},
		{
			name:      "huge watermark is bounded by the file page count",
			watermark: 1 << 31,
			pageCount: 20,
			want:      []uint32{7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19},
		},
		{
			name:       "referenced pages are excluded",
			watermark:  12,
			pageCount:  20,
			referenced: map[uint32]struct{}{8: {}, 10: {}},
			want:       []uint32{7, 9, 11},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rederiveOrphans(tt.watermark, tt.pageCount, tt.referenced)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func withoutSync(t *testing.T) {
	t.Helper()
	orig := storage.SyncFile
	storage.SyncFile = func(*os.File) error { return nil }
	t.Cleanup(func() { storage.SyncFile = orig })
}

// TestCommitFsyncsWAL pins the durability guarantee for the power-loss mode:
// committing a transaction fsyncs the WAL, so a committed transaction cannot be
// lost on power failure even though its commit mark was written. It counts
// syncs on the WAL file specifically, so a sync of the main database file does
// not satisfy it. The default mode (DurabilityProcessCrash) defers the barrier
// to the checkpoint; TestDurability_CommitBarrier covers that.
func TestCommitFsyncsWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "commit_sync.zdb")

	var walSyncs atomic.Int64
	orig := storage.SyncFile
	storage.SyncFile = func(f *os.File) error {
		if strings.HasSuffix(f.Name(), ".wal") {
			walSyncs.Add(1)
		}
		return f.Sync()
	}
	t.Cleanup(func() { storage.SyncFile = orig })

	db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer RemoveForTest(dbPath)

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	before := walSyncs.Load()
	if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if walSyncs.Load() <= before {
		t.Fatal("committing a transaction did not fsync the WAL")
	}
}

func TestEngine_DDLAutoCommit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tx_ddl.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	ctx := context.Background()

	// 1. Begin explicit transaction
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}

	// 2. Execute DDL in transaction: create type, create table. Each DDL
	//    statement implicitly commits the transaction.
	_, err = tx.Exec(ctx, "create type Coordinates { lat = float, lon = float }")
	if err != nil {
		t.Fatalf("create type in tx failed: %v", err)
	}
	_, err = tx.Exec(ctx, "create table places { id = int, pos = Coordinates }")
	if err != nil {
		t.Fatalf("create table in tx failed: %v", err)
	}

	// 3. The transaction ended at the first DDL: Rollback finds it closed.
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after in-tx DDL = %v, want ErrTxClosed", err)
	}

	// 4. The type and table survive: DDL is never rolled back.
	if _, ok := db.cat.GetTableByName("places"); !ok {
		t.Fatal("expected table 'places' to survive the DDL auto-commit")
	}
	if _, ok := db.cat.GetCompositeTypeByName("coordinates"); !ok {
		t.Fatal("expected composite type 'coordinates' to survive the DDL auto-commit")
	}
	if _, err := db.provider.GetTable("places"); err != nil {
		t.Fatalf("expected provider to serve 'places': %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// 5. The effects are durable across reopen.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, ok := db2.cat.GetTableByName("places"); !ok {
		t.Fatal("expected table 'places' to persist across reopen")
	}
	if _, ok := db2.cat.GetCompositeTypeByName("coordinates"); !ok {
		t.Fatal("expected composite type 'coordinates' to persist across reopen")
	}
}

func TestEngine_OverflowChurnReclaimsAndRollbackSafe(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "churn_reclaim.zdb")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table docs { id = int primary_key, body = text }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	bigA := strings.Repeat("a", 16000)
	bigB := strings.Repeat("b", 16000)
	for i := 1; i <= 10; i++ {
		if _, err := db.Exec(ctx, fmt.Sprintf("insert docs [ { id: %d, body: %q } ]", i, bigA)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("initial checkpoint: %v", err)
	}
	baseInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}

	// Rolled-back update of an overflow row must leave its chain intact.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `from docs | filter id == 1 | update { body = "rolled-back" }`); err != nil {
		t.Fatalf("tx update: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx rollback: %v", err)
	}
	if _, err := db.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity after rollback: %v", err)
	}

	// Churn: overwrite overflow rows repeatedly with checkpoints; freed overflow
	// pages should be recycled rather than growing the file linearly.
	for round := range 6 {
		val := bigB
		if round%2 == 1 {
			val = bigA
		}
		for i := 1; i <= 10; i++ {
			if _, err := db.Exec(
				ctx,
				fmt.Sprintf("from docs | filter id == %d | update { body = %q }", i, val),
			); err != nil {
				t.Fatalf("round %d update %d: %v", round, i, err)
			}
		}
		if err := db.forcedCheckpoint(); err != nil {
			t.Fatalf("round %d checkpoint: %v", round, err)
		}
	}
	if _, err := db.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity after churn: %v", err)
	}

	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat db after churn: %v", err)
	}
	// Allow headroom for free-page list & in-flight copy-on-write, but reject linear growth.
	if afterInfo.Size() > baseInfo.Size()*2 {
		t.Fatalf("db size grew too much across overflow churn: base=%d after=%d", baseInfo.Size(), afterInfo.Size())
	}
}
