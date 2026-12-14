package pager

import (
	"bytes"
	"context"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

//go:embed view.go
var embeddedPagerFS embed.FS

func testKey(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = seed + byte(i)*7
	}
	return k
}

func newTestSimFS(t *testing.T, sectorSize int, faults simvfs.FaultConfig) *simvfs.SimFS {
	t.Helper()
	fs, err := simvfs.New(simvfs.SimFSOptions{
		SectorSize: sectorSize,
		Faults:     faults,
	})
	if err != nil {
		t.Fatalf("simvfs.New failed: %v", err)
	}
	return fs
}

func writePatternPage(w WritablePage, tag uint64) {
	pl := w.Payload()
	binary.LittleEndian.PutUint64(pl[0:8], tag)
	binary.LittleEndian.PutUint64(pl[len(pl)-8:], ^tag)
	th := w.TypeHeader()
	binary.LittleEndian.PutUint64(th[0:8], uint64(w.ID()))
	binary.LittleEndian.PutUint64(th[8:16], tag)
}

func assertPatternPage(t *testing.T, v PageView, wantID page.ID, wantTag uint64) {
	t.Helper()
	if v.ID() != wantID {
		t.Fatalf("PageView.ID() = %d, want %d", v.ID(), wantID)
	}
	pl := v.Payload()
	got0 := binary.LittleEndian.Uint64(pl[0:8])
	gotEnd := binary.LittleEndian.Uint64(pl[len(pl)-8:])
	if got0 != wantTag || gotEnd != ^wantTag {
		t.Fatalf("page %d payload tag = (%x, %x), want (%x, %x)", wantID, got0, gotEnd, wantTag, ^wantTag)
	}
	th := v.TypeHeader()
	if binary.LittleEndian.Uint64(th[0:8]) != uint64(wantID) || binary.LittleEndian.Uint64(th[8:16]) != wantTag {
		t.Fatalf("page %d TypeHeader mismatch", wantID)
	}
}

func TestOpenOptionValidationAndNoCreate(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})

	cases := []struct {
		name   string
		dbPath string
		opts   Options
		want   error
	}{
		{
			name:   "empty path",
			dbPath: "",
			opts:   Options{FS: fs},
			want:   vfs.ErrInvalidOptions,
		},
		{
			name:   "ReadOnly and NoCreate",
			dbPath: "a.db",
			opts:   Options{FS: fs, ReadOnly: true, NoCreate: true},
			want:   vfs.ErrInvalidOptions,
		},
		{
			name:   "invalid durability",
			dbPath: "a.db",
			opts:   Options{FS: fs, Durability: DurabilityMode(99)},
			want:   vfs.ErrInvalidOptions,
		},
		{
			name:   "bad encryption key length",
			dbPath: "a.db",
			opts:   Options{FS: fs, EncryptionKey: []byte("short")},
			want:   page.ErrInvalidKey,
		},
		{
			name:   "non-zero reserve on plaintext",
			dbPath: "a.db",
			opts:   Options{FS: fs, ReservedBytes: 28},
			want:   page.ErrInvalidReserve,
		},
		{
			name:   "too small reserve on encrypted",
			dbPath: "a.db",
			opts:   Options{FS: fs, EncryptionKey: testKey(1), ReservedBytes: 27},
			want:   page.ErrInvalidReserve,
		},
		{
			name:   "too large reserve on encrypted",
			dbPath: "a.db",
			opts:   Options{FS: fs, EncryptionKey: testKey(1), ReservedBytes: 257},
			want:   page.ErrInvalidReserve,
		},
		{
			name:   "NoCreate missing db",
			dbPath: "missing.db",
			opts:   Options{FS: fs, NoCreate: true},
			want:   vfs.ErrNotExist,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Open(ctx, tc.dbPath, tc.opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Open err = %v, want %v", err, tc.want)
			}
			if p != nil {
				_ = p.Close()
			}
		})
	}

	// Pre-existing 0-byte DB with NoCreate: true must fail with ErrCorruptSuperblock.
	f, err := fs.Open("zero.db", vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("create zero.db: %v", err)
	}
	_ = f.Close()

	if _, err := Open(ctx, "zero.db", Options{FS: fs, NoCreate: true}); !errors.Is(err, page.ErrCorruptSuperblock) {
		t.Fatalf("NoCreate on 0-byte db err = %v, want ErrCorruptSuperblock", err)
	}
}

func TestOpenReaderAtAndReadOnlyFSAdapter(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(9)

	// Invalid OpenReaderAt inputs.
	if _, err := OpenReaderAt(nil, 8192, Options{}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("OpenReaderAt(nil) err = %v, want vfs.ErrInvalidOptions", err)
	}
	if _, err := OpenReaderAt(bytes.NewReader(nil), -1, Options{}); !errors.Is(err, vfs.ErrInvalidSize) {
		t.Fatalf("OpenReaderAt(size=-1) err = %v, want vfs.ErrInvalidSize", err)
	}
	if _, err := OpenReaderAt(
		bytes.NewReader(make([]byte, 8192)), 8192, Options{EncryptionKey: []byte("bad")},
	); !errors.Is(err, page.ErrInvalidKey) {
		t.Fatalf("OpenReaderAt(bad key) err = %v, want page.ErrInvalidKey", err)
	}
	if _, err := OpenReaderAt(
		bytes.NewReader(make([]byte, 100)), 100, Options{},
	); !errors.Is(err, page.ErrCorruptSuperblock) {
		t.Fatalf("OpenReaderAt(short) err = %v, want ErrCorruptSuperblock", err)
	}

	// Create an encrypted DB with 64-byte reserve and allocate 2 pages, then close.
	p, err := Open(ctx, "enc.db", Options{
		FS:            fs,
		EncryptionKey: key,
		ReservedBytes: 64,
		Durability:    DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("Open encrypted rw: %v", err)
	}
	if p.ReadOnly() || p.ReservedBytesPerPage() != 64 || p.UsableSize() != page.PageSize-64 {
		t.Fatalf(
			"unexpected pager geometry: ro=%v res=%d usable=%d",
			p.ReadOnly(), p.ReservedBytesPerPage(), p.UsableSize(),
		)
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	w1, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage: %v", err)
	}
	writePatternPage(w1, 0xCAFEBABE0001)
	w1.Release()
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Build a standalone base image for OpenReaderAt & fstest.MapFS (simulating checkpointed base DB file).
	sb, cipher, err := page.NewSuperblock(key, 64)
	if err != nil {
		t.Fatalf("NewSuperblock: %v", err)
	}
	sb.Meta.TotalPages = 2
	var rawImage [2 * page.PageSize]byte
	if err := sb.EncodeFull((*page.Buffer)(rawImage[:page.PageSize]), cipher); err != nil {
		t.Fatalf("EncodeFull: %v", err)
	}
	var pg1 page.Buffer
	_ = page.InitEnvelope(&pg1, sb.UsableSize(), page.KindTableLeaf, 0)
	binary.LittleEndian.PutUint64(pg1[page.EnvelopeSize:], 0x1122334455667788)
	if err := page.SealPage(
		(*page.Buffer)(rawImage[page.PageSize:]), &pg1, 1, sb.DBSalt, sb.UsableSize(), cipher,
	); err != nil {
		t.Fatalf("SealPage: %v", err)
	}

	// Size smaller than TotalPages*PageSize must fail.
	if _, err := OpenReaderAt(
		bytes.NewReader(rawImage[:page.PageSize]), page.PageSize, Options{EncryptionKey: key},
	); !errors.Is(err, page.ErrCorruptSuperblock) {
		t.Fatalf("OpenReaderAt truncated TotalPages err = %v, want ErrCorruptSuperblock", err)
	}

	rp, err := OpenReaderAt(bytes.NewReader(rawImage[:]), int64(len(rawImage)), Options{EncryptionKey: key})
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	defer func() { _ = rp.Close() }()
	if !rp.ReadOnly() || rp.Stats().WALSizeBytes != 0 {
		t.Fatalf("expected ReadOnly with WALSizeBytes == 0, got ro=%v wal=%d", rp.ReadOnly(), rp.Stats().WALSizeBytes)
	}
	if _, err := rp.BeginWrite(ctx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("OpenReaderAt BeginWrite err = %v, want ErrReadOnly", err)
	}
	if err := rp.View(ctx, func(rtx *ReadTx) error {
		v, err := rtx.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		defer v.Release()
		if got := binary.LittleEndian.Uint64(v.Payload()[:8]); got != 0x1122334455667788 {
			t.Fatalf("ReadPage payload = %x, want 0x1122334455667788", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("OpenReaderAt View: %v", err)
	}

	// Also verify vfs.FromFS(fstest.MapFS) with ReadOnly open (missing -wal, zero writes).
	mfs := vfs.FromFS(fstest.MapFS{
		"ro.db": &fstest.MapFile{Data: rawImage[:]},
	})
	fp, err := Open(ctx, "ro.db", Options{FS: mfs, ReadOnly: true, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open FSAdapter ReadOnly: %v", err)
	}
	defer func() { _ = fp.Close() }()
	if err := fp.View(ctx, func(rtx *ReadTx) error {
		v, err := rtx.ReadPage(ctx, 1)
		if err != nil {
			return err
		}
		v.Release()
		return nil
	}); err != nil {
		t.Fatalf("FSAdapter View: %v", err)
	}

	// Verify embed.FS wrapped with vfs.FromFS rejects non-DB without writes.
	if _, err := Open(ctx, "view.go", Options{FS: vfs.FromFS(embeddedPagerFS), ReadOnly: true}); err == nil {
		t.Fatalf("expected error opening non-DB embed.FS file")
	}

	// Verify OpenReaderAt with io.ReaderAt from an embedded file fails with ErrCorruptSuperblock / ErrInvalidMagic.
	ef, err := embeddedPagerFS.Open("view.go")
	if err != nil {
		t.Fatalf("embeddedPagerFS.Open: %v", err)
	}
	defer func() { _ = ef.Close() }()
	if ra, ok := ef.(io.ReaderAt); ok {
		efi, _ := ef.Stat()
		if _, err := OpenReaderAt(ra, efi.Size(), Options{}); err == nil {
			t.Fatalf("expected error opening non-DB io.ReaderAt")
		}
	}
}

func TestOpenExclusiveCleanupMediaBarrierAndLockErrors(t *testing.T) {
	ctx := t.Context()

	// 1. Unconditional media barrier on rw Open (even on reopen after CrashProcess).
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	if _, err := Open(ctx, "sub/test.db", Options{FS: fs, Durability: DurabilityPowerLoss}); err != nil {
		if !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("expected ErrNotExist for missing parent dir, got %v", err)
		}
	}
	if err := fs.MkdirAll("sub"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := fs.SyncDir("."); err != nil {
		t.Fatalf("SyncDir root: %v", err)
	}
	fs.ResetMetrics()

	p, err := Open(ctx, "sub/test.db", Options{FS: fs, Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	m := fs.Metrics()
	if m.SyncFull < 2 || m.SyncDir < 1 {
		t.Fatalf("expected SyncFull >= 2 and SyncDir >= 1 on rw Open, got %+v", m)
	}

	// Second rw Open on same file fails with actionable ErrLocked.
	_, err = Open(ctx, "sub/test.db", Options{FS: fs})
	if !errors.Is(err, vfs.ErrLocked) || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("contended rw Open err = %v, want wrapped vfs.ErrLocked with lock diagnostics", err)
	}
	// Contended ro Open against rw also fails with ErrLocked.
	_, err = Open(ctx, "sub/test.db", Options{FS: fs, ReadOnly: true})
	if !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("contended ro Open against rw err = %v, want vfs.ErrLocked", err)
	}
	_ = p.Close()

	// Multiple concurrent ro Opens succeed (LockShared).
	ro1, err := Open(ctx, "sub/test.db", Options{FS: fs, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro1 Open: %v", err)
	}
	ro2, err := Open(ctx, "sub/test.db", Options{FS: fs, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro2 Open: %v", err)
	}
	if _, err := Open(ctx, "sub/test.db", Options{FS: fs}); !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("rw Open against ro readers err = %v, want vfs.ErrLocked", err)
	}
	_ = ro1.Close()
	_ = ro2.Close()

	// Simulate CrashProcess and verify reopen STILL issues SyncFull + SyncDir.
	crashed := fs.CrashProcess()
	crashed.ResetMetrics()
	p2, err := Open(ctx, "sub/test.db", Options{FS: crashed, Durability: DurabilityPowerLoss})
	if err != nil {
		t.Fatalf("reopen after CrashProcess: %v", err)
	}
	m2 := crashed.Metrics()
	if m2.SyncFull < 2 || m2.SyncDir < 1 {
		t.Fatalf("reopen rw Open must issue unconditional SyncFull+SyncDir, got %+v", m2)
	}
	_ = p2.Close()

	// 2. Failed rw Open cleanup removes newly created DB and WAL files.
	failFS := newTestSimFS(t, 4096, simvfs.FaultConfig{FailAfterWrites: 2}) // fail when writing WAL header
	if _, err := Open(ctx, "fail.db", Options{FS: failFS}); err == nil {
		t.Fatalf("expected Open to fail on 2nd write")
	}
	if _, err := failFS.Stat("fail.db"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("created fail.db should be removed on failed Open, Stat err = %v", err)
	}
	if _, err := failFS.Stat("fail.db-wal"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("created fail.db-wal should be removed on failed Open, Stat err = %v", err)
	}

	// 3. Pre-existing 0-byte DB initialized then failing later must truncate back to 0 and NOT remove DB.
	preFS := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	zf, err := preFS.Open("prezero.db", vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("create prezero.db: %v", err)
	}
	_ = zf.Close()
	_ = preFS.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 1})
	if _, err := Open(ctx, "prezero.db", Options{FS: preFS}); err == nil {
		t.Fatalf("expected Open to fail on sync fault")
	}
	fi, err := preFS.Stat("prezero.db")
	if err != nil {
		t.Fatalf("pre-existing prezero.db must not be removed: %v", err)
	}
	if fi.Size() != 0 {
		t.Fatalf("pre-existing 0-byte prezero.db size = %d after failed Open, want 0", fi.Size())
	}
	if _, err := preFS.Stat("prezero.db-wal"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("newly created prezero.db-wal must be removed on failed Open, Stat err = %v", err)
	}

	// 4. OSFS real filesystem open/close check.
	osDir := t.TempDir()
	osDB := filepath.Join(osDir, "real.db")
	op, err := Open(ctx, osDB, Options{Durability: DurabilityOSCrash})
	if err != nil {
		t.Fatalf("OSFS Open: %v", err)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("OSFS Close: %v", err)
	}
}

func TestReadTxWriteTxLifecycleSavepointsAndBrokenFencing(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "life.db", Options{FS: fs, CacheSizeBytes: MinCacheFrames * page.PageSize})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// ReadTx unmanaged close is idempotent; View-managed Close returns ErrTxClosed without double decrement.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if p.Stats().ActiveReaders != 1 {
		t.Fatalf("ActiveReaders = %d, want 1", p.Stats().ActiveReaders)
	}
	if err := p.Close(); !errors.Is(err, ErrTxActive) {
		t.Fatalf("Close with active ReadTx err = %v, want ErrTxActive", err)
	}
	if err := rtx.Close(); err != nil {
		t.Fatalf("ReadTx.Close: %v", err)
	}
	if err := rtx.Close(); err != nil {
		t.Fatalf("second ReadTx.Close: %v", err)
	}
	if p.Stats().ActiveReaders != 0 {
		t.Fatalf("ActiveReaders = %d, want 0", p.Stats().ActiveReaders)
	}

	if err := p.View(ctx, func(tx *ReadTx) error {
		if err := tx.Close(); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("managed ReadTx.Close err = %v, want ErrTxClosed", err)
		}
		if p.Stats().ActiveReaders != 1 {
			t.Fatalf("ActiveReaders inside View = %d, want 1", p.Stats().ActiveReaders)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
	if p.Stats().ActiveReaders != 0 {
		t.Fatalf("ActiveReaders after View = %d, want 0", p.Stats().ActiveReaders)
	}

	// Empty WriteTx Commit fast-path performs zero WAL writes/syncs.
	fs.ResetMetrics()
	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if wtx.TxID() != 1 {
		t.Fatalf("TxID = %d, want 1", wtx.TxID())
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("empty Commit: %v", err)
	}
	if m := fs.Metrics(); m.Writes != 0 || m.SyncOS != 0 || m.SyncFull != 0 {
		t.Fatalf("empty Commit performed I/O: %+v", m)
	}

	// Context cancellation while BeginWrite is waiting on writeSem.
	w1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite w1: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.BeginWrite(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BeginWrite err = %v, want context.Canceled", err)
	}

	// Allocate 2 pages, test SetSchemaMeta, OnCommit, and nested duplicate savepoints.
	var commitOrder []string
	w1.OnCommit(func() { commitOrder = append(commitOrder, "base") })

	p1, err := w1.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage 1: %v", err)
	}
	writePatternPage(p1, 100)
	p1.Release()

	if err := w1.Savepoint(ctx, "dup"); err != nil {
		t.Fatalf("Savepoint dup#1: %v", err)
	}
	w1.OnCommit(func() { commitOrder = append(commitOrder, "mid") })
	if err := w1.SetSchemaMeta(ctx, 1, 7); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}
	p2, err := w1.AllocPage(ctx, page.KindIndexLeaf)
	if err != nil {
		t.Fatalf("AllocPage 2: %v", err)
	}
	writePatternPage(p2, 200)

	// Pinned pages block Commit / Savepoint / RollbackTo.
	if err := w1.Savepoint(ctx, "pinned"); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("Savepoint with pin err = %v, want ErrPinnedPages", err)
	}
	if err := w1.RollbackTo(ctx, "dup"); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("RollbackTo with pin err = %v, want ErrPinnedPages", err)
	}
	if err := w1.Commit(ctx); !errors.Is(err, ErrPinnedPages) {
		t.Fatalf("Commit with pin err = %v, want ErrPinnedPages", err)
	}
	p2.Release()

	if err := w1.Savepoint(ctx, "dup"); err != nil {
		t.Fatalf("Savepoint dup#2: %v", err)
	}
	w1.OnCommit(func() { commitOrder = append(commitOrder, "top") })
	wp1, err := w1.WritePage(ctx, 1)
	if err != nil {
		t.Fatalf("WritePage 1 after dup#2: %v", err)
	}
	writePatternPage(wp1, 999)
	wp1.Release()

	// RollbackTo("dup") must match dup#2 (most recent), reverting wp1=999 back to 100 while keeping p2 and SchemaMeta!
	if err := w1.RollbackTo(ctx, "dup"); err != nil {
		t.Fatalf("RollbackTo dup#2: %v", err)
	}
	if w1.TotalPages() != 3 || w1.Superblock().SchemaRootPageID != 1 || w1.Superblock().SchemaEpoch != 7 {
		t.Fatalf("unexpected meta after RollbackTo dup#2: %+v", w1.Superblock())
	}
	rv1, err := w1.ReadPage(ctx, 1)
	if err != nil {
		t.Fatalf("ReadPage 1: %v", err)
	}
	assertPatternPage(t, rv1, 1, 100)
	rv1.Release()

	// ReleaseSavepoint("dup") pops dup#2 (leaving dup#1 active!).
	if err := w1.ReleaseSavepoint("dup"); err != nil {
		t.Fatalf("ReleaseSavepoint dup#2: %v", err)
	}
	if err := w1.RollbackTo(ctx, "dup"); err != nil {
		t.Fatalf("RollbackTo dup#1: %v", err)
	}
	if w1.TotalPages() != 2 || w1.Superblock().SchemaRootPageID != 0 || w1.Superblock().SchemaEpoch != 0 {
		t.Fatalf("unexpected meta after RollbackTo dup#1: %+v", w1.Superblock())
	}
	if err := w1.RollbackTo(ctx, "missing"); !errors.Is(err, ErrNoSuchSavepoint) {
		t.Fatalf("RollbackTo missing err = %v, want ErrNoSuchSavepoint", err)
	}
	if err := w1.ReleaseSavepoint("missing"); !errors.Is(err, ErrNoSuchSavepoint) {
		t.Fatalf("ReleaseSavepoint missing err = %v, want ErrNoSuchSavepoint", err)
	}

	// FreePage bounds check.
	if err := w1.FreePage(ctx, 0); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("FreePage(0) err = %v, want ErrInvalidPageID", err)
	}
	if err := w1.FreePage(ctx, 1); err != nil {
		t.Fatalf("FreePage(1) err = %v, want nil", err)
	}

	if err := w1.Commit(ctx); err != nil {
		t.Fatalf("Commit w1: %v", err)
	}
	if len(commitOrder) != 1 || commitOrder[0] != "base" {
		t.Fatalf("commitOrder = %v, want [base]", commitOrder)
	}
	if err := w1.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after Commit err = %v, want ErrTxClosed", err)
	}

	// Post-commit Sync failure fences ErrPagerBroken, does NOT publish, and allows deferred Rollback().
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterSyncs: 1})
	w2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite w2: %v", err)
	}
	wp, err := w2.WritePage(ctx, 1)
	if err != nil {
		t.Fatalf("WritePage 1 in w2: %v", err)
	}
	writePatternPage(wp, 777)
	wp.Release()

	// Temporarily set DurabilityOSCrash so Commit calls Sync.
	p.durability = DurabilityOSCrash
	err = w2.Commit(ctx)
	if !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("Commit on Sync failure err = %v, want ErrPagerBroken", err)
	}
	// Deferred Rollback after Commit failure is idempotent nil.
	if err := w2.Rollback(); err != nil {
		t.Fatalf("deferred Rollback after broken Commit err = %v, want nil", err)
	}
	// New operations are fenced with ErrPagerBroken.
	if _, err := p.BeginRead(); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("BeginRead after broken err = %v, want ErrPagerBroken", err)
	}
	if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("BeginWrite after broken err = %v, want ErrPagerBroken", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	if err := p.Close(); err != nil {
		t.Fatalf("Close after broken: %v", err)
	}
}

func TestSWMRConcurrentReadersAndBoundedWALSlotReuse(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(42)

	// 32-frame pool (256 KiB).
	p, err := Open(ctx, "swmr.db", Options{
		FS:             fs,
		EncryptionKey:  key,
		CacheSizeBytes: 32 * page.PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Seed 128 pages in Tx 1.
	const numPages = 128
	tx1, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite seed: %v", err)
	}
	for i := range numPages {
		w, err := tx1.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			t.Fatalf("AllocPage %d: %v", i, err)
		}
		writePatternPage(w, uint64(i+1))
		w.Release()
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("Commit seed: %v", err)
	}

	// Start concurrent ReadTx goroutines continuously reading cold/hot pages at Snapshot 1.
	stopReaders := make(chan struct{})
	var readerErr atomic.Value
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			iter := 0
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				err := p.View(ctx, func(rtx *ReadTx) error {
					id := page.ID(1 + ((gid*31 + iter) % numPages))
					v, err := rtx.ReadPage(ctx, id)
					if err != nil {
						return err
					}
					defer v.Release()
					tag := binary.LittleEndian.Uint64(v.Payload()[:8])
					// Either initial tag (id) or updated tag (> 1000 && %numPages matches).
					if tag != uint64(id) && tag < 1000 {
						return fmt.Errorf("unexpected tag %d for page %d", tag, id)
					}
					return nil
				})
				if err != nil {
					readerErr.CompareAndSwap(nil, err)
					return
				}
				iter++
			}
		}(g)
	}

	// Perform 4,000 mutations across 128 unique pages in a SINGLE WriteTx under a 32-frame pool!
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 4000: %v", err)
	}
	const totalMutations = 4000
	for m := range totalMutations {
		id := page.ID(1 + (m % numPages))
		w, err := tx2.WritePage(ctx, id)
		if err != nil {
			t.Fatalf("WritePage(%d) mut %d: %v", id, m, err)
		}
		writePatternPage(w, uint64(1000+m))
		w.Release()
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 4000: %v", err)
	}

	close(stopReaders)
	wg.Wait()
	if v := readerErr.Load(); v != nil {
		t.Fatalf("concurrent ReadTx failed: %v", v)
	}

	st := p.Stats()
	if st.PinnedFrames != 0 {
		t.Fatalf("PinnedFrames = %d, want 0", st.PinnedFrames)
	}
	if st.InPlaceSlotReuses == 0 {
		t.Fatalf("expected InPlaceSlotReuses > 0, got 0")
	}
	// Tx1 wrote 128 pages + FrameCommit; Tx2 wrote at most 128 unique pages (reused in place!) + FrameCommit.
	maxExpectedWAL := int64(WALHeaderSize + 2*(numPages*(WALFrameHeaderSize+page.PageSize)+WALFrameHeaderSize))
	if st.WALSizeBytes > maxExpectedWAL {
		t.Fatalf("WALSizeBytes = %d exceeded bounded limit %d", st.WALSizeBytes, maxExpectedWAL)
	}
}

func TestEncryptedKeyRotationBudgetAndCounterGuards(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	key := testKey(77)

	p, err := Open(ctx, "budget.db", Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Exhaust 2^32 write budget via AdvanceWrites.
	p.cipher.AdvanceWrites(page.MaxEncryptedPageWrites)
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	for range 15 {
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			if errors.Is(err, page.ErrKeyRotationRequired) {
				if rbErr := tx.Rollback(); rbErr != nil {
					t.Fatalf("Rollback on ErrKeyRotationRequired: %v", rbErr)
				}
				return
			}
			t.Fatalf("unexpected AllocPage err = %v", err)
		}
		w.Release()
	}
	err = tx.Commit(ctx)
	if !errors.Is(err, page.ErrKeyRotationRequired) {
		t.Fatalf("Commit at exhausted budget err = %v, want ErrKeyRotationRequired", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after Commit failure: %v", err)
	}

	// Verify nextTxID == math.MaxUint64 returns ErrCounterExhausted.
	p.stateMu.Lock()
	p.nextTxID = math.MaxUint64
	p.stateMu.Unlock()
	if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrCounterExhausted) {
		t.Fatalf("BeginWrite at MaxUint64 TxID err = %v, want ErrCounterExhausted", err)
	}
}

func TestPagerEdgeErrorsContextAndTruncateFaults(t *testing.T) {
	ctx := t.Context()
	key := testKey(21)

	// Open with canceled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(cctx, "c.db", Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceled) err = %v, want context.Canceled", err)
	}

	fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
	p, err := Open(ctx, "edge.db", Options{
		FS:            fs,
		EncryptionKey: key,
		ReservedBytes: 32,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// ReadTx getters & closed error.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if rtx.PinnedCount() != 0 || rtx.UsableSize() != page.PageSize-32 || rtx.TotalPages() != 1 {
		t.Fatalf(
			"unexpected ReadTx getters: pins=%d usable=%d total=%d",
			rtx.PinnedCount(), rtx.UsableSize(), rtx.TotalPages(),
		)
	}
	_ = rtx.Close()
	if _, err := rtx.ReadPage(ctx, 1); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("ReadPage after ReadTx.Close err = %v, want ErrTxClosed", err)
	}
	if err := p.View(cctx, func(*ReadTx) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("View(canceled) err = %v, want context.Canceled", err)
	}
	if err := p.View(ctx, nil); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("View(nil) err = %v, want ErrInvalidOptions", err)
	}

	// WriteTx bounds, UsableSize, canceled Commit unwind, and ErrTxClosed checks.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if tx.UsableSize() != page.PageSize-32 {
		t.Fatalf("WriteTx.UsableSize = %d", tx.UsableSize())
	}
	if err := tx.SetSchemaMeta(ctx, 1, 0); !errors.Is(err, ErrInvalidPageID) {
		t.Fatalf("SetSchemaMeta out-of-bounds err = %v, want ErrInvalidPageID", err)
	}
	if err := tx.SetSchemaMeta(ctx, 0, math.MaxUint64); !errors.Is(err, ErrCounterExhausted) {
		t.Fatalf("SetSchemaMeta MaxUint64 err = %v, want ErrCounterExhausted", err)
	}
	w1, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage: %v", err)
	}
	writePatternPage(w1, 111)
	w1.Release()
	if err := tx.Commit(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit(canceled) err = %v, want context.Canceled", err)
	}
	// After canceled Commit unwind, tx is txRolledBack -> subsequent ops return ErrTxClosed.
	if _, err := tx.ReadPage(ctx, 1); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("ReadPage after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if _, err := tx.WritePage(ctx, 1); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("WritePage after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if _, err := tx.AllocPage(ctx, page.KindTableLeaf); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("AllocPage after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.FreePage(ctx, 1); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("FreePage after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.SetSchemaMeta(ctx, 0, 1); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("SetSchemaMeta after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.Savepoint(ctx, "s"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Savepoint after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.RollbackTo(ctx, "s"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("RollbackTo after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.ReleaseSavepoint("s"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("ReleaseSavepoint after rolled back Commit err = %v, want ErrTxClosed", err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Commit after rolled back Commit err = %v, want ErrTxClosed", err)
	}

	// Verify RollbackTo Truncate failure fences ErrPagerBroken.
	tx2, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx2: %v", err)
	}
	if err := tx2.Savepoint(ctx, "sp"); err != nil {
		t.Fatalf("Savepoint sp: %v", err)
	}
	w2, err := tx2.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage tx2: %v", err)
	}
	writePatternPage(w2, 222)
	w2.Release()
	if err := tx2.Savepoint(ctx, "sp2"); err != nil {
		t.Fatalf("Savepoint sp2: %v", err)
	}
	if err := p.pool.flushAllDirty(ctx, tx2.id); err != nil {
		t.Fatalf("flushAllDirty tx2: %v", err)
	}
	if err := tx2.flushWALBuffer(); err != nil {
		t.Fatalf("flushWALBuffer tx2: %v", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
	if err := tx2.RollbackTo(ctx, "sp"); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("RollbackTo on Truncate fault err = %v, want ErrPagerBroken", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	if err := p.Close(); err != nil {
		t.Fatalf("Close broken pager: %v", err)
	}
	// Idempotent second Close & ErrClosed checks.
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := p.BeginRead(); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginRead after Close err = %v, want ErrClosed", err)
	}
	if _, err := p.BeginWrite(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginWrite after Close err = %v, want ErrClosed", err)
	}

	// Reopening existing encrypted DB with mismatched ReservedBytes -> ErrInvalidReserve.
	if _, err := Open(
		ctx, "edge.db", Options{FS: fs, EncryptionKey: key, ReservedBytes: 64},
	); !errors.Is(err, page.ErrInvalidReserve) {
		t.Fatalf("mismatched ReservedBytes err = %v, want ErrInvalidReserve", err)
	}
	if _, err := Open(
		ctx, "edge.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key, ReservedBytes: 64},
	); !errors.Is(err, page.ErrInvalidReserve) {
		t.Fatalf("ro mismatched ReservedBytes err = %v, want ErrInvalidReserve", err)
	}

	// Also verify Rollback Truncate fault fences ErrPagerBroken.
	p2, err := Open(ctx, "edge.db", Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("reopen edge.db: %v", err)
	}
	tx3, err := p2.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite tx3: %v", err)
	}
	w3, err := tx3.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage tx3: %v", err)
	}
	w3.Release()
	if err := tx3.Savepoint(ctx, "flushed"); err != nil {
		t.Fatalf("Savepoint flushed: %v", err)
	}
	if err := p2.pool.flushAllDirty(ctx, tx3.id); err != nil {
		t.Fatalf("flushAllDirty tx3: %v", err)
	}
	if err := tx3.flushWALBuffer(); err != nil {
		t.Fatalf("flushWALBuffer tx3: %v", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{FailAfterTruncates: 1})
	if err := tx3.Rollback(); !errors.Is(err, ErrPagerBroken) {
		t.Fatalf("Rollback on Truncate fault err = %v, want ErrPagerBroken", err)
	}
	_ = fs.SetFaults(simvfs.FaultConfig{})
	_ = p2.Close()
}

func TestParseDurabilityMode(t *testing.T) {
	cases := []struct {
		in      string
		want    DurabilityMode
		wantErr bool
	}{
		{"process-crash", DurabilityProcessCrash, false},
		{"os-crash", DurabilityOSCrash, false},
		{"power-loss", DurabilityPowerLoss, false},
		{"  OS-Crash ", DurabilityOSCrash, false},
		{"sync", 0, true},
		{"", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseDurabilityMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseDurabilityMode(%q) err = %v, wantErr = %v", tc.in, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("ParseDurabilityMode(%q) = %v, want %v", tc.in, got, tc.want)
		}
		if tc.wantErr && !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("ParseDurabilityMode(%q) err = %v, want vfs.ErrInvalidOptions", tc.in, err)
		}
	}
}
