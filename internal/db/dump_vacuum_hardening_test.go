package db

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/vfs"
)

func TestPlanTableDumpOrder_SkipsReferencedFKAndNoIdentityTables(t *testing.T) {
	// Table b has nullable UNIQUE column c_id referenced by a.b_cid NOT NULL.
	// planTableDumpOrder must NOT defer b.c_id.
	tables := []*catalog.TableDef{
		{
			Name:      "a",
			PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "b_cid", Type: ir.TypeInt, Nullable: false},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{ColumnName: "b_cid", ReferencedTable: "b", ReferencedColumn: "c_id"},
			},
		},
		{
			Name:      "b",
			PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "c_id", Type: ir.TypeInt, Nullable: true, Unique: true},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{ColumnName: "c_id", ReferencedTable: "c", ReferencedColumn: "id"},
			},
		},
		{
			Name:      "c",
			PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "a_id", Type: ir.TypeInt, Nullable: true},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{ColumnName: "a_id", ReferencedTable: "a", ReferencedColumn: "id"},
			},
		},
	}
	ordered, deferred := planTableDumpOrder(tables)
	if deferred["b"]["c_id"] {
		t.Fatalf("planTableDumpOrder must not defer referenced FK column b.c_id: %+v", deferred)
	}
	if !deferred["c"]["a_id"] {
		t.Fatalf("planTableDumpOrder must defer nullable unreferenced FK column c.a_id: %+v", deferred)
	}
	if len(ordered) != 3 || ordered[0].Name != "c" || ordered[1].Name != "b" || ordered[2].Name != "a" {
		names := make([]string, len(ordered))
		for i, tbl := range ordered {
			names[i] = tbl.Name
		}
		t.Fatalf("planTableDumpOrder order = %v, want [c b a]", names)
	}

	// Table with no PK and no NOT NULL UNIQUE identity must never be deferred.
	noIDTables := []*catalog.TableDef{
		{
			Name: "p",
			Columns: []catalog.ColumnDef{
				{Name: "p_key", Type: ir.TypeInt, Nullable: true, Unique: true},
				{Name: "q_id", Type: ir.TypeInt, Nullable: true},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{ColumnName: "q_id", ReferencedTable: "q", ReferencedColumn: "id"},
			},
		},
		{
			Name:      "q",
			PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "p_ref", Type: ir.TypeInt, Nullable: false},
			},
			ForeignKeys: []catalog.ForeignKeyDef{
				{ColumnName: "p_ref", ReferencedTable: "p", ReferencedColumn: "p_key"},
			},
		},
	}
	_, noIDDef := planTableDumpOrder(noIDTables)
	if len(noIDDef["p"]) != 0 {
		t.Fatalf("planTableDumpOrder must not defer identity-less table p: %+v", noIDDef)
	}

	// resolveRowIdentityCols: standalone composite NOT NULL unique index fallback,
	// skipping nullable/expression unique indexes, and nil when none usable.
	withIdx := &catalog.TableDef{
		Name: "u",
		Columns: []catalog.ColumnDef{
			{Name: "a", Type: ir.TypeInt, Nullable: true},
			{Name: "b", Type: ir.TypeInt, Nullable: false},
			{Name: "c", Type: ir.TypeInt, Nullable: false},
		},
		Indexes: []catalog.IndexDef{
			{Name: "i_null", Unique: true, Keys: []catalog.IndexKeyDef{{ColumnName: "a", Segments: []string{"a"}}}},
			{
				Name:   "i_expr",
				Unique: true,
				Keys: []catalog.IndexKeyDef{
					{Expr: &ir.Literal{Value: int64(1), Type: ir.TypeInt}},
				},
			},
			{
				Name:   "i_comp",
				Unique: true,
				Keys: []catalog.IndexKeyDef{
					{ColumnName: "b", Segments: []string{"b"}},
					{ColumnName: "c", Segments: []string{"c"}},
				},
			},
		},
	}
	idCols := resolveRowIdentityCols(withIdx)
	if len(idCols) != 2 || idCols[0] != 1 || idCols[1] != 2 {
		t.Fatalf("resolveRowIdentityCols = %v, want [1 2]", idCols)
	}
	noID := &catalog.TableDef{
		Name:    "noid",
		Columns: []catalog.ColumnDef{{Name: "x", Type: ir.TypeInt, Nullable: true, Unique: true}},
	}
	if got := resolveRowIdentityCols(noID); got != nil {
		t.Fatalf("resolveRowIdentityCols(noID) = %v, want nil", got)
	}
}

func TestDump_ConcurrentWithWriters(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table items { id = int primary_key autoincrement, v = int };`); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := eng.Exec(ctx, `insert items [ { v = 1 } ]`); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	dumpCh := make(chan []byte, 1)
	wg.Go(func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = eng.Exec(ctx, `insert items [ { v = 2 } ]`)
			}
		}
	})
	for range 2 {
		wg.Go(func() {
			for i := range 10 {
				var buf bytes.Buffer
				if err := eng.Dump(ctx, &buf); err != nil {
					t.Errorf("Dump: %v", err)
					return
				}
				if i == 0 {
					select {
					case dumpCh <- bytes.Clone(buf.Bytes()):
					default:
					}
				}
				buf.Reset()
				if err := eng.DumpSchema(ctx, &buf); err != nil {
					t.Errorf("DumpSchema: %v", err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		// Wait briefly for concurrent overlap, then stop writer once dumpers have run.
		time.Sleep(10 * time.Millisecond)
		close(stop)
		<-writerDone
	})
	wg.Wait()
	select {
	case snap := <-dumpCh:
		dst := openInternalTestEngine(t, Options{})
		if err := dst.Restore(ctx, bytes.NewReader(snap)); err != nil {
			t.Fatalf("Restore of concurrent Dump failed: %v", err)
		}
		rows, err := dst.Query(ctx, `from items | aggregate { n = count id }`)
		if err != nil {
			t.Fatalf("query restored items: %v", err)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			t.Fatalf("expected aggregate row, err=%v", rows.Err())
		}
		var cnt int64
		if err := rows.Scan(&cnt); err != nil {
			t.Fatalf("scan restored item count: %v", err)
		}
		if cnt < 5 {
			t.Fatalf("restored item count = %d, want >= 5", cnt)
		}
	default:
		t.Fatal("expected at least one captured Dump snapshot")
	}
}

func TestVacuum_PlanCacheResetSymlinkGuardAndEnterDrain(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{PlanCacheSize: 16, BusyTimeout: 50 * time.Millisecond})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key, v = int };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `insert t [ { id = 1, v = 1 } ];`); err != nil {
		t.Fatal(err)
	}
	if r, err := eng.Query(ctx, `from t | filter id == 1`); err != nil {
		t.Fatal(err)
	} else {
		_ = r.Close()
	}
	if eng.Stats().PlanCacheEntries == 0 {
		t.Fatal("expected cached entry before Vacuum")
	}
	if err := eng.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if got := eng.Stats().PlanCacheEntries; got != 0 {
		t.Fatalf("PlanCacheEntries after Vacuum = %d, want 0", got)
	}

	// Deterministic writer-drain wakeup via writersZeroCh.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vacErrCh := make(chan error, 1)
	go func() {
		vacErrCh <- eng.Vacuum(ctx)
	}()
	// Poll until Vacuum sets vacActive while blocked on active wtx.
	deadline := time.Now().Add(2 * time.Second)
	for {
		eng.writeMu.Lock()
		active := eng.vacActive
		eng.writeMu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			_ = wtx.Rollback()
			t.Fatal("timed out waiting for Vacuum to enter vacActive")
		}
		time.Sleep(time.Millisecond)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	err = eng.enterWrite(shortCtx, shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrLocked) {
		_ = wtx.Rollback()
		t.Fatalf("enterWrite while Vacuum draining = %v, want DeadlineExceeded or ErrLocked", err)
	}
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-vacErrCh; err != nil {
		t.Fatalf("Vacuum after writer rollback: %v", err)
	}

	// End-to-end symlink guard on *vfs.OSFS refuses symlinked vacuum sidecar files
	// (including .vacuum-build, .vacuum-build-wal, .vacuum-tmp, and dangling links).
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "osfs.db")
	osEng, err := Open(ctx, dbPath, Options{FS: vfs.NewOSFS()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osEng.Close() }()
	target := filepath.Join(dir, "victim.db")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		path   string
		target string
	}{
		{name: "build", path: dbPath + ".vacuum-build", target: target},
		{name: "build_wal", path: dbPath + ".vacuum-build-wal", target: target},
		{name: "tmp", path: dbPath + ".vacuum-tmp", target: target},
		{name: "dangling_tmp", path: dbPath + ".vacuum-tmp", target: filepath.Join(dir, "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Symlink(tc.target, tc.path); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Remove(tc.path) }()
			if err := osEng.Vacuum(ctx); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Vacuum with %s symlink err = %v, want ErrInvalidArgument", tc.name, err)
			}
		})
	}
}
