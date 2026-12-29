package pager

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func readDiskSuperblock(t *testing.T, fs vfs.FS, dbPath string, key []byte) *page.Superblock {
	t.Helper()
	f, err := fs.Open(dbPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		t.Fatalf("open %q for superblock read: %v", dbPath, err)
	}
	defer func() { _ = f.Close() }()

	var buf page.Buffer
	if err := readFullAt(f, buf[:], 0); err != nil {
		t.Fatalf("readFullAt page 0: %v", err)
	}
	sb, _, err := page.DecodeSuperblock(&buf, key, true)
	if err != nil {
		t.Fatalf("DecodeSuperblock: %v", err)
	}
	return sb
}

func readDiskPageRaw(
	t *testing.T,
	fs vfs.FS,
	dbPath string,
	id page.ID,
	dbSalt uint64,
	usableSize int,
	cipher *page.Cipher,
) page.Buffer {
	t.Helper()
	f, err := fs.Open(dbPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		t.Fatalf("open %q for raw page read: %v", dbPath, err)
	}
	defer func() { _ = f.Close() }()

	var raw, dst page.Buffer
	if err := readFullAt(f, raw[:], int64(id)*page.PageSize); err != nil {
		t.Fatalf("readFullAt page %d: %v", id, err)
	}
	if err := page.OpenPage(&dst, &raw, id, dbSalt, usableSize, cipher); err != nil {
		t.Fatalf("OpenPage(%d) from disk: %v", id, err)
	}
	return dst
}

func readWALHeader(t *testing.T, fs vfs.FS, walPath string, sb *page.Superblock) page.WALHeaderSlot {
	t.Helper()
	f, err := fs.Open(walPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		t.Fatalf("open %q: %v", walPath, err)
	}
	defer func() { _ = f.Close() }()

	hdrBytes, err := readPrefixUpTo(f, WALHeaderSize)
	if err != nil {
		t.Fatalf("readPrefixUpTo WAL header: %v", err)
	}
	hdr, found, err := selectWALHeaderSlot(hdrBytes, sb)
	if err != nil || !found {
		t.Fatalf("selectWALHeaderSlot = (%+v, %v, %v)", hdr, found, err)
	}
	return hdr
}

func TestCheckpointNumericMVCCTraceAndRestart(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "mvcc.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Commit 1 lands at LSN 5 (4 allocated pages -> LSNs 1..4, commit at LSN 5).
	ids1 := allocPages(t, p, 4)
	r5, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead@5: %v", err)
	}
	if r5.SnapshotLSN() != 5 {
		t.Fatalf("r5.SnapshotLSN() = %d, want 5", r5.SnapshotLSN())
	}

	// Commit 2 lands at LSN 10 (overwrite Page 1 + 3 new pages -> LSNs 6..9, commit at LSN 10).
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	w1, err := tx2.WritePage(ctx, ids1[0])
	if err != nil {
		t.Fatalf("WritePage(1): %v", err)
	}
	writePatternPage(w1, 2001)
	w1.Release()
	for i := range 3 {
		wn, err := tx2.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage tx2[%d]: %v", i, err)
		}
		writePatternPage(wn, uint64(3000+i))
		wn.Release()
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("tx2.Commit: %v", err)
	}

	r10, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead@10: %v", err)
	}
	if r10.SnapshotLSN() != 10 {
		t.Fatalf("r10.SnapshotLSN() = %d, want 10", r10.SnapshotLSN())
	}

	// CheckpointPassive must flush <= 5 into <db> while preserving commit2=10 in <db>-wal.
	res1, err := p.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive: %v", err)
	}
	if res1.Mode != CheckpointPassive || res1.SafeCommitLSN != 5 || res1.PagesCheckpointed != 4 || res1.WALReset {
		t.Fatalf("CheckpointPassive result = %+v, want SafeCommitLSN=5 PagesCheckpointed=4 WALReset=false", res1)
	}
	if st := p.Stats(); st.CheckpointsCompleted != 1 {
		t.Fatalf("CheckpointsCompleted = %d, want 1", st.CheckpointsCompleted)
	}

	// Verify on-disk <db> Page 0 and Page 1 reflect LSN <= 5 (commit1), not commit2.
	sb := readDiskSuperblock(t, fs, "mvcc.db", nil)
	if sb.Meta.CheckpointLSN != 5 || sb.Meta.TotalPages != 5 {
		t.Fatalf("disk Page 0 = %+v, want CheckpointLSN=5 TotalPages=5", sb.Meta)
	}
	rawP1 := readDiskPageRaw(t, fs, "mvcc.db", ids1[0], sb.DBSalt, page.PageSize, nil)
	if got := page.Kind(rawP1[0]); got != page.KindTableLeaf {
		t.Fatalf("disk Page 1 kind = %v", got)
	}
	var gotDiskTag uint64
	for i := range 8 {
		gotDiskTag |= uint64(rawP1[page.EnvelopeSize+i]) << (8 * i)
	}
	if wantDiskTag := uint64(ids1[0])*100 + 1; gotDiskTag != wantDiskTag {
		t.Fatalf("disk Page 1 payload tag = %d, want %d (commit1)", gotDiskTag, wantDiskTag)
	}

	// Read r10 first so Page 1 (LSN=10) is cached in pool, forcing r5 (LSN=5) to load from <db>.
	v10, err := r10.ReadPage(ctx, ids1[0])
	if err != nil {
		t.Fatalf("r10.ReadPage(1): %v", err)
	}
	assertPatternPage(t, v10, ids1[0], 2001)
	v10.Release()

	v5, err := r5.ReadPage(ctx, ids1[0])
	if err != nil {
		t.Fatalf("r5.ReadPage(1): %v", err)
	}
	assertPatternPage(t, v5, ids1[0], uint64(ids1[0])*100+1)
	v5.Release()

	v5New, err := r10.ReadPage(ctx, page.ID(5))
	if err != nil {
		t.Fatalf("r10.ReadPage(5): %v", err)
	}
	assertPatternPage(t, v5New, page.ID(5), 3000)
	v5New.Release()

	// Drain readers, then CheckpointRestart resets WAL to generation 2 and 8192 B.
	_ = r5.Close()
	_ = r10.Close()

	res2, err := p.Checkpoint(ctx, CheckpointRestart)
	if err != nil {
		t.Fatalf("CheckpointRestart: %v", err)
	}
	if res2.Mode != CheckpointRestart || res2.SafeCommitLSN != 10 || !res2.WALReset ||
		res2.WALGeneration != 2 || res2.WALSizeBytes != WALHeaderSize || res2.PagesCheckpointed != 4 {
		t.Fatalf("CheckpointRestart result = %+v", res2)
	}
	if st := p.Stats(); st.CheckpointsCompleted != 2 || st.WALSizeBytes != WALHeaderSize {
		t.Fatalf("Stats after restart = %+v", st)
	}
	sb2 := readDiskSuperblock(t, fs, "mvcc.db", nil)
	if sb2.Meta.CheckpointLSN != 10 || sb2.Meta.WALGeneration != 2 || sb2.Meta.TotalPages != 8 {
		t.Fatalf("disk Page 0 after restart = %+v", sb2.Meta)
	}
	wh := readWALHeader(t, fs, "mvcc.db-wal", sb2)
	if wh.WALGeneration != 2 || wh.BaseCheckpointLSN != 10 {
		t.Fatalf("WAL header after restart = %+v", wh)
	}
}

func TestCheckpointNoOpAndZeroCommitRestartMonotonicity(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "mono.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Passive no-op on clean DB.
	res0, err := p.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("initial CheckpointPassive: %v", err)
	}
	if res0.SafeCommitLSN != 0 || res0.PagesCheckpointed != 0 || res0.WALReset || p.Stats().CheckpointsCompleted != 0 {
		t.Fatalf("no-op CheckpointPassive = %+v, stats=%+v", res0, p.Stats())
	}

	// Commit one tx (LSN 2), then passive checkpoint (SafeCommitLSN=2).
	_ = allocPages(t, p, 1)
	res1, err := p.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive: %v", err)
	}
	if res1.SafeCommitLSN != 2 || res1.WALReset {
		t.Fatalf("res1 = %+v", res1)
	}

	// Zero-new-commit CheckpointRestart must preserve SafeCommitLSN=2 (never regress to 0) and reset WAL.
	res2, err := p.Checkpoint(ctx, CheckpointRestart)
	if err != nil {
		t.Fatalf("CheckpointRestart(no new commits): %v", err)
	}
	if res2.SafeCommitLSN != 2 || !res2.WALReset || res2.WALGeneration != 2 || res2.WALSizeBytes != WALHeaderSize {
		t.Fatalf("res2 = %+v", res2)
	}

	// Second immediate CheckpointRestart on already-reset WAL is a no-op (WALReset=false, SafeCommitLSN=2).
	res3, err := p.Checkpoint(ctx, CheckpointRestart)
	if err != nil {
		t.Fatalf("second CheckpointRestart: %v", err)
	}
	if res3.SafeCommitLSN != 2 || res3.WALReset || res3.WALGeneration != 2 || res3.WALSizeBytes != WALHeaderSize {
		t.Fatalf("res3 = %+v", res3)
	}
	if p.Stats().CheckpointsCompleted != 2 {
		t.Fatalf("CheckpointsCompleted = %d, want 2", p.Stats().CheckpointsCompleted)
	}
	_ = p.Close()

	// Reopen and commit another tx: next frame LSN must be 3 (> BaseCheckpointLSN=2).
	p2, err := Open(ctx, "mono.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	_ = allocPages(t, p2, 1)
	r, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead after reopen: %v", err)
	}
	if r.SnapshotLSN() <= 2 {
		t.Fatalf("post-restart commit LSN = %d, want > 2", r.SnapshotLSN())
	}
	_ = r.Close()
}

func TestWALRecoveryUncheckpointedPagesAccounting(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "acct.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityOSCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Commit 1: Page 1 (commit LSN 2).
	ids := allocPages(t, p, 1)
	// Commit 2: Page 1 + Page 2 (commit LSN 5).
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	w1, err := tx2.WritePage(ctx, ids[0])
	if err != nil {
		t.Fatalf("WritePage(1): %v", err)
	}
	writePatternPage(w1, 201)
	w1.Release()
	w2, err := tx2.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage(2): %v", err)
	}
	p2ID := w2.ID()
	writePatternPage(w2, 202)
	w2.Release()
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("tx2.Commit: %v", err)
	}
	// Commit 3: Page 1 + Page 2 again (commit LSN 8).
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx3: %v", err)
	}
	w1, _ = tx3.WritePage(ctx, ids[0])
	writePatternPage(w1, 301)
	w1.Release()
	w2, _ = tx3.WritePage(ctx, p2ID)
	writePatternPage(w2, 302)
	w2.Release()
	if err := tx3.Commit(ctx); err != nil {
		t.Fatalf("tx3.Commit: %v", err)
	}

	// Simulate crash before checkpoint and reopen rw.
	crashed := fs.CrashProcess()
	_ = p.Close()

	p2, err := Open(ctx, "acct.db", Options{
		FS:                    crashed,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityOSCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = p2.Close() }()

	// Page 1 has 3 versions, Page 2 has 2 versions -> 5 uncheckpointed page versions total.
	p2.stateMu.RLock()
	unckpt := p2.walIndex.uncheckpointedPages
	p2.stateMu.RUnlock()
	if unckpt != 5 {
		t.Fatalf("recovered uncheckpointedPages = %d, want 5", unckpt)
	}

	// Pin reader r1 at LSN 8, then add commit 4 so passive checkpoint prunes <= LSN 8 and leaves commit 4.
	r1, err := p2.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	tx4, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx4: %v", err)
	}
	w1, _ = tx4.WritePage(ctx, ids[0])
	writePatternPage(w1, 401)
	w1.Release()
	if err := tx4.Commit(ctx); err != nil {
		t.Fatalf("tx4.Commit: %v", err)
	}
	// Now uncheckpointedPages == 6 (Page 1: 4, Page 2: 2).
	res1, err := p2.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive with r1@8: %v", err)
	}
	if res1.SafeCommitLSN != 8 || res1.PagesCheckpointed != 2 {
		t.Fatalf("res1 = %+v, want SafeCommitLSN=8 PagesCheckpointed=2", res1)
	}
	p2.stateMu.RLock()
	unckptAfter1 := p2.walIndex.uncheckpointedPages
	p2.stateMu.RUnlock()
	if unckptAfter1 != 1 {
		t.Fatalf("uncheckpointedPages after passive ckpt = %d, want 1", unckptAfter1)
	}

	_ = r1.Close()
	res2, err := p2.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive after r1 close: %v", err)
	}
	if res2.PagesCheckpointed != 1 {
		t.Fatalf("res2.PagesCheckpointed = %d, want 1", res2.PagesCheckpointed)
	}
	p2.stateMu.RLock()
	unckptAfter2 := p2.walIndex.uncheckpointedPages
	p2.stateMu.RUnlock()
	if unckptAfter2 != 0 {
		t.Fatalf("uncheckpointedPages after full passive ckpt = %d, want 0", unckptAfter2)
	}
}

func TestCheckpointEncryptedMonotonicWritesAndMetadataOnly(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(7)
	p, err := Open(ctx, "enc.db", Options{
		FS:                    fs,
		EncryptionKey:         key,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open encrypted: %v", err)
	}

	_ = allocPages(t, p, 2)
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}

	// Metadata-only commit (PageID == 0 frame only) while r1 pins earlier snapshot.
	txMeta, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite meta: %v", err)
	}
	if err := txMeta.SetSchemaMeta(ctx, 1, 42); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	if err := txMeta.Commit(ctx); err != nil {
		t.Fatalf("txMeta.Commit: %v", err)
	}

	encBefore := p.Stats().EncryptedPageWrites
	// Passive checkpoint while r1 is open flushes commit1; commit2 (meta-only) stays in WAL.
	res1, err := p.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive: %v", err)
	}
	if res1.SafeCommitLSN != r1.SnapshotLSN() || res1.PagesCheckpointed != 2 {
		t.Fatalf("res1 = %+v, want SafeCommitLSN=%d PagesCheckpointed=2", res1, r1.SnapshotLSN())
	}
	if p.Stats().EncryptedPageWrites <= encBefore {
		t.Fatalf("EncryptedPageWrites did not advance for Page 0 slot seal: %d <= %d",
			p.Stats().EncryptedPageWrites, encBefore)
	}
	p.stateMu.RLock()
	_, latestMeta := p.walIndex.LatestSnapshot()
	p.stateMu.RUnlock()
	if latestMeta.EncryptedPageWrites < p.Stats().EncryptedPageWrites {
		t.Fatalf("latestMeta.EncryptedPageWrites regressed: %d < %d",
			latestMeta.EncryptedPageWrites, p.Stats().EncryptedPageWrites)
	}

	_ = r1.Close()

	// Checkpoint the metadata-only commit (PagesCheckpointed == 0, SafeCommitLSN advances).
	res2, err := p.Checkpoint(ctx, CheckpointPassive)
	if err != nil {
		t.Fatalf("CheckpointPassive metadata-only: %v", err)
	}
	if res2.PagesCheckpointed != 0 || res2.SafeCommitLSN <= res1.SafeCommitLSN {
		t.Fatalf("metadata-only checkpoint result = %+v (prev=%d)", res2, res1.SafeCommitLSN)
	}

	sb := readDiskSuperblock(t, fs, "enc.db", key)
	if sb.Meta.SchemaRootPageID != 1 || sb.Meta.SchemaEpoch != 42 {
		t.Fatalf("disk Page 0 schema meta = (%d, %d), want (1, 42)", sb.Meta.SchemaRootPageID, sb.Meta.SchemaEpoch)
	}

	if _, err := p.Checkpoint(ctx, CheckpointRestart); err != nil {
		t.Fatalf("CheckpointRestart encrypted: %v", err)
	}
	encRestart := p.Stats().EncryptedPageWrites
	_ = p.Close()

	crashed, err := fs.CrashPowerLoss(19, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	p2, err := Open(ctx, "enc.db", Options{
		FS:                    crashed,
		EncryptionKey:         key,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("reopen encrypted after crash: %v", err)
	}
	defer func() { _ = p2.Close() }()
	if p2.Stats().EncryptedPageWrites < encRestart {
		t.Fatalf("reopened EncryptedPageWrites = %d < %d", p2.Stats().EncryptedPageWrites, encRestart)
	}
	if err := p2.View(ctx, func(r *ReadTx) error {
		if r.Superblock().SchemaRootPageID != 1 || r.Superblock().SchemaEpoch != 42 {
			t.Fatalf("reopened schema = %+v", r.Superblock())
		}
		v, err := r.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		assertPatternPage(t, v, 1, 101)
		v.Release()
		return nil
	}); err != nil {
		t.Fatalf("View after crash: %v", err)
	}
}

func TestCheckpointRestartReaderDrainAndCancel(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "drain.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	_ = allocPages(t, p, 2)
	r1, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	_ = allocPages(t, p, 3)

	// Cancel during reader drain: base flush writes first 2 pages, then ctx cancels while waiting on r1.
	cancelCtx, cancel := context.WithCancel(ctx)
	type ckptOut struct {
		res CheckpointResult
		err error
	}
	done1 := make(chan ckptOut, 1)
	go func() {
		res, err := p.Checkpoint(cancelCtx, CheckpointRestart)
		done1 <- ckptOut{res: res, err: err}
	}()

	deadline1 := time.Now().Add(5 * time.Second)
	for {
		p.stateMu.RLock()
		baseCkpt := p.walIndex.BaseCheckpointLSN()
		p.stateMu.RUnlock()
		if baseCkpt >= r1.SnapshotLSN() && len(p.writeSem) == 1 {
			break
		}
		if time.Now().After(deadline1) {
			cancel()
			t.Fatalf(
				"timed out waiting for CheckpointRestart stage 1 flush and reader drain (baseCkpt=%d, snap=%d, writeSem=%d)",
				baseCkpt,
				r1.SnapshotLSN(),
				len(p.writeSem),
			)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	cancel()
	out1 := <-done1
	if !errors.Is(out1.err, context.Canceled) {
		t.Fatalf("canceled CheckpointRestart err = %v, want context.Canceled", out1.err)
	}
	if out1.res.PagesCheckpointed != 2 || out1.res.WALReset {
		t.Fatalf("canceled partial CheckpointResult = %+v, want PagesCheckpointed=2 WALReset=false", out1.res)
	}

	// Second CheckpointRestart waits for r1, flushes the remaining 3 pages, and resets WAL.
	done2 := make(chan ckptOut, 1)
	go func() {
		res, err := p.Checkpoint(ctx, CheckpointRestart)
		done2 <- ckptOut{res: res, err: err}
	}()

	deadline2 := time.Now().Add(5 * time.Second)
	for len(p.writeSem) != 1 {
		if time.Now().After(deadline2) {
			_ = r1.Close()
			t.Fatalf("timed out waiting for second CheckpointRestart to enter reader drain")
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if err := r1.Close(); err != nil {
		t.Fatalf("r1.Close: %v", err)
	}
	out2 := <-done2
	if out2.err != nil {
		t.Fatalf("CheckpointRestart after reader close: %v", out2.err)
	}
	if out2.res.PagesCheckpointed != 3 || !out2.res.WALReset || out2.res.WALGeneration != 2 ||
		out2.res.WALSizeBytes != WALHeaderSize {
		t.Fatalf("out2.res = %+v, want PagesCheckpointed=3 WALReset=true WALGeneration=2", out2.res)
	}
}

func TestCheckpointAndMaxWALErrorPrecedence(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})

	p, err := Open(ctx, "prec.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       WALHeaderSize, // triggers limit if reached
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = p.Close()

	// ReadOnly pager must return ErrReadOnly on Checkpoint and BeginWrite (even with small MaxWALSizeBytes).
	ro, err := Open(ctx, "prec.db", Options{
		FS:              fs,
		ReadOnly:        true,
		MaxWALSizeBytes: WALHeaderSize,
	})
	if err != nil {
		t.Fatalf("Open ro: %v", err)
	}
	if _, err := ro.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("ro.Checkpoint err = %v, want ErrReadOnly", err)
	}
	if _, err := ro.BeginWrite(ctx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("ro.BeginWrite err = %v, want ErrReadOnly", err)
	}
	_ = ro.Close()

	// Closed pager returns ErrClosed before ErrWALSizeLimitExceeded.
	if _, err := p.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Checkpoint err = %v, want ErrClosed", err)
	}
	if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed BeginWrite err = %v, want ErrClosed", err)
	}

	// Broken pager returns ErrPagerBroken before ErrWALSizeLimitExceeded / invalid mode.
	p2, err := Open(ctx, "prec.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       WALHeaderSize,
	})
	if err != nil {
		t.Fatalf("Open p2: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if _, err := p2.Checkpoint(ctx, CheckpointMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("invalid mode err = %v, want ErrInvalidOptions", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p2.Checkpoint(canceledCtx, CheckpointPassive); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Checkpoint err = %v, want context.Canceled", err)
	}

	p2.fenceBroken(ErrPagerBroken)
	if _, err := p2.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("broken Checkpoint err = %v, want ErrPagerBroken", err)
	}
	if _, err := p2.BeginWrite(ctx); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("broken BeginWrite err = %v, want ErrPagerBroken", err)
	}
}

func TestMaxWALSizeBackpressureNoDeadlockAndMultiWriterReCheck(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	const walCap = int64(WALHeaderSize + 2*(WALFrameHeaderSize+page.PageSize) + 512)

	p, err := Open(ctx, "walcap.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       walCap,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Grow WAL beyond walCap with 3 allocated pages while activeReaders == 0.
	_ = allocPages(t, p, 3)
	if p.Stats().WALSizeBytes < walCap {
		t.Fatalf("WALSizeBytes = %d < %d", p.Stats().WALSizeBytes, walCap)
	}

	// Sequential single-goroutine ReadTx + BeginWrite(context.Background()) must return ErrWALSizeLimitExceeded without deadlock.
	r, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := p.BeginWrite(context.Background()); !errors.Is(err, ErrWALSizeLimitExceeded) {
		t.Fatalf("BeginWrite while pinned above MaxWALSizeBytes = %v, want ErrWALSizeLimitExceeded", err)
	}

	// Closing ReadTx unblocks automatic WAL reset on next BeginWrite.
	_ = r.Close()
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite after reader close: %v", err)
	}
	if p.Stats().WALSizeBytes != WALHeaderSize {
		t.Fatalf("WALSizeBytes after reset = %d, want %d", p.Stats().WALSizeBytes, WALHeaderSize)
	}

	// Mid-tx MaxWALSizeBytes guard when a reader opens mid-tx and writer spills past walCap.
	rMid, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead mid-tx: %v", err)
	}
	var hitLimit bool
	for range 14 {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			if errors.Is(err, ErrWALSizeLimitExceeded) {
				hitLimit = true
				break
			}
			t.Fatalf("AllocPage mid-tx: %v", err)
		}
		writePatternPage(w, uint64(w.ID()))
		w.Release()
	}
	if !hitLimit {
		if err := tx.Commit(ctx); !errors.Is(err, ErrWALSizeLimitExceeded) {
			t.Fatalf("expected ErrWALSizeLimitExceeded mid-tx or at Commit, got %v", err)
		}
	} else {
		if rbErr := tx.Rollback(); rbErr != nil {
			t.Fatalf("Rollback after mid-tx limit: %v", rbErr)
		}
	}
	_ = rMid.Close()

	// Reset WAL, then test multi-writer queue re-check: 4 concurrent writers each writing 2 pages (~16.5 KiB)
	// must reset between writers rather than letting queued writers bypass enforceMaxWALSize.
	if _, err := p.Checkpoint(ctx, CheckpointRestart); err != nil {
		t.Fatalf("CheckpointRestart: %v", err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Errorf("writer %d BeginWrite: %v", gid, err)
				return
			}
			for j := range 2 {
				w, err := wtx.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					_ = wtx.Rollback()
					t.Errorf("writer %d AllocPage %d: %v", gid, j, err)
					return
				}
				writePatternPage(w, uint64(gid*10+j))
				w.Release()
			}
			if err := wtx.Commit(ctx); err != nil {
				t.Errorf("writer %d Commit: %v", gid, err)
			}
		}(g)
	}
	wg.Wait()
	// Because each 2-page tx is ~16.5 KiB + 48 B < 24.5 KiB, after 4 writers if queue re-check didn't run
	// WAL would be ~74 KiB; with queue re-check it stays <= walCap + 1 tx (~41 KiB) and at most ~25 KiB.
	if got := p.Stats().WALSizeBytes; got > walCap+2*(WALFrameHeaderSize+page.PageSize) {
		t.Fatalf("WALSizeBytes = %d exceeded bounded multi-writer re-check ceiling", got)
	}

	// Concurrent reset non-false-positive check:
	// Grow WAL >= walCap, start BeginWrite which blocks on ckptSem in enforceMaxWALSize,
	// perform the reset while holding ckptSem, open a ReadTx, then release ckptSem.
	// BeginWrite must re-check walSizeBytes < maxWALSizeBytes and succeed rather than returning ErrWALSizeLimitExceeded.
	_ = allocPages(t, p, 3)
	p.ckptSem <- struct{}{}
	type bwRes struct {
		tx  *WriteTx
		err error
	}
	bwCh := make(chan bwRes, 1)
	go func() {
		wtx, err := p.BeginWrite(ctx)
		bwCh <- bwRes{tx: wtx, err: err}
	}()
	time.Sleep(20 * time.Millisecond)
	if _, _, _, err := p.runCheckpointStage1(ctx); err != nil {
		<-p.ckptSem
		t.Fatalf("stage1: %v", err)
	}
	if err := acquireSem(ctx, p.writeSem); err != nil {
		<-p.ckptSem
		t.Fatalf("acquire writeSem: %v", err)
	}
	if _, _, _, _, err := p.executeStage2Reset(ctx); err != nil {
		<-p.writeSem
		<-p.ckptSem
		t.Fatalf("stage2: %v", err)
	}
	<-p.writeSem
	rConc, err := p.BeginRead()
	if err != nil {
		<-p.ckptSem
		t.Fatalf("BeginRead concurrent: %v", err)
	}
	<-p.ckptSem

	bwOut := <-bwCh
	if bwOut.err != nil {
		_ = rConc.Close()
		t.Fatalf("BeginWrite after concurrent reset got %v, want nil", bwOut.err)
	}
	_ = bwOut.tx.Rollback()
	_ = rConc.Close()
}

func TestAutoCheckpointerTriggerSleepAndOpportunisticReset(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "auto.db", Options{
		FS:                  fs,
		CacheSizeBytes:      MinCacheFrames * page.PageSize,
		Durability:          DurabilityProcessCrash,
		AutoCheckpointPages: 4,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Pin a reader at LSN 0 and commit 5 pages (>= AutoCheckpointPages=4).
	r0, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead@0: %v", err)
	}
	_ = allocPages(t, p, 5)

	// Auto-checkpointer must NOT spin/thrash SyncFull while pinned at minReaderLSN == baseCheckpointLSN.
	syncBefore := fs.Metrics().SyncFull
	time.Sleep(40 * time.Millisecond)
	syncAfter := fs.Metrics().SyncFull
	if syncAfter != syncBefore {
		t.Fatalf("auto-checkpointer thrashed SyncFull while reader pinned LSN 0: before=%d after=%d",
			syncBefore, syncAfter)
	}

	// Close r0 -> ReadTx.Close() wakes auto-checkpointer for base flush and opportunistic WAL reset.
	_ = r0.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := p.Stats()
		if st.CheckpointsCompleted >= 1 && st.WALSizeBytes == WALHeaderSize {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := p.Stats()
	if st.CheckpointsCompleted < 1 || st.WALSizeBytes != WALHeaderSize {
		t.Fatalf("auto-checkpoint did not opportunistically reset WAL: stats=%+v", st)
	}

	// Default AutoCheckpointPages=0 defaults to DefaultAutoCheckpointPages (1000).
	pDef, err := Open(ctx, "autodef.db", Options{
		FS:             fs,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open default auto-checkpoint: %v", err)
	}
	if pDef.autoCkptPages != DefaultAutoCheckpointPages {
		_ = pDef.Close()
		t.Fatalf("default autoCkptPages = %d, want %d", pDef.autoCkptPages, DefaultAutoCheckpointPages)
	}
	_ = pDef.Close()
}

func TestClosingBarrierAndShutdownSafetyRace(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "close.db", Options{
		FS:                  fs,
		CacheSizeBytes:      MinCacheFrames * page.PageSize,
		Durability:          DurabilityProcessCrash,
		AutoCheckpointPages: 2,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Active ReadTx -> Close() returns ErrTxActive and keeps pager/auto-checkpointer alive.
	r, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if err := p.Close(); !errors.Is(err, ErrTxActive) {
		t.Fatalf("Close with active ReadTx = %v, want ErrTxActive", err)
	}
	_ = r.Close()

	// Verify auto-checkpointer is still alive after ErrTxActive by triggering a reset.
	_ = allocPages(t, p, 3)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.Stats().CheckpointsCompleted >= 1 && p.Stats().WALSizeBytes == WALHeaderSize {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.Stats().CheckpointsCompleted < 1 {
		t.Fatalf("auto-checkpointer stopped after ErrTxActive: stats=%+v", p.Stats())
	}

	// Active WriteTx -> Close() returns ErrTxActive, then Commit -> concurrent stress with Close().
	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w, err := wtx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage: %v", err)
	}
	writePatternPage(w, 77)
	w.Release()
	if err := p.Close(); !errors.Is(err, ErrTxActive) {
		t.Fatalf("Close with active WriteTx = %v, want ErrTxActive", err)
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Concurrent callers racing with Close().
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				_ = p.Stats()
				if rtx, err := p.BeginRead(); err == nil {
					_, _ = p.VerifyFreeList(ctx, rtx)
					_ = rtx.Close()
				}
				if w, err := p.BeginWrite(ctx); err == nil {
					_ = w.Rollback()
				}
				_, _ = p.Checkpoint(ctx, CheckpointPassive)
			}
		})
	}

	time.Sleep(30 * time.Millisecond)
	for {
		err := p.Close()
		if err == nil || errors.Is(err, ErrClosed) {
			break
		}
		if !errors.Is(err, ErrTxActive) {
			t.Fatalf("unexpected Close err during race: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()

	// All entry points must now reject with ErrClosed (and Close() is idempotent nil).
	if err := p.Close(); err != nil {
		t.Fatalf("idempotent second Close = %v, want nil", err)
	}
	if _, err := p.BeginRead(); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginRead after Close = %v, want ErrClosed", err)
	}
	if err := p.View(ctx, func(*ReadTx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("View after Close = %v, want ErrClosed", err)
	}
	if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginWrite after Close = %v, want ErrClosed", err)
	}
	if _, err := p.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrClosed) {
		t.Fatalf("Checkpoint after Close = %v, want ErrClosed", err)
	}

	// Deterministic p.closing barrier test while Close() waits on writeSem.
	pClosing, err := Open(ctx, "closing_barrier.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open closing_barrier: %v", err)
	}
	pClosing.writeSem <- struct{}{}
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- pClosing.Close()
	}()
	// Wait until p.closing becomes true under stateMu.
	for {
		pClosing.stateMu.RLock()
		isClosing := pClosing.closing
		pClosing.stateMu.RUnlock()
		if isClosing {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
	if err := pClosing.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("concurrent Close while p.closing = %v, want ErrClosed", err)
	}
	if _, err := pClosing.BeginRead(); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginRead while p.closing = %v, want ErrClosed", err)
	}
	if _, err := pClosing.BeginWrite(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginWrite while p.closing = %v, want ErrClosed", err)
	}
	if _, err := pClosing.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrClosed) {
		t.Fatalf("Checkpoint while p.closing = %v, want ErrClosed", err)
	}
	if _, err := pClosing.VerifyFreeList(ctx, nil); err == nil {
		t.Fatalf("VerifyFreeList(nil) unexpectedly succeeded")
	}
	// Pass a dummy ReadTx to verify p.closing check in VerifyFreeList too.
	if _, err := pClosing.VerifyFreeList(ctx, &ReadTx{pager: pClosing}); !errors.Is(err, ErrClosed) {
		t.Fatalf("VerifyFreeList while p.closing = %v, want ErrClosed", err)
	}
	<-pClosing.writeSem
	if err := <-closeDone; err != nil {
		t.Fatalf("Close after writeSem release: %v", err)
	}
}

func TestCheckpointSimVFSPowerLossAndFaultMatrix(t *testing.T) {
	ctx := t.Context()
	sectors := []int{512, 4096}

	for _, sec := range sectors {
		for _, enc := range []bool{false, true} {
			var key []byte
			if enc {
				key = testKey(byte(sec))
			}

			fs := newTestSimFS(t, sec, simvfs.FaultConfig{})
			oracle := newOracleModel()
			p, err := Open(ctx, "ckpt_dst.db", Options{
				FS:                    fs,
				EncryptionKey:         key,
				CacheSizeBytes:        MinCacheFrames * page.PageSize,
				Durability:            DurabilityPowerLoss,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatalf("Open(sec=%d, enc=%v): %v", sec, enc, err)
			}
			if enc {
				oracle.minEncWrite = p.Stats().EncryptedPageWrites
			}

			// Commit 1, pin reader, commit 2, CheckpointPassive, CrashPowerLoss.
			tx1, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite tx1: %v", err)
			}
			for i := range 3 {
				w, err := tx1.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					t.Fatalf("AllocPage tx1: %v", err)
				}
				tag := uint64(1000 + i)
				writePatternPage(w, tag)
				oracle.pages[w.ID()] = tag
				oracle.totalPages++
				w.Release()
			}
			if err := tx1.Commit(ctx); err != nil {
				t.Fatalf("tx1.Commit: %v", err)
			}
			r1, err := p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead: %v", err)
			}
			tx2, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite tx2: %v", err)
			}
			w1, _ := tx2.WritePage(ctx, 1)
			writePatternPage(w1, 2001)
			oracle.pages[1] = 2001
			w1.Release()
			if err := tx2.Commit(ctx); err != nil {
				t.Fatalf("tx2.Commit: %v", err)
			}
			if _, err := p.Checkpoint(ctx, CheckpointPassive); err != nil {
				t.Fatalf("CheckpointPassive: %v", err)
			}
			_ = r1.Close()

			if enc {
				oracle.minEncWrite = p.Stats().EncryptedPageWrites
			}
			fsCrashed1, err := fs.CrashPowerLoss(uint64(sec+11), simvfs.DefaultCrashOptions())
			if err != nil {
				t.Fatalf("CrashPowerLoss stage 1: %v", err)
			}
			_ = p.Close()

			p2, err := Open(ctx, "ckpt_dst.db", Options{
				FS:                    fsCrashed1,
				EncryptionKey:         key,
				CacheSizeBytes:        MinCacheFrames * page.PageSize,
				Durability:            DurabilityPowerLoss,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatalf("Open after Stage 1 CrashPowerLoss (sec=%d, enc=%v): %v", sec, enc, err)
			}
			verifyModelParity(t, p2, oracle, enc)

			// CheckpointRestart WAL reset + CrashPowerLoss.
			if _, err := p2.Checkpoint(ctx, CheckpointRestart); err != nil {
				t.Fatalf("CheckpointRestart: %v", err)
			}
			if enc {
				oracle.minEncWrite = p2.Stats().EncryptedPageWrites
			}
			fsCrashed2, err := fsCrashed1.CrashPowerLoss(uint64(sec+29), simvfs.DefaultCrashOptions())
			if err != nil {
				t.Fatalf("CrashPowerLoss stage 2: %v", err)
			}
			_ = p2.Close()

			// Both ro and rw reopen must succeed with zero ErrWALMismatch and 100% parity.
			ro, err := Open(ctx, "ckpt_dst.db", Options{FS: fsCrashed2, ReadOnly: true, EncryptionKey: key})
			if err != nil {
				t.Fatalf("ro Open after Stage 2 CrashPowerLoss: %v", err)
			}
			verifyModelParity(t, ro, oracle, enc)
			_ = ro.Close()

			p3, err := Open(ctx, "ckpt_dst.db", Options{
				FS:                    fsCrashed2,
				EncryptionKey:         key,
				CacheSizeBytes:        MinCacheFrames * page.PageSize,
				Durability:            DurabilityPowerLoss,
				DisableAutoCheckpoint: true,
			})
			if err != nil {
				t.Fatalf("rw Open after Stage 2 CrashPowerLoss: %v", err)
			}
			verifyModelParity(t, p3, oracle, enc)
			_ = p3.Close()
		}
	}

	// Fault before Page 0 WriteAt during checkpoint (e.g. walFile.Sync failure) must not fence Pager.
	fsPreP0 := newTestSimFS(t, 512, simvfs.FaultConfig{})
	pPre, err := Open(ctx, "prep0.db", Options{
		FS:                    fsPreP0,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open prep0: %v", err)
	}
	_ = allocPages(t, pPre, 1)
	_ = fsPreP0.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 1})
	if _, err := pPre.Checkpoint(ctx, CheckpointPassive); err == nil || errors.Is(err, ErrPagerBroken) {
		t.Fatalf("pre-Page0 wal Sync fault err = %v, want non-broken transient err", err)
	}
	_ = fsPreP0.SetFaults(simvfs.FaultConfig{})
	if _, err := pPre.Checkpoint(ctx, CheckpointPassive); err != nil {
		t.Fatalf("CheckpointPassive retry after transient pre-Page0 fault: %v", err)
	}
	_ = pPre.Close()

	// Fault during Page 0 SyncFull during checkpoint must fence Pager with ErrPagerBroken.
	fsP0 := newTestSimFS(t, 512, simvfs.FaultConfig{})
	pP0, err := Open(ctx, "p0fault.db", Options{
		FS:                    fsP0,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open p0fault: %v", err)
	}
	_ = allocPages(t, pP0, 1)
	// Syncs during base flush with 1 dirty page: 1=walFile.Sync, 2=dbFile.Sync(data), 3=dbFile.Sync(Page0).
	_ = fsP0.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 3})
	if _, err := pP0.Checkpoint(ctx, CheckpointPassive); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("Page 0 Sync fault err = %v, want ErrPagerBroken", err)
	}
	_ = fsP0.SetFaults(simvfs.FaultConfig{})
	_ = pP0.Close()

	// Fault injection on WAL header write/truncate after Page 0 SyncFull:
	// Pager must fence with ErrPagerBroken, and reopening rw after crash must recover without ErrWALMismatch.
	fsFault := newTestSimFS(t, 512, simvfs.FaultConfig{})
	p, err := Open(ctx, "stage2fault.db", Options{
		FS:                    fsFault,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("Open fault: %v", err)
	}
	_ = allocPages(t, p, 2)
	// Fail the WAL Truncate during reset (after Page 0 WALGeneration=2 is already synced).
	_ = fsFault.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
	if _, err := p.Checkpoint(ctx, CheckpointRestart); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("Stage 2 Truncate fault err = %v, want ErrPagerBroken", err)
	}
	_ = fsFault.SetFaults(simvfs.FaultConfig{})
	_ = p.Close()

	// Reopen rw: Page 0 is at WALGeneration=2 while WAL header is still at WALGeneration=1 -> obsolete WAL reset.
	pRec, err := Open(ctx, "stage2fault.db", Options{
		FS:                    fsFault,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		t.Fatalf("reopen after Stage 2 Step 2b fault: %v", err)
	}
	defer func() { _ = pRec.Close() }()
	if err := pRec.View(ctx, func(r *ReadTx) error {
		if r.TotalPages() != 3 || r.Superblock().WALGeneration != 2 {
			t.Fatalf("recovered superblock = %+v", r.Superblock())
		}
		for id := page.ID(1); id <= 2; id++ {
			v, err := r.ReadPage(ctx, id)
			if err != nil {
				return err
			}
			assertPatternPage(t, v, id, uint64(id)*100+1)
			v.Release()
		}
		return nil
	}); err != nil {
		t.Fatalf("View after Stage 2 Step 2b recovery: %v", err)
	}
	_ = io.EOF
}

type walSyncHookFile struct {
	vfs.File
	onSync func()
}

func (f *walSyncHookFile) Sync(mode vfs.SyncMode) error {
	if f.onSync != nil {
		f.onSync()
	}
	return f.File.Sync(mode)
}

func TestEnforceMaxWALSize_RejectsStage2WhenBaseCkptMismatchesLatest(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMemFS()
	const walCap = WALHeaderSize + 2*walFrameStride
	p, err := Open(ctx, "mismatch.db", Options{
		FS:                    fs,
		CacheSizeBytes:        MinCacheFrames * page.PageSize,
		Durability:            DurabilityPowerLoss,
		DisableAutoCheckpoint: true,
		MaxWALSizeBytes:       walCap,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 1: %v", err)
	}
	for range 2 {
		pg, aerr := wtx.AllocPage(ctx, page.KindTableLeaf)
		if aerr != nil {
			t.Fatalf("AllocPage: %v", aerr)
		}
		writePatternPage(pg, 7)
		pg.Release()
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	var bumped atomic.Bool
	origWAL := p.walFile
	p.walFile = &walSyncHookFile{
		File: origWAL,
		onSync: func() {
			if bumped.CompareAndSwap(false, true) {
				p.stateMu.Lock()
				p.walIndex.latestCommittedLSN++
				p.stateMu.Unlock()
			}
		},
	}

	err = p.enforceMaxWALSize(ctx)
	p.stateMu.Lock()
	p.walIndex.latestCommittedLSN--
	p.stateMu.Unlock()
	if !errors.Is(err, ErrWALSizeLimitExceeded) {
		t.Fatalf(
			"enforceMaxWALSize with post-stage1 baseCkpt != latestCommitted = %v, want ErrWALSizeLimitExceeded",
			err,
		)
	}
	p.stateMu.RLock()
	walGen := p.walGen
	p.stateMu.RUnlock()
	if walGen != 1 || p.Stats().WALSizeBytes < walCap {
		t.Fatalf("WAL reset unexpectedly: gen=%d size=%d", walGen, p.Stats().WALSizeBytes)
	}
}
