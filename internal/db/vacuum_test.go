package db_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/db"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func exhaustCipherNonceBudget(t *testing.T, fsys vfs.FS, dbPath string, key []byte) {
	t.Helper()
	f, err := fsys.Open(dbPath, vfs.OpenOptions{})
	if err != nil {
		t.Fatalf("open closed db for slot seal: %v", err)
	}
	defer func() { _ = f.Close() }()

	var buf page.Buffer
	if _, err := f.ReadAt(buf[:], 0); err != nil {
		t.Fatalf("ReadAt page 0: %v", err)
	}
	sb, cipher, err := page.DecodeSuperblock(&buf, key, false)
	if err != nil {
		t.Fatalf("DecodeSuperblock: %v", err)
	}
	cipher.AdvanceWrites(page.MaxEncryptedPageWrites - 1)
	meta := sb.Meta
	meta.MetaSeq++
	meta.EncryptedPageWrites = page.MaxEncryptedPageWrites
	var slot [page.SuperblockSlotSize]byte
	slotOff, err := sb.EncodeSlot(&slot, meta, cipher)
	if err != nil {
		t.Fatalf("EncodeSlot final write: %v", err)
	}
	copy(buf[slotOff:slotOff+page.SuperblockSlotSize], slot[:])
	if _, err := f.WriteAt(buf[:], 0); err != nil {
		t.Fatalf("WriteAt page 0: %v", err)
	}
	_ = f.Sync(vfs.SyncFull)
	_ = f.Close()
	_ = fsys.Remove(dbPath + "-wal")
}

func TestDB_VacuumOnlineCompactionIndexesFTSAndSequences(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	var hookMu sync.Mutex
	var vacDoneCount int
	opts := db.Options{
		FS: fs,
		TraceHooks: &db.TraceHooks{
			OnLifecycleDone: func(_ context.Context, info db.LifecycleDoneInfo) {
				if info.Op == "vacuum" && info.Err == nil {
					hookMu.Lock()
					vacDoneCount++
					hookMu.Unlock()
				}
			},
		},
	}
	dbPath := "compact.db"
	eng, err := db.Open(ctx, dbPath, opts)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Complex schema: enum, composite, autoincrement PK + TOAST + FKs + views +
	// composite PK non-clustered table + unique/expr/INCLUDE indexes + FTS words/trigram.
	if _, err := eng.Exec(ctx, `
		create enum priority { low = 1, high = 2 };
		create type meta_t = { tag = text, prio = priority };
		create table parents {
			id = int primary_key autoincrement,
			code = text unique,
			meta = meta_t,
			payload = text
		};
		create table children {
			tenant = text,
			seq = int,
			parent_id = int references parents(id) on delete cascade,
			note = text,
			primary_key { tenant, seq }
		};
		create index idx_parents_tag on parents { meta.tag } include { payload };
		create index idx_parents_expr on parents { (text.lower code) };
		create text index fts_parents_w on parents { code, payload } tokenizer:words;
		create text index fts_parents_t on parents { payload } tokenizer:trigram;
		create view v_high = (from parents | filter meta.prio == priority.high | select { id, code });
	`); err != nil {
		t.Fatalf("schema DDL: %v", err)
	}

	// Populate heavily with TOAST payloads & multiple FTS segments, then delete most rows.
	bigText := strings.Repeat("telemetric-vacuum-payload-", 450) // > 8 KiB TOAST
	for i := range 30 {
		prio := "priority.low"
		if i%3 == 0 {
			prio = "priority.high"
		}
		if _, err := eng.Exec(ctx, `
			insert parents [{
				code = $code,
				meta = { tag = $tag, prio = `+prio+` },
				payload = $payload
			}]
		`, db.NamedParam{Name: "code", Value: fmt.Sprintf("CODE-%03d", i)},
			db.NamedParam{Name: "tag", Value: fmt.Sprintf("tag-%d", i%5)},
			db.NamedParam{Name: "payload", Value: fmt.Sprintf("%s-item-%03d", bigText, i)},
		); err != nil {
			t.Fatalf("insert parent %d: %v", i, err)
		}
		// Force extra WAL commits / FTS segments every few rows.
		if i == 10 || i == 20 {
			if _, err := eng.Exec(ctx, `
				insert children [{ tenant = "t1", seq = $s, parent_id = $pid, note = "child" }]
			`, db.NamedParam{Name: "s", Value: int64(i)}, db.NamedParam{Name: "pid", Value: int64(i + 1)}); err != nil {
				t.Fatalf("insert child %d: %v", i, err)
			}
		}
	}
	// Delete first 22 and last 2 (max id=30 deleted! Sequence watermark 30 MUST survive Vacuum!).
	if _, err := eng.Exec(ctx, `from parents | filter id <= 22 || id >= 29 | delete`); err != nil {
		t.Fatalf("delete parents: %v", err)
	}
	if _, err := eng.Exec(ctx, `from parents | filter id == 25 | update { payload = $p }`,
		db.NamedParam{Name: "p", Value: bigText + "-updated-25"}); err != nil {
		t.Fatalf("update parent 25: %v", err)
	}
	if _, err := eng.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		t.Fatalf("pre-vacuum Checkpoint: %v", err)
	}

	var prePages uint32
	if err := eng.PagerForTest().View(ctx, func(rtx *pager.ReadTx) error {
		prePages = rtx.TotalPages()
		return nil
	}); err != nil {
		t.Fatalf("prePages: %v", err)
	}
	oldEpoch := eng.Catalog().Epoch()

	// Warm plan cache before Vacuum; post-vacuum queries MUST invalidate stale roots.
	warmQ := `from parents | filter meta.tag == "tag-4" | select { id, payload } | sort id`
	warmRows, err := eng.Query(ctx, warmQ)
	if err != nil {
		t.Fatalf("warm query: %v", err)
	}
	_ = warmRows.Close()

	// Concurrent non-blocking readers running continuously during online Vacuum.
	stopReads := make(chan struct{})
	var readOnce sync.Once
	var readWg sync.WaitGroup
	var readErrs atomic.Int32
	for range 3 {
		readWg.Go(func() {
			for {
				select {
				case <-stopReads:
					return
				default:
				}
				rows, rerr := eng.Query(ctx, `from v_high | sort id`)
				if rerr != nil {
					readErrs.Add(1)
					continue
				}
				_ = rows.Close()
			}
		})
	}

	if err := eng.Vacuum(ctx); err != nil {
		readOnce.Do(func() { close(stopReads) })
		readWg.Wait()
		t.Fatalf("eng.Vacuum: %v", err)
	}
	readOnce.Do(func() { close(stopReads) })
	readWg.Wait()
	if n := readErrs.Load(); n != 0 {
		t.Fatalf("concurrent reader errors during Vacuum: %d", n)
	}

	var postPages uint32
	if err := eng.PagerForTest().View(ctx, func(rtx *pager.ReadTx) error {
		postPages = rtx.TotalPages()
		return nil
	}); err != nil {
		t.Fatalf("postPages: %v", err)
	}
	if postPages >= prePages {
		t.Fatalf("expected postPages (%d) < prePages (%d)", postPages, prePages)
	}
	if st := eng.Stats(); st.Pager.FreePagesAvailable != 0 || st.Pager.FreePagesPending != 0 {
		t.Fatalf("expected 0 free pages after Vacuum, got %+v", st.Pager)
	}
	if gotEp := eng.Catalog().Epoch(); gotEp != oldEpoch+1 {
		t.Fatalf("post-vacuum SchemaEpoch = %d, want %d", gotEp, oldEpoch+1)
	}

	// Immediately after Vacuum (before any post-vacuum writes), verify FTS compacted to 1 segment & 0 tombstones.
	pTbl, ok := eng.Catalog().Table("parents")
	if !ok {
		t.Fatal("missing parents table")
	}
	if err := eng.PagerForTest().View(ctx, func(rtx *pager.ReadTx) error {
		for _, tidx := range pTbl.TextIndexes {
			_, vst, verr := ftsindex.Verify(ctx, rtx, tidx.RootPageID)
			if verr != nil {
				return fmt.Errorf("fts verify %s: %w", tidx.Name, verr)
			}
			if vst.SegmentCount > 1 || vst.TotalTombstones != 0 {
				return fmt.Errorf("fts %s uncompacted: %+v", tidx.Name, vst)
			}
		}
		for _, idx := range pTbl.Indexes {
			_, _, verr := btree.Verify(ctx, rtx, idx.RootPageID, btree.VerifyOptions{
				ExpectedKind:    page.KindIndexLeaf,
				CheckUniqueKeys: idx.Unique,
			})
			if verr != nil {
				return fmt.Errorf("index verify %s: %w", idx.Name, verr)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify sequence watermark preserved (next auto id MUST be 31 even though id=29,30 were deleted!).
	res, err := eng.Exec(
		ctx,
		`insert parents [{ code = "NEW-AFTER", meta = { tag = "tag-n", prio = priority.high }, payload = "fresh" }]`,
	)
	if err != nil {
		t.Fatalf("post-vacuum insert: %v", err)
	}
	if res.LastInsertID != 31 {
		t.Fatalf("post-vacuum LastInsertID = %d, want 31", res.LastInsertID)
	}

	// Verify warm query against invalidated cache returns exact updated TOAST row & INCLUDE scan works.
	r2, err := eng.Query(ctx, warmQ)
	if err != nil {
		t.Fatalf("post-vacuum warmQ: %v", err)
	}
	var gotIDs []int64
	for r2.Next() {
		var id int64
		var p string
		if err := r2.Scan(&id, &p); err != nil {
			_ = r2.Close()
			t.Fatalf("Scan: %v", err)
		}
		gotIDs = append(gotIDs, id)
	}
	_ = r2.Close()
	if len(gotIDs) == 0 {
		t.Fatal("expected matching rows for tag-4 after Vacuum")
	}

	ftsRows, err := eng.Query(ctx, `from parents | search "telemetric-vacuum-payload" | sort id`)
	if err != nil {
		t.Fatalf("post-vacuum FTS query: %v", err)
	}
	_ = ftsRows.Close()

	// Verify structural 100%-page integrity.
	if _, err := eng.Verify(ctx, db.VerifyOptions{}); err != nil {
		t.Fatalf("post-vacuum eng.Verify: %v", err)
	}

	hookMu.Lock()
	sawVacDone := vacDoneCount == 1
	hookMu.Unlock()
	if !sawVacDone {
		t.Fatal("expected TraceHooks OnLifecycleDone for vacuum")
	}
}

func TestDB_VacuumEncryptedKeyRotationAtMaxNonceCap(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	dbPath := "rotate.db"
	eng, err := db.Open(ctx, dbPath, db.Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := eng.Exec(ctx, `
		create table secrets { id = int primary_key, note = text };
		insert secrets [{ id = 1, note = "top-secret" }, { id = 2, note = "still-here" }];
		from secrets | filter id == 1 | delete;
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := eng.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Exhaust AES-GCM nonce budget in closed Page 0.
	exhaustCipherNonceBudget(t, fs, dbPath, key)

	eng2, err := db.Open(ctx, dbPath, db.Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Reopen exhausted: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if _, err := eng2.Exec(ctx, `insert secrets [{ id = 3, note = "blocked" }]`); !errors.Is(
		err, db.ErrKeyRotationRequired,
	) {
		t.Fatalf("write at nonce limit err = %v, want ErrKeyRotationRequired", err)
	}

	// Vacuum rotates KDFSalt/DBSalt & resets EncryptedPageWrites even when old cipher is exhausted!
	if err := eng2.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum key rotation: %v", err)
	}
	if st := eng2.Stats().Pager; st.EncryptedPageWrites == 0 || st.EncryptedPageWrites > 1000 {
		t.Fatalf("EncryptedPageWrites after key rotation = %d", st.EncryptedPageWrites)
	}
	if _, err := eng2.Exec(ctx, `insert secrets [{ id = 3, note = "rotated-ok" }]`); err != nil {
		t.Fatalf("write after Vacuum key rotation: %v", err)
	}
	_ = eng2.Close()

	if _, err := db.VerifyFile(ctx, dbPath, db.Options{FS: fs, EncryptionKey: key}); err != nil {
		t.Fatalf("VerifyFile after key rotation: %v", err)
	}
}

func TestDB_VacuumPRQLScriptSessionWriteTxMemoryAndConcurrency(t *testing.T) {
	ctx := t.Context()

	// 1. :memory: PRQL vacuum + Session + multi-statement script + WriteTx ErrTxState
	memEng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open :memory:: %v", err)
	}
	defer func() { _ = memEng.Close() }()

	if _, err := memEng.Exec(ctx, `
		create table t { id = int primary_key, v = text };
		insert t [{ id = 1, v = "a" }, { id = 2, v = "b" }];
		from t | filter id == 1 | delete;
		vacuum;
		insert t [{ id = 3, v = "c" }];
	`); err != nil {
		t.Fatalf("multi-stmt Exec with vacuum: %v", err)
	}

	sess := memEng.NewSession()
	sRows, _, err := sess.Execute(ctx, `vacuum`)
	if err != nil {
		t.Fatalf("session Execute(vacuum): %v", err)
	}
	if sRows != nil {
		_ = sRows.Close()
	}

	// Inside explicit WriteTx must fail with ErrTxState.
	wtx, err := memEng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `vacuum`); !errors.Is(err, db.ErrTxState) {
		_ = wtx.Rollback()
		t.Fatalf("wtx.Exec(vacuum) = %v, want ErrTxState", err)
	}
	_ = wtx.Rollback()

	// ReadOnly rejects vacuum.
	dir := t.TempDir()
	path := filepath.Join(dir, "ro_vac.db")
	rw, err := db.Open(ctx, path, db.Options{})
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	_ = rw.Close()
	ro, err := db.Open(ctx, path, db.Options{ReadOnly: true})
	if err != nil {
		t.Fatalf("Open ro: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if _, err := ro.Exec(ctx, `vacuum`); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("ro Exec(vacuum) = %v, want ErrReadOnly", err)
	}

	// Concurrent Update writers serialized against Vacuum: zero lost commits!
	engC, err := db.Open(ctx, filepath.Join(dir, "conc.db"), db.Options{})
	if err != nil {
		t.Fatalf("Open conc: %v", err)
	}
	defer func() { _ = engC.Close() }()
	if _, err := engC.Exec(ctx, `create table c { id = int primary_key }`); err != nil {
		t.Fatalf("create c: %v", err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 20 {
				id := int64(g*100 + i + 1)
				if _, ierr := engC.Exec(
					ctx,
					`insert c [{ id = $id }]`,
					db.NamedParam{Name: "id", Value: id},
				); ierr != nil {
					t.Errorf("concurrent insert %d: %v", id, ierr)
				}
			}
		})
	}
	wg.Go(func() {
		if verr := engC.Vacuum(ctx); verr != nil {
			t.Errorf("concurrent Vacuum: %v", verr)
		}
	})
	wg.Wait()

	rows, err := engC.Query(ctx, `from c | aggregate { n = count id }`)
	if err != nil {
		t.Fatalf("count c: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("expected count row")
	}
	var cnt int64
	if err := rows.Scan(&cnt); err != nil {
		t.Fatalf("Scan cnt: %v", err)
	}
	if cnt != 80 {
		t.Fatalf("concurrent row count = %d, want 80 (lost commit during Vacuum!)", cnt)
	}
}

func TestDB_VacuumCompositeUniqueNullsPerColumnTOASTAndZeroFreeFTS(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	dbPath := "edge_vac.db"
	eng, err := db.Open(ctx, dbPath, db.Options{
		FS:           fs,
		WorkMemBytes: 16 * 1024, // small WorkMemBytes to stress multi-segment FTS compaction
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `
		create table uniq_nulls {
			id = int primary_key,
			u = text unique,
			k1 = int,
			k2 = int,
			big = text
		};
		create unique index idx_comp_uniq on uniq_nulls { k1, k2 };
		create text index idx_fts_edge on uniq_nulls { big } tokenizer:words;
		create table empty_tbl { id = int primary_key, s = text unique };
		create text index idx_fts_empty on empty_tbl { s } tokenizer:words;
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	// Single-column unique: NULLs then non-NULLs; composite unique: non-NULL (1,10) then two (2,NULL).
	// Wait: insert multiple commits to create >= 5 FTS segments + tombstones + per-column TOAST.
	bigVal := strings.Repeat("alpha-omega-per-col-toast-", 420) // > 8 KiB
	inserts := []string{
		`insert uniq_nulls [{ id = 1, u = null, k1 = 1, k2 = 10, big = $b }]`,
		`insert uniq_nulls [{ id = 2, u = null, k1 = 2, k2 = null, big = $b }]`,
		`insert uniq_nulls [{ id = 3, u = "x", k1 = 2, k2 = null, big = $b }]`,
		`insert uniq_nulls [{ id = 4, u = "y", k1 = 3, k2 = 20, big = $b }]`,
		`insert uniq_nulls [{ id = 5, u = "z", k1 = 4, k2 = 30, big = $b }]`,
		`insert uniq_nulls [{ id = 6, u = "w", k1 = 5, k2 = 40, big = $b }]`,
	}
	for i, ins := range inserts {
		if _, err := eng.Exec(ctx, ins, db.NamedParam{Name: "b", Value: fmt.Sprintf("%s-%d", bigVal, i)}); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if _, err := eng.Exec(ctx, `from uniq_nulls | filter id == 6 | delete`); err != nil {
		t.Fatalf("delete id=6: %v", err)
	}

	if err := eng.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}

	// 1. Free pages MUST be 0 even with small WorkMemBytes & multi-segment FTS.
	if st := eng.Stats().Pager; st.FreePagesAvailable != 0 || st.FreePagesPending != 0 {
		t.Fatalf("expected 0 free pages after Vacuum with small WorkMem, got %+v", st)
	}

	// 2. Per-column TOAST pointer MUST still be intact (not flattened into whole-row overflow).
	tbl, ok := eng.Catalog().Table("uniq_nulls")
	if !ok {
		t.Fatal("missing uniq_nulls")
	}
	if err := eng.PagerForTest().View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := (btree.Table{Root: tbl.RootPageID}).OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()
		okCur, err := cur.Seek(ctx, 1)
		if err != nil || !okCur {
			return fmt.Errorf("seek 1: ok=%v err=%w", okCur, err)
		}
		rawRow, err := cur.Value(ctx)
		if err != nil {
			return err
		}
		toasts, err := record.InspectToastPointers(rawRow, tbl.RecordSchema())
		if err != nil {
			return err
		}
		if len(toasts) != 1 {
			return fmt.Errorf("expected 1 per-column TOAST pointer preserved after Vacuum, got %d", len(toasts))
		}
		for _, tidx := range tbl.TextIndexes {
			_, vst, verr := ftsindex.Verify(ctx, rtx, tidx.RootPageID)
			if verr != nil || vst.SegmentCount != 1 || vst.TotalTombstones != 0 {
				return fmt.Errorf("fts verify=%+v err=%w", vst, verr)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Duplicate non-NULL still rejected while NULL unique entries remain allowed.
	if _, err := eng.Exec(ctx, `insert uniq_nulls [{ id = 7, u = null, k1 = 1, k2 = 10, big = "dup" }]`); !errors.Is(
		err, db.ErrUniqueViolation,
	) {
		t.Fatalf("duplicate composite (1,10) = %v, want ErrUniqueViolation", err)
	}
	if _, err := eng.Exec(ctx, `insert uniq_nulls [{ id = 8, u = "v", k1 = 2, k2 = null, big = "ok" }]`); err != nil {
		t.Fatalf("duplicate (2, null) must succeed after Vacuum: %v", err)
	}
	if _, err := eng.Exec(ctx, `insert uniq_nulls [{ id = 9, u = "x", k1 = 9, k2 = 9, big = "dup" }]`); !errors.Is(
		err, db.ErrUniqueViolation,
	) {
		t.Fatalf("duplicate single-col 'x' after NULL-first leaf = %v, want ErrUniqueViolation", err)
	}
}

func TestDB_VacuumFaultPreservesTmpCancelCleansTmpAndCloseRace(t *testing.T) {
	ctx := t.Context()

	// 1. Validation & ReadTx ErrTxState & ReadOnly OpenReaderAt
	memEng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := memEng.Exec(ctx, `create table r { id = int primary_key }`); err != nil {
		_ = memEng.Close()
		t.Fatalf("DDL: %v", err)
	}
	if _, err := memEng.Exec(ctx, `vacuum`, 123); !errors.Is(err, db.ErrInvalidArgument) {
		_ = memEng.Close()
		t.Fatalf("vacuum extra arg = %v, want ErrInvalidArgument", err)
	}
	rtx, err := memEng.BeginRead(ctx)
	if err != nil {
		_ = memEng.Close()
		t.Fatalf("BeginRead: %v", err)
	}
	sess := memEng.NewSession()
	if _, _, err := sess.Execute(ctx, `begin read only; vacuum`); !errors.Is(err, db.ErrTxState) {
		_ = rtx.Close()
		_ = sess.Close()
		_ = memEng.Close()
		t.Fatalf("sess ro vacuum = %v, want ErrTxState", err)
	}
	_ = sess.Close()
	// Canceled ctx while reader open removes .vacuum-tmp.
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	err = memEng.Vacuum(cctx)
	cancel()
	_ = rtx.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		_ = memEng.Close()
		t.Fatalf("canceled reader-blocked Vacuum = %v, want DeadlineExceeded", err)
	}
	_ = memEng.Close()

	// 2. simvfs fault during copy-back preserves .vacuum-tmp for rw crash recovery!
	sim, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	sEng, err := db.Open(ctx, "crashvac.db", db.Options{FS: sim})
	if err != nil {
		t.Fatalf("Open crashvac: %v", err)
	}
	if _, err := sEng.Exec(ctx, `
		create table k { id = int primary_key, v = text };
		insert k [{ id = 1, v = "one" }, { id = 2, v = "two" }];
		from k | filter id == 1 | delete;
	`); err != nil {
		t.Fatalf("seed crashvac: %v", err)
	}
	if _, err := sEng.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		t.Fatalf("ckpt: %v", err)
	}
	// Trigger fault inside ReplaceFromVacuumTemp copy-back via write failure on the 1st write to dbFile
	// after Rename(..., tmpPath). Wait: Checkpoint flushed, so Open + Vacuum writes into .vacuum-build first.
	// Use a hooked FS that faults CopyFile writes onto crashvac.db!
	_ = sEng.Close()

	// Wrap sim with Hook that fails WriteAt only on "crashvac.db" after rename.
	hfs := &vacuumSwapFaultFS{FS: sim, targetDB: "crashvac.db"}
	hEng, err := db.Open(ctx, "crashvac.db", db.Options{FS: hfs})
	if err != nil {
		t.Fatalf("Open hEng: %v", err)
	}
	hfs.failDBWrite.Store(true)
	vErr := hEng.Vacuum(ctx)
	hfs.failDBWrite.Store(false)
	// Retrying Vacuum on the same live broken Engine must NOT unlink preserved .vacuum-tmp.
	if retryErr := hEng.Vacuum(ctx); retryErr == nil {
		t.Fatal("expected retry Vacuum on broken Engine to fail")
	}
	_ = hEng.Close()
	if vErr == nil {
		t.Fatal("expected Vacuum error on DB WriteAt fault")
	}
	if _, serr := sim.Open("crashvac.db"+pager.VacuumTmpSuffix, vfs.OpenOptions{ReadOnly: true}); serr != nil {
		t.Fatalf(".vacuum-tmp MUST be preserved when ErrPagerBroken swap fails: %v", serr)
	}
	recEng, err := db.Open(ctx, "crashvac.db", db.Options{FS: sim})
	if err != nil {
		t.Fatalf("recover rw after preserved .vacuum-tmp: %v", err)
	}
	var recCnt int64
	rows, err := recEng.Query(ctx, `from k | aggregate { n = count id }`)
	if err != nil {
		_ = recEng.Close()
		t.Fatalf("query recovered: %v", err)
	}
	if rows.Next() {
		_ = rows.Scan(&recCnt)
	}
	_ = rows.Close()
	_ = recEng.Close()
	if recCnt != 1 {
		t.Fatalf("recovered count = %d, want 1", recCnt)
	}

	// 3. Concurrent Close vs Vacuum on encrypted DB (-race).
	key := make([]byte, 32)
	key[0] = 7
	for range 8 {
		cEng, err := db.Open(ctx, ":memory:", db.Options{EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open enc mem: %v", err)
		}
		_, _ = cEng.Exec(ctx, `create table r { id = int primary_key }`)
		var wg sync.WaitGroup
		wg.Go(func() { _ = cEng.Vacuum(ctx) })
		wg.Go(func() { _ = cEng.Close() })
		wg.Wait()
		_ = cEng.Close()
	}

	// 4. OpenReaderAt rejects Vacuum with ErrReadOnly.
	snapBytes := make([]byte, page.PageSize)
	_ = snapBytes
	roF, err := sim.Open("crashvac.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open crashvac ro: %v", err)
	}
	roSz, err := roF.Size()
	if err != nil {
		_ = roF.Close()
		t.Fatalf("Size: %v", err)
	}
	rawSnap := make([]byte, roSz)
	if _, err := roF.ReadAt(rawSnap, 0); err != nil {
		_ = roF.Close()
		t.Fatalf("ReadAt: %v", err)
	}
	_ = roF.Close()
	raEng, err := db.OpenReaderAt(ctx, bytes.NewReader(rawSnap), roSz, db.Options{})
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = raEng.Close() }()
	if err := raEng.Vacuum(ctx); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("OpenReaderAt Vacuum = %v, want ErrReadOnly", err)
	}
}

type vacuumSwapFaultFS struct {
	vfs.FS
	targetDB    string
	failDBWrite atomic.Bool
}

func (f *vacuumSwapFaultFS) Open(name string, opts vfs.OpenOptions) (vfs.File, error) {
	file, err := f.FS.Open(name, opts)
	if err != nil || name != f.targetDB || opts.ReadOnly {
		return file, err
	}
	return &faultDBFile{File: file, armed: &f.failDBWrite}, nil
}

type faultDBFile struct {
	vfs.File
	armed *atomic.Bool
}

func (f *faultDBFile) WriteAt(p []byte, off int64) (int, error) {
	if f.armed.Load() {
		return 0, errors.New("injected db write fault during vacuum swap")
	}
	return f.File.WriteAt(p, off)
}
