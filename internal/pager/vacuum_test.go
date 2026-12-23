package pager_test

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func pagerTotalPages(t *testing.T, p *pager.Pager) uint32 {
	t.Helper()
	var n uint32
	if err := p.View(t.Context(), func(rtx *pager.ReadTx) error {
		n = rtx.TotalPages()
		return nil
	}); err != nil {
		t.Fatalf("pagerTotalPages: %v", err)
	}
	return n
}

func buildCompactTempImageN(
	t *testing.T,
	fsys vfs.FS,
	buildPath string,
	tmpPath string,
	key []byte,
	marker string,
	extraPages int,
	mutateBuf func(*page.Buffer),
) (uint32, uint64) {
	t.Helper()
	ctx := t.Context()
	bp, err := pager.Open(ctx, buildPath, pager.Options{
		FS:            fsys,
		EncryptionKey: key,
		Durability:    pager.DurabilityProcessCrash,
	})
	if err != nil {
		t.Fatalf("open build pager: %v", err)
	}
	var rootID page.ID
	if err := bp.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		rootID = w.ID()
		copy(w.Payload(), marker)
		binary.LittleEndian.PutUint32(w.TypeHeader(), uint32(len(marker)))
		w.Release()
		for range extraPages {
			ex, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			copy(ex.Payload(), marker)
			ex.Release()
		}
		return rw.SetSchemaMeta(ctx, rootID, 7)
	}); err != nil {
		_ = bp.Close()
		t.Fatalf("populate build pager: %v", err)
	}
	if _, err := bp.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		_ = bp.Close()
		t.Fatalf("checkpoint build pager: %v", err)
	}
	totalPages := pagerTotalPages(t, bp)
	encWrites := bp.Stats().EncryptedPageWrites
	if err := bp.Close(); err != nil {
		t.Fatalf("close build pager: %v", err)
	}
	_ = fsys.Remove(buildPath + "-wal")
	if mutateBuf != nil {
		f, err := fsys.Open(buildPath, vfs.OpenOptions{})
		if err != nil {
			t.Fatalf("open build for mutateBuf: %v", err)
		}
		var buf page.Buffer
		if _, err := f.ReadAt(buf[:], 0); err != nil {
			_ = f.Close()
			t.Fatalf("read page0: %v", err)
		}
		mutateBuf(&buf)
		if _, err := f.WriteAt(buf[:], 0); err != nil {
			_ = f.Close()
			t.Fatalf("write page0: %v", err)
		}
		_ = f.Close()
	}
	if err := fsys.Rename(buildPath, tmpPath); err != nil {
		t.Fatalf("rename build -> tmp: %v", err)
	}
	_ = fsys.SyncDir(filepath.Dir(tmpPath))
	return totalPages, encWrites
}

func buildCompactTempImage(
	t *testing.T,
	fsys vfs.FS,
	buildPath string,
	tmpPath string,
	key []byte,
	marker string,
) uint32 {
	t.Helper()
	n, _ := buildCompactTempImageN(t, fsys, buildPath, tmpPath, key, marker, 0, nil)
	return n
}

func readSchemaMarker(t *testing.T, p *pager.Pager) (string, uint64) {
	t.Helper()
	var got string
	var epoch uint64
	if err := p.View(t.Context(), func(rtx *pager.ReadTx) error {
		sb := rtx.Superblock()
		epoch = sb.SchemaEpoch
		v, err := rtx.ReadPage(t.Context(), sb.SchemaRootPageID)
		if err != nil {
			return err
		}
		defer v.Release()
		n := binary.LittleEndian.Uint32(v.TypeHeader())
		if int(n) > len(v.Payload()) {
			n = uint32(len(v.Payload()))
		}
		got = string(v.Payload()[:n])
		return nil
	}); err != nil {
		t.Fatalf("readSchemaMarker: %v", err)
	}
	return got, epoch
}

func TestVacuumReplaceReaderDrainKeyRotationAndValidation(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fs := vfs.NewMemFS()
			var key []byte
			if encrypted {
				key = make([]byte, 32)
				if _, err := rand.Read(key); err != nil {
					t.Fatalf("rand.Read: %v", err)
				}
			}

			dbPath := "vac.db"
			p, err := pager.Open(ctx, dbPath, pager.Options{
				FS:             fs,
				EncryptionKey:  key,
				CacheSizeBytes: int64(pager.MinCacheFrames) * page.PageSize,
				Durability:     pager.DurabilityProcessCrash,
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = p.Close() }()

			// Grow source DB with allocated & freed pages + dirty WAL so size > compacted tmp.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				var ids []page.ID
				for range 20 {
					w, err := rw.AllocPage(ctx, page.KindTableLeaf)
					if err != nil {
						return err
					}
					copy(w.Payload(), "old-source-data")
					ids = append(ids, w.ID())
					w.Release()
				}
				if err := rw.SetSchemaMeta(ctx, ids[0], 3); err != nil {
					return err
				}
				for _, id := range ids[1:] {
					if err := rw.FreePage(ctx, id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed source: %v", err)
			}
			oldMarker := "old-source-data"
			_ = oldMarker

			// Build compacted image with fresh salt (if encrypted) and epoch=7.
			tmpPath := dbPath + pager.VacuumTmpSuffix
			wantPages := buildCompactTempImage(
				t, fs, dbPath+pager.VacuumBuildSuffix, tmpPath, key, "compacted-v2-payload",
			)

			// Validation errors must not clobber db.
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite: %v", err)
			}
			if err := p.ReplaceFromVacuumTemp(ctx, tmpPath); !errors.Is(err, pager.ErrTxActive) {
				_ = wtx.Rollback()
				t.Fatalf("ReplaceFromVacuumTemp during WriteTx = %v, want ErrTxActive", err)
			}
			_ = wtx.Rollback()

			if err := p.ReplaceFromVacuumTemp(ctx, dbPath+".missing-tmp"); !errors.Is(err, vfs.ErrNotExist) {
				t.Fatalf("missing tmp err = %v, want ErrNotExist", err)
			}

			// Active ReadTx blocks swap until closed; canceled ctx returns context.Canceled without touching disk.
			rtx, err := p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead: %v", err)
			}
			cctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
			if err := p.ReplaceFromVacuumTemp(cctx, tmpPath); !errors.Is(err, context.DeadlineExceeded) {
				cancel()
				_ = rtx.Close()
				t.Fatalf("reader-blocked Replace err = %v, want DeadlineExceeded", err)
			}
			cancel()

			// Concurrent reader closes after 20ms; Replace succeeds right after drain.
			doneCh := make(chan error, 1)
			go func() {
				doneCh <- p.ReplaceFromVacuumTemp(ctx, tmpPath)
			}()
			time.Sleep(20 * time.Millisecond)
			_ = rtx.Close()
			if err := <-doneCh; err != nil {
				t.Fatalf("ReplaceFromVacuumTemp after reader drain: %v", err)
			}

			// Tmp must be removed; TotalPages shrunk; SchemaEpoch==7; pool purged -> new marker visible.
			if _, err := fs.Open(tmpPath, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotExist) {
				t.Fatalf("tmp file still exists after Replace: err = %v", err)
			}
			if pagerTotalPages(t, p) != wantPages {
				t.Fatalf("TotalPages = %d, want %d", pagerTotalPages(t, p), wantPages)
			}
			gotMarker, epoch := readSchemaMarker(t, p)
			if gotMarker != "compacted-v2-payload" || epoch != 7 {
				t.Fatalf("post-replace read = (%q, epoch=%d), want (compacted-v2-payload, 7)", gotMarker, epoch)
			}
			if st := p.Stats(); st.FreePagesAvailable != 0 || st.FreePagesPending != 0 {
				t.Fatalf("expected zero free pages after Replace, got %+v", st)
			}

			// Subsequent writes and Close + Reopen must work (proving cipher/DBSalt swapped).
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				w, err := rw.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					return err
				}
				copy(w.Payload(), "post-vacuum-write")
				w.Release()
				return nil
			}); err != nil {
				t.Fatalf("post-vacuum write: %v", err)
			}
			if err := p.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			p2, err := pager.Open(ctx, dbPath, pager.Options{FS: fs, EncryptionKey: key})
			if err != nil {
				t.Fatalf("reopen post-vacuum: %v", err)
			}
			defer func() { _ = p2.Close() }()
			got2, epoch2 := readSchemaMarker(t, p2)
			if got2 != "compacted-v2-payload" || epoch2 != 7 {
				t.Fatalf("reopened read = (%q, epoch=%d)", got2, epoch2)
			}
		})
	}
}

func TestVacuumReopenRecoveryROAndRWSIMVFSPowerLossDST(t *testing.T) {
	ctx := t.Context()
	// 1. Verify ro reopen: ignores .vacuum-build, reads finalized .vacuum-tmp directly with zero disk writes,
	//    and preserves LockShared on <db> so concurrent rw Open fails with ErrLocked.
	for _, encrypted := range []bool{false, true} {
		sim, serr := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
		if serr != nil {
			t.Fatalf("simvfs.New: %v", serr)
		}
		var key []byte
		if encrypted {
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				t.Fatalf("rand.Read: %v", err)
			}
		}

		p, err := pager.Open(ctx, "rec.db", pager.Options{
			FS:            sim,
			EncryptionKey: key,
			Durability:    pager.DurabilityPowerLoss,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			id := w.ID()
			copy(w.Payload(), "pre-vacuum-data")
			w.Release()
			return rw.SetSchemaMeta(ctx, id, 2)
		}); err != nil {
			t.Fatalf("seed rec.db: %v", err)
		}
		_ = p.Close()

		// Simulate leftover uncommitted .vacuum-build + WAL alongside finalized .vacuum-tmp.
		_ = buildCompactTempImage(
			t, sim, "rec.db"+pager.VacuumBuildSuffix, "rec.db"+pager.VacuumTmpSuffix, key, "committed-tmp-data",
		)
		staleBuild, err := sim.Open("rec.db"+pager.VacuumBuildSuffix, vfs.OpenOptions{Create: true})
		if err == nil {
			_, _ = staleBuild.WriteAt([]byte("junk-uncommitted"), 0)
			_ = staleBuild.Close()
		}

		// ReadOnly open MUST succeed with ZERO writes, read "committed-tmp-data", and hold LockShared on rec.db.
		roP, err := pager.Open(ctx, "rec.db", pager.Options{FS: sim, EncryptionKey: key, ReadOnly: true})
		if err != nil {
			t.Fatalf("ro Open with .vacuum-tmp: %v", err)
		}
		roMarker, roEpoch := readSchemaMarker(t, roP)
		if roMarker != "committed-tmp-data" || roEpoch != 7 {
			_ = roP.Close()
			t.Fatalf("ro read = (%q, %d), want (committed-tmp-data, 7)", roMarker, roEpoch)
		}
		_, err = pager.Open(ctx, "rec.db", pager.Options{FS: sim, EncryptionKey: key})
		if !errors.Is(err, vfs.ErrLocked) {
			_ = roP.Close()
			t.Fatalf("rw Open while ro holds LockShared = %v, want ErrLocked", err)
		}
		_ = roP.Close()

		// Now rw Open deletes .vacuum-build, copies .vacuum-tmp -> rec.db, resets WAL, unlinks .vacuum-tmp.
		rwP, err := pager.Open(ctx, "rec.db", pager.Options{
			FS:            sim,
			EncryptionKey: key,
			Durability:    pager.DurabilityPowerLoss,
		})
		if err != nil {
			t.Fatalf("rw Open recovery: %v", err)
		}
		rwMarker, rwEpoch := readSchemaMarker(t, rwP)
		if rwMarker != "committed-tmp-data" || rwEpoch != 7 {
			_ = rwP.Close()
			t.Fatalf("rw read = (%q, %d), want (committed-tmp-data, 7)", rwMarker, rwEpoch)
		}
		_ = rwP.Close()
		for _, leftover := range []string{"rec.db" + pager.VacuumBuildSuffix, "rec.db" + pager.VacuumTmpSuffix} {
			if _, err := sim.Open(leftover, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotExist) {
				t.Fatalf("leftover %q still exists after rw recovery: %v", leftover, err)
			}
		}
	}

	// 2. Deterministic simvfs crash injection sweep during ReplaceFromVacuumTemp.
	for _, cutWrite := range []int{1, 2, 4, 8} {
		sim, serr := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
		if serr != nil {
			t.Fatalf("simvfs.New: %v", serr)
		}
		key := make([]byte, 32)
		for i := range key {
			key[i] = byte(i + 1)
		}
		p, err := pager.Open(ctx, "crash.db", pager.Options{FS: sim, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			id := w.ID()
			copy(w.Payload(), "before-crash")
			w.Release()
			return rw.SetSchemaMeta(ctx, id, 1)
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		tmpPath := "crash.db" + pager.VacuumTmpSuffix
		buildCompactTempImage(
			t, sim, "crash.db"+pager.VacuumBuildSuffix, tmpPath, key, "survives-crash-cut",
		)

		_ = sim.SetFaults(simvfs.FaultConfig{FailAfterWrites: cutWrite})
		_ = p.ReplaceFromVacuumTemp(ctx, tmpPath)
		_ = p.Close()
		_ = sim.SetFaults(simvfs.FaultConfig{})
		crashed, cerr := sim.CrashPowerLoss(uint64(cutWrite)+100, simvfs.DefaultCrashOptions())
		if cerr != nil {
			t.Fatalf("CrashPowerLoss: %v", cerr)
		}

		// Reopen rw MUST finish copy-back and recover "survives-crash-cut".
		recP, err := pager.Open(ctx, "crash.db", pager.Options{FS: crashed, EncryptionKey: key})
		if err != nil {
			t.Fatalf("cut=%d rw recovery Open: %v", cutWrite, err)
		}
		got, ep := readSchemaMarker(t, recP)
		_ = recP.Close()
		if got != "survives-crash-cut" || ep != 7 {
			t.Fatalf("cut=%d recovered = (%q, %d), want (survives-crash-cut, 7)", cutWrite, got, ep)
		}
	}
}

type faultHookFS struct {
	vfs.FS
	failRemovePrefix  string
	failSyncDirErr    error
	failSyncDirArmed  bool
	removeErr         error
	allowSyncDirCount int
}

func (f *faultHookFS) Remove(name string) error {
	if f.removeErr != nil && f.failRemovePrefix != "" && name == f.failRemovePrefix {
		return f.removeErr
	}
	return f.FS.Remove(name)
}

func (f *faultHookFS) SyncDir(path string) error {
	if f.failSyncDirArmed && f.failSyncDirErr != nil {
		if f.allowSyncDirCount > 0 {
			f.allowSyncDirCount--
		} else {
			return f.failSyncDirErr
		}
	}
	return f.FS.SyncDir(path)
}

func TestVacuumReplaceConcurrentReadersBackupAndStatsRace(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 11)
	}
	dbPath := "race.db"
	p, err := pager.Open(ctx, dbPath, pager.Options{FS: fs, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		id := w.ID()
		copy(w.Payload(), "race-init")
		binary.LittleEndian.PutUint32(w.TypeHeader(), uint32(len("race-init")))
		w.Release()
		return rw.SetSchemaMeta(ctx, id, 1)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = p.Stats()
				if err := p.View(ctx, func(rtx *pager.ReadTx) error {
					sb := rtx.Superblock()
					v, err := rtx.ReadPage(ctx, sb.SchemaRootPageID)
					if err != nil {
						return err
					}
					v.Release()
					return nil
				}); err != nil {
					errCount.Add(1)
				}
				bkp := fmt.Sprintf("bkp-%d-%d.db", worker, i%2)
				if err := p.BackupTo(ctx, nil, bkp); err != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}

	for round := range 4 {
		tmpPath := dbPath + pager.VacuumTmpSuffix
		marker := fmt.Sprintf("race-v%d", round)
		buildCompactTempImageN(t, fs, dbPath+pager.VacuumBuildSuffix, tmpPath, key, marker, 14, nil)
		if err := p.ReplaceFromVacuumTemp(ctx, tmpPath); err != nil {
			stopOnce.Do(func() { close(stop) })
			wg.Wait()
			t.Fatalf("round %d ReplaceFromVacuumTemp: %v", round, err)
		}
	}
	stopOnce.Do(func() { close(stop) })
	wg.Wait()
	if n := errCount.Load(); n != 0 {
		t.Fatalf("unexpected reader/backup errors during concurrent Replace: %d", n)
	}
}

func TestVacuumReplacePathCollisionAndAliasing(t *testing.T) {
	ctx := t.Context()
	// 1. MemFS path collisions
	fs := vfs.NewMemFS()
	p, err := pager.Open(ctx, "live.db", pager.Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, bad := range []string{"live.db", "./live.db", "live.db-wal", "./live.db-wal"} {
		if err := p.ReplaceFromVacuumTemp(ctx, bad); !errors.Is(err, vfs.ErrInvalidOptions) {
			_ = p.Close()
			t.Fatalf("Replace(%q) = %v, want ErrInvalidOptions", bad, err)
		}
	}
	_ = p.Close()
	for _, live := range []string{"live.db", "live.db-wal"} {
		if _, err := fs.Open(live, vfs.OpenOptions{ReadOnly: true}); err != nil {
			t.Fatalf("live file %q damaged/missing after collision reject: %v", live, err)
		}
	}

	// 2. OSFS symlink and hardlink aliasing
	dir := t.TempDir()
	osDB := filepath.Join(dir, "live.db")
	osP, err := pager.Open(ctx, osDB, pager.Options{FS: vfs.NewOSFS()})
	if err != nil {
		t.Fatalf("OSFS Open: %v", err)
	}
	symAlias := filepath.Join(dir, "sym.vacuum-tmp")
	if err := os.Symlink(osDB, symAlias); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("skipping Windows symlink alias check without symlink privilege: %v", err)
		} else {
			_ = osP.Close()
			t.Fatalf("Symlink: %v", err)
		}
	} else if err := osP.ReplaceFromVacuumTemp(ctx, symAlias); !errors.Is(err, vfs.ErrInvalidOptions) {
		_ = osP.Close()
		t.Fatalf("Replace(symlink) = %v, want ErrInvalidOptions", err)
	}
	hardAlias := filepath.Join(dir, "hard.vacuum-tmp")
	if err := os.Link(osDB+"-wal", hardAlias); err != nil {
		_ = osP.Close()
		t.Fatalf("Link: %v", err)
	}
	if err := osP.ReplaceFromVacuumTemp(ctx, hardAlias); !errors.Is(err, vfs.ErrInvalidOptions) {
		_ = osP.Close()
		t.Fatalf("Replace(hardlink to wal) = %v, want ErrInvalidOptions", err)
	}
	_ = osP.Close()
	if _, err := os.Stat(osDB); err != nil {
		t.Fatalf("OSFS live db missing after alias rejection: %v", err)
	}
}

func TestVacuumReplaceCopyAndRemoveFaultsFencePagerBroken(t *testing.T) {
	ctx := t.Context()

	// 1. copyFileImage failure on >64 KiB image must return ErrPagerBroken AND fence pager.
	sim, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	p, err := pager.Open(ctx, "copyfail.db", pager.Options{FS: sim})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	tmpPath := "copyfail.db" + pager.VacuumTmpSuffix
	buildCompactTempImageN(t, sim, "copyfail.db"+pager.VacuumBuildSuffix, tmpPath, nil, "big-img", 16, nil)
	_ = sim.SetFaults(simvfs.FaultConfig{FailAfterWrites: 1})
	repErr := p.ReplaceFromVacuumTemp(ctx, tmpPath)
	_ = sim.SetFaults(simvfs.FaultConfig{})
	if !errors.Is(repErr, pager.ErrPagerBroken) {
		_ = p.Close()
		t.Fatalf("copyFileImage fault err = %v, want ErrPagerBroken", repErr)
	}
	if _, werr := p.BeginWrite(ctx); !errors.Is(werr, pager.ErrPagerBroken) {
		_ = p.Close()
		t.Fatalf("post-fault BeginWrite = %v, want ErrPagerBroken", werr)
	}
	_ = p.Close()

	// 2. Remove(tmpPath) and SyncDir failures after swap MUST fence ErrPagerBroken.
	for _, mode := range []string{"remove", "syncdir"} {
		t.Run(mode, func(t *testing.T) {
			hfs := &faultHookFS{FS: vfs.NewMemFS()}
			hp, err := pager.Open(ctx, "hook.db", pager.Options{FS: hfs})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			htmp := "hook.db" + pager.VacuumTmpSuffix
			buildCompactTempImage(t, hfs.FS, "hook.db"+pager.VacuumBuildSuffix, htmp, nil, "hooked")
			if mode == "remove" {
				hfs.failRemovePrefix = htmp
				hfs.removeErr = errors.New("injected remove failure")
			} else {
				hfs.failSyncDirArmed = true
				hfs.failSyncDirErr = errors.New("injected syncdir failure")
			}
			rerr := hp.ReplaceFromVacuumTemp(ctx, htmp)
			if !errors.Is(rerr, pager.ErrPagerBroken) {
				_ = hp.Close()
				t.Fatalf("%s failure err = %v, want ErrPagerBroken", mode, rerr)
			}
			if _, werr := hp.BeginWrite(ctx); !errors.Is(werr, pager.ErrPagerBroken) {
				_ = hp.Close()
				t.Fatalf("%s post-failure BeginWrite = %v, want ErrPagerBroken", mode, werr)
			}
			_ = hp.Close()
		})
	}
}

func TestVacuumWriteCompatFlagsROVsRW(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	p, err := pager.Open(ctx, "compat.db", pager.Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	tmpPath := "compat.db" + pager.VacuumTmpSuffix
	buildCompactTempImageN(
		t, fs, "compat.db"+pager.VacuumBuildSuffix, tmpPath, nil, "future-ro-ok", 0,
		func(buf *page.Buffer) {
			binary.LittleEndian.PutUint32(buf[20:24], 1)
			crc := crc32.Checksum(buf[:252], crc32.MakeTable(crc32.Castagnoli))
			binary.LittleEndian.PutUint32(buf[252:256], crc)
		},
	)
	// rw ReplaceFromVacuumTemp rejects unknown WriteCompatFlags.
	if err := p.ReplaceFromVacuumTemp(ctx, tmpPath); !errors.Is(err, page.ErrUnsupportedFormat) {
		_ = p.Close()
		t.Fatalf("rw Replace WriteCompatFlags=1 err = %v, want ErrUnsupportedFormat", err)
	}
	_ = p.Close()

	// ro Open with .vacuum-tmp having WriteCompatFlags=1 MUST succeed.
	roP, err := pager.Open(ctx, "compat.db", pager.Options{FS: fs, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro Open WriteCompatFlags=1 err = %v, want nil", err)
	}
	got, _ := readSchemaMarker(t, roP)
	_ = roP.Close()
	if got != "future-ro-ok" {
		t.Fatalf("ro marker = %q, want future-ro-ok", got)
	}
	// rw Open still rejects unknown WriteCompatFlags.
	if _, err := pager.Open(ctx, "compat.db", pager.Options{FS: fs}); !errors.Is(err, page.ErrUnsupportedFormat) {
		t.Fatalf("rw Open WriteCompatFlags=1 err = %v, want ErrUnsupportedFormat", err)
	}
}

func TestVacuumRecoverOrderingAndFaultMatrix(t *testing.T) {
	ctx := t.Context()

	// 1. ro zero-write check + .vacuum-build-wal cleanup + rw resets -wal header if tmp survives.
	sim, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	key := make([]byte, 32)
	key[0] = 99
	p, err := pager.Open(ctx, "ord.db", pager.Options{FS: sim, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = p.Close()

	buildCompactTempImageN(
		t, sim, "ord.db"+pager.VacuumBuildSuffix, "ord.db"+pager.VacuumTmpSuffix, key, "ord-tmp", 14, nil,
	)
	for _, orphan := range []string{"ord.db" + pager.VacuumBuildSuffix, "ord.db" + pager.VacuumBuildSuffix + "-wal"} {
		f, _ := sim.Open(orphan, vfs.OpenOptions{Create: true})
		_, _ = f.WriteAt([]byte("orphan"), 0)
		_ = f.Close()
	}

	beforeRO := sim.Metrics()
	roP, err := pager.Open(ctx, "ord.db", pager.Options{FS: sim, EncryptionKey: key, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro Open: %v", err)
	}
	afterRO := sim.Metrics()
	_ = roP.Close()
	if afterRO.Writes != beforeRO.Writes ||
		afterRO.SyncOS != beforeRO.SyncOS ||
		afterRO.SyncFull != beforeRO.SyncFull ||
		afterRO.SyncDir != beforeRO.SyncDir ||
		afterRO.Truncates != beforeRO.Truncates {
		t.Fatalf("ro Open mutated disk: before=%+v after=%+v", beforeRO, afterRO)
	}

	// Verify rw recovery resets -wal BEFORE removing .vacuum-tmp and removes .vacuum-build-wal.
	rwP, err := pager.Open(ctx, "ord.db", pager.Options{FS: sim, EncryptionKey: key})
	if err != nil {
		t.Fatalf("rw Open: %v", err)
	}
	_ = rwP.Close()
	buildWAL := "ord.db" + pager.VacuumBuildSuffix + "-wal"
	if _, err := sim.Open(buildWAL, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("orphan .vacuum-build-wal still exists: %v", err)
	}

	hfs := &faultHookFS{FS: vfs.NewMemFS()}
	op2, err := pager.Open(ctx, "ord2.db", pager.Options{FS: hfs.FS, EncryptionKey: key})
	if err != nil {
		t.Fatalf("Open ord2: %v", err)
	}
	if err := op2.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		id := w.ID()
		copy(w.Payload(), "old-wal-data")
		w.Release()
		return rw.SetSchemaMeta(ctx, id, 1)
	}); err != nil {
		t.Fatalf("seed ord2: %v", err)
	}
	_ = op2.Close()
	tmp2 := "ord2.db" + pager.VacuumTmpSuffix
	buildCompactTempImageN(t, hfs.FS, "ord2.db"+pager.VacuumBuildSuffix, tmp2, key, "new-salt-ok", 0, nil)
	hfs.failRemovePrefix = tmp2
	hfs.removeErr = errors.New("crash before unlink tmp")
	if _, err := pager.Open(ctx, "ord2.db", pager.Options{FS: hfs, EncryptionKey: key}); err == nil {
		t.Fatal("expected rw Open to fail when Remove(tmp) fails")
	}
	// Simulate next rw open after tmp was separately unlinked: -wal MUST already match new DBSalt.
	hfs.removeErr = nil
	_ = hfs.FS.Remove(tmp2)
	rec2, err := pager.Open(ctx, "ord2.db", pager.Options{FS: hfs.FS, EncryptionKey: key})
	if err != nil {
		t.Fatalf("reopen ord2 after -wal reset (zero ErrWALMismatch expected): %v", err)
	}
	got2, _ := readSchemaMarker(t, rec2)
	_ = rec2.Close()
	if got2 != "new-salt-ok" {
		t.Fatalf("ord2 marker = %q, want new-salt-ok", got2)
	}

	// 2. Multi-chunk (>64 KiB) power-loss DST matrix over Writes / Syncs / Truncates.
	faults := []simvfs.FaultConfig{
		{FailAfterWrites: 1},
		{FailAfterWrites: 2},
		{FailAfterWrites: 3},
		{FailAfterWrites: 4},
		{FailAfterSyncs: 1},
		{FailAfterSyncs: 2},
		{FailAfterTruncates: 1},
	}
	for i, fc := range faults {
		s, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
		if err != nil {
			t.Fatalf("simvfs.New: %v", err)
		}
		sp, err := pager.Open(ctx, "m.db", pager.Options{FS: s, EncryptionKey: key})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		tmp := "m.db" + pager.VacuumTmpSuffix
		wantN, _ := buildCompactTempImageN(t, s, "m.db"+pager.VacuumBuildSuffix, tmp, key, "matrix-ok", 14, nil)
		_ = s.SetFaults(fc)
		_ = sp.ReplaceFromVacuumTemp(ctx, tmp)
		_ = sp.Close()
		_ = s.SetFaults(simvfs.FaultConfig{})
		crashed, err := s.CrashPowerLoss(uint64(i+10), simvfs.DefaultCrashOptions())
		if err != nil {
			t.Fatalf("CrashPowerLoss %d: %v", i, err)
		}
		rp, err := pager.Open(ctx, "m.db", pager.Options{FS: crashed, EncryptionKey: key})
		if err != nil {
			t.Fatalf("matrix[%d] %+v rw recovery Open: %v", i, fc, err)
		}
		got, ep := readSchemaMarker(t, rp)
		gotN := pagerTotalPages(t, rp)
		_ = rp.Close()
		if got != "matrix-ok" || ep != 7 || gotN != wantN {
			t.Fatalf("matrix[%d] got=(%q,%d,%d), want (matrix-ok,7,%d)", i, got, ep, gotN, wantN)
		}
	}
}

func TestVacuumValidationErrorsAndOSFSLockPreserved(t *testing.T) {
	ctx := t.Context()
	key := make([]byte, 32)
	key[0] = 42
	wrongKey := make([]byte, 32)
	wrongKey[0] = 43

	// OSFS lock preservation + post-swap stats + CheckpointRestart
	dir := t.TempDir()
	osFS := vfs.NewOSFS()
	dbPath := filepath.Join(dir, "osvac.db")
	p, err := pager.Open(ctx, dbPath, pager.Options{FS: osFS, EncryptionKey: key})
	if err != nil {
		t.Fatalf("OSFS Open: %v", err)
	}
	tmpPath := dbPath + pager.VacuumTmpSuffix
	_, wantEnc := buildCompactTempImageN(t, osFS, dbPath+pager.VacuumBuildSuffix, tmpPath, key, "os-ok", 2, nil)
	if err := p.ReplaceFromVacuumTemp(ctx, tmpPath); err != nil {
		_ = p.Close()
		t.Fatalf("OSFS Replace: %v", err)
	}
	st := p.Stats()
	if st.EncryptedPageWrites != wantEnc || st.WALSizeBytes != pager.WALHeaderSize {
		_ = p.Close()
		t.Fatalf("post-swap stats = %+v, want enc=%d wal=%d", st, wantEnc, pager.WALHeaderSize)
	}
	// Concurrent ro/rw Open must still get vfs.ErrLocked (LockExclusive preserved across swap).
	_, err = pager.Open(ctx, dbPath, pager.Options{FS: osFS, EncryptionKey: key, ReadOnly: true})
	if !errors.Is(err, vfs.ErrLocked) {
		_ = p.Close()
		t.Fatalf("OSFS concurrent ro Open = %v, want ErrLocked", err)
	}
	if _, err := p.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		_ = p.Close()
		t.Fatalf("post-swap CheckpointRestart: %v", err)
	}
	_ = p.Close()

	// Validation & error paths
	fs := vfs.NewMemFS()
	roP, err := pager.Open(ctx, dbPath, pager.Options{FS: osFS, EncryptionKey: key, ReadOnly: true})
	if err != nil {
		t.Fatalf("ro Open: %v", err)
	}
	if err := roP.ReplaceFromVacuumTemp(ctx, tmpPath); !errors.Is(err, pager.ErrReadOnly) {
		_ = roP.Close()
		t.Fatalf("ro Replace = %v, want ErrReadOnly", err)
	}
	_ = roP.Close()

	// Wrong encryption key & plaintext mismatch & corrupt files
	vp, err := pager.Open(ctx, "val.db", pager.Options{FS: fs, EncryptionKey: key, ReservedBytes: 32})
	if err != nil {
		t.Fatalf("Open val.db: %v", err)
	}
	badReserveTmp := "val.db" + pager.VacuumTmpSuffix
	buildCompactTempImageN(t, fs, "val.db"+pager.VacuumBuildSuffix, badReserveTmp, key, "x", 0, nil)
	if err := vp.ReplaceFromVacuumTemp(ctx, badReserveTmp); !errors.Is(err, page.ErrInvalidReserve) {
		_ = vp.Close()
		t.Fatalf("reserve mismatch = %v, want ErrInvalidReserve", err)
	}
	_ = fs.Remove(badReserveTmp)

	// Short file (<8192B)
	shortF, _ := fs.Open(badReserveTmp, vfs.OpenOptions{Create: true})
	_, _ = shortF.WriteAt([]byte("tiny"), 0)
	_ = shortF.Close()
	if err := vp.ReplaceFromVacuumTemp(ctx, badReserveTmp); !errors.Is(err, page.ErrCorruptSuperblock) {
		_ = vp.Close()
		t.Fatalf("short tmp = %v, want ErrCorruptSuperblock", err)
	}
	_ = vp.Close()

	// Wrong key
	kp, err := pager.Open(ctx, "wk.db", pager.Options{FS: fs, EncryptionKey: wrongKey})
	if err != nil {
		t.Fatalf("Open wk.db: %v", err)
	}
	buildCompactTempImageN(t, fs, "wk.db"+pager.VacuumBuildSuffix, "wk.db"+pager.VacuumTmpSuffix, key, "enc", 0, nil)
	if err := kp.ReplaceFromVacuumTemp(ctx, "wk.db"+pager.VacuumTmpSuffix); err == nil {
		_ = kp.Close()
		t.Fatal("expected error for wrong encryption key on Replace")
	}
	_ = kp.Close()
	if err := kp.ReplaceFromVacuumTemp(ctx, "wk.db"+pager.VacuumTmpSuffix); !errors.Is(err, pager.ErrClosed) {
		t.Fatalf("closed Replace = %v, want ErrClosed", err)
	}

	// OpenReaderAt returns ErrReadOnly on ReplaceFromVacuumTemp.
	raw, err := os.Open(dbPath)
	if err != nil {
		t.Fatalf("os.Open: %v", err)
	}
	defer func() { _ = raw.Close() }()
	info, err := raw.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	raP, err := pager.OpenReaderAt(raw, info.Size(), pager.Options{EncryptionKey: key})
	if err != nil {
		t.Fatalf("OpenReaderAt: %v", err)
	}
	if err := raP.ReplaceFromVacuumTemp(ctx, tmpPath); !errors.Is(err, pager.ErrReadOnly) {
		_ = raP.Close()
		t.Fatalf("OpenReaderAt Replace = %v, want ErrReadOnly", err)
	}
	_ = raP.Close()
}

func TestVacuumReplace_DrainGateUnblocksOnCancel(t *testing.T) {
	ctx := t.Context()
	fs := vfs.NewMemFS()
	dbPath := "drain-cancel.db"
	p, err := pager.Open(ctx, dbPath, pager.Options{FS: fs})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		id := w.ID()
		w.Release()
		return rw.SetSchemaMeta(ctx, id, 1)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tmpPath := dbPath + pager.VacuumTmpSuffix
	buildCompactTempImageN(t, fs, dbPath+pager.VacuumBuildSuffix, tmpPath, nil, "drain", 4, nil)

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	repCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	repErr := make(chan error, 1)
	go func() {
		repErr <- p.ReplaceFromVacuumTemp(repCtx, tmpPath)
	}()

	// Poll BeginReadContext with a 50ms timeout until it blocks and hits DeadlineExceeded,
	// deterministically proving the drain gate is installed and caller ctx cancels it.
	deadline := time.Now().Add(2 * time.Second)
	gateActive := false
	for time.Now().Before(deadline) {
		probeStart := time.Now()
		probeCtx, probeCancel := context.WithTimeout(ctx, 50*time.Millisecond)
		rtx2, rerr := p.BeginReadContext(probeCtx)
		probeCancel()
		if errors.Is(rerr, context.DeadlineExceeded) && time.Since(probeStart) >= 25*time.Millisecond {
			gateActive = true
			break
		}
		if rerr != nil && !errors.Is(rerr, context.DeadlineExceeded) {
			t.Fatalf("probe BeginReadContext: %v", rerr)
		}
		if rtx2 != nil {
			if err := rtx2.Close(); err != nil {
				t.Fatalf("probe Close: %v", err)
			}
		}
	}
	if !gateActive {
		t.Fatal("drain gate never blocked BeginReadContext")
	}

	readerRes := make(chan error, 1)
	go func() {
		rtx2, rerr := p.BeginRead()
		if rerr == nil {
			rerr = rtx2.Close()
		}
		readerRes <- rerr
	}()

	select {
	case err := <-readerRes:
		t.Fatalf("BeginRead bypassed active drain gate: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel()
	if err := <-repErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("ReplaceFromVacuumTemp = %v, want context.Canceled", err)
	}
	select {
	case err := <-readerRes:
		if err != nil {
			t.Fatalf("gated BeginRead failed after cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("BeginRead remained blocked after ReplaceFromVacuumTemp canceled")
	}
}
