package simvfs_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func TestSimFS_OptionsAndValidation(t *testing.T) {
	badOpts := []simvfs.SimFSOptions{
		{SectorSize: 1024},
		{Faults: simvfs.FaultConfig{ReadErrProb: -0.1}},
		{Faults: simvfs.FaultConfig{ReadErrProb: math.NaN()}},
		{Faults: simvfs.FaultConfig{ReadErrProb: 0.7, ShortReadProb: 0.4}},
		{Faults: simvfs.FaultConfig{WriteErrProb: 0.6, ShortWriteProb: 0.5}},
		{Faults: simvfs.FaultConfig{SyncErrProb: 1.1}},
		{Faults: simvfs.FaultConfig{TruncateErrProb: -1}},
	}
	for i, opts := range badOpts {
		if _, err := simvfs.New(opts); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("case %d: got %v, want ErrInvalidOptions", i, err)
		}
	}

	s, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("default New: %v", err)
	}
	if err := s.SetFaults(simvfs.FaultConfig{WriteErrProb: 0.8, ShortWriteProb: 0.3}); !errors.Is(
		err,
		vfs.ErrInvalidOptions,
	) {
		t.Fatalf("SetFaults invalid sum: %v", err)
	}
	for _, co := range []simvfs.CrashOptions{
		{DropProb: -0.1},
		{TearProb: 1.2},
		{DropProb: 0.7, TearProb: 0.4},
		{DropProb: math.NaN()},
	} {
		if _, err := s.CrashOS(1, co); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("CrashOS invalid opts %+v: %v", co, err)
		}
		if _, err := s.CrashPowerLoss(1, co); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("CrashPowerLoss invalid opts %+v: %v", co, err)
		}
	}
}

func TestSimFS_ContractBasicsAndLockBeforeTruncate(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := s.Open("", vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("empty path: %v", err)
	}
	if _, err := s.Open("../escape", vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("escape path: %v", err)
	}
	if _, err := s.Open("/", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("root open: %v", err)
	}

	f, err := s.Open("/db.ghala", vfs.OpenOptions{Create: true, Lock: vfs.LockExclusive})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteAt([]byte("secret"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if _, err := s.Open("db.ghala", vfs.OpenOptions{
		Truncate: true,
		Lock:     vfs.LockExclusive,
	}); !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("contended truncate: %v", err)
	}
	buf := make([]byte, 6)
	if n, err := f.ReadAt(buf, 0); err != nil || n != 6 || string(buf) != "secret" {
		t.Fatalf("data corrupted on contended truncate: n=%d err=%v buf=%q", n, err, buf)
	}
	if err := f.Lock(vfs.LockShared); !errors.Is(err, vfs.ErrNotSupported) {
		t.Fatalf("lock mode change without unlock: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSimFS_ThreeTierDurabilityAndChainedCrash(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 4096})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f, err := s.Open("data.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.SyncDir("."); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	// Tier 3: mediaDurable
	if _, err := f.WriteAt([]byte("TIER3---"), 0); err != nil {
		t.Fatalf("write t3: %v", err)
	}
	if err := f.Sync(vfs.SyncFull); err != nil {
		t.Fatalf("SyncFull: %v", err)
	}

	// Tier 2: osSynced only (not SyncFull)
	if _, err := f.WriteAt([]byte("TIER2---"), 8); err != nil {
		t.Fatalf("write t2: %v", err)
	}
	if err := f.Sync(vfs.SyncOS); err != nil {
		t.Fatalf("SyncOS: %v", err)
	}

	// Tier 1: osCache only (unsynced)
	if _, err := f.WriteAt([]byte("TIER1---"), 16); err != nil {
		t.Fatalf("write t1: %v", err)
	}

	// CrashProcess preserves all 3 tiers including Tier 1, while releasing handles/locks.
	afterProc := s.CrashProcess()
	if _, err := afterProc.Open(
		"data.db",
		vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockExclusive},
	); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("ro exclusive lock: %v", err)
	}
	pf, err := afterProc.Open("data.db", vfs.OpenOptions{Lock: vfs.LockExclusive})
	if err != nil {
		t.Fatalf("reopen after CrashProcess: %v", err)
	}
	got := make([]byte, 24)
	if n, err := pf.ReadAt(got, 0); err != nil || n != 24 || string(got) != "TIER3---TIER2---TIER1---" {
		t.Fatalf("after CrashProcess: n=%d err=%v got=%q", n, err, got)
	}
	_ = pf.Close()

	// CrashOS with DropProb=1 drops Tier 1, preserves Tier 2 and Tier 3, and keeps
	// dirtyFromMedia so a chained CrashPowerLoss can still drop Tier 2.
	dropAll := simvfs.CrashOptions{DropProb: 1, TearProb: 0, AllowSizeRevert: true}
	afterOS, err := s.CrashOS(42, dropAll)
	if err != nil {
		t.Fatalf("CrashOS: %v", err)
	}
	of, err := afterOS.Open("data.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open after CrashOS: %v", err)
	}
	sz, _ := of.Size()
	if sz != 16 {
		t.Fatalf("size after CrashOS: got %d, want 16", sz)
	}
	gotOS := make([]byte, 16)
	_, _ = of.ReadAt(gotOS, 0)
	if string(gotOS) != "TIER3---TIER2---" {
		t.Fatalf("after CrashOS: got %q, want %q", gotOS, "TIER3---TIER2---")
	}
	_ = of.Close()

	// Chained CrashPowerLoss after CrashOS drops Tier 2 (never SyncFull'd) while keeping Tier 3.
	afterPwr, err := afterOS.CrashPowerLoss(42, dropAll)
	if err != nil {
		t.Fatalf("chained CrashPowerLoss: %v", err)
	}
	mf, err := afterPwr.Open("data.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open after CrashPowerLoss: %v", err)
	}
	sz, _ = mf.Size()
	if sz != 8 {
		t.Fatalf("size after chained CrashPowerLoss: got %d, want 8", sz)
	}
	gotPwr := make([]byte, 8)
	_, _ = mf.ReadAt(gotPwr, 0)
	if string(gotPwr) != "TIER3---" {
		t.Fatalf("after chained CrashPowerLoss: got %q, want %q", gotPwr, "TIER3---")
	}
	_ = mf.Close()
}

func TestSimFS_SyncDirOrderIndependenceAndRootPruning(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.MkdirAll("a/b"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := s.Open("a/b/test.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("create nested: %v", err)
	}
	_, _ = f.WriteAt([]byte("ok"), 0)
	_ = f.Sync(vfs.SyncFull)
	_ = f.Close()

	// Sync child dir only (parent "." and "a" not synced): crash prunes unreachable subtree.
	if err := s.SyncDir("a/b"); err != nil {
		t.Fatalf("SyncDir(a/b): %v", err)
	}
	crashedNoParent, err := s.CrashOS(1, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashOS: %v", err)
	}
	if _, err := crashedNoParent.Stat("a/b/test.db"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("expected unreachable a/b/test.db pruned, got %v", err)
	}

	// Now also sync "a" and "." (out of order relative to "a/b"): subtree must survive.
	if err := s.SyncDir("a"); err != nil {
		t.Fatalf("SyncDir(a): %v", err)
	}
	if err := s.SyncDir("."); err != nil {
		t.Fatalf("SyncDir(.): %v", err)
	}
	crashedAllSynced, err := s.CrashPowerLoss(1, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	fi, err := crashedAllSynced.Stat("a/b/test.db")
	if err != nil || fi.Size() != 2 {
		t.Fatalf("expected a/b/test.db size 2, got fi=%v err=%v", fi, err)
	}
}

func TestSimFS_DeterminismMultiInodeTearingAndShrinkRevert(t *testing.T) {
	buildWorkload := func() *simvfs.SimFS {
		s, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = s.SyncDir(".")

		for _, name := range []string{"db.ghala", "db.ghala-wal", "extra.dat"} {
			f, err := s.Open(name, vfs.OpenOptions{Create: true})
			if err != nil {
				t.Fatalf("open %s: %v", name, err)
			}
			_, _ = f.WriteAt(bytes.Repeat([]byte{0x11}, 1200), 0)
			_ = f.Sync(vfs.SyncFull)
			// Leave partial & multi-sector dirty tail + gap writes + shrink/extend.
			_, _ = f.WriteAt(bytes.Repeat([]byte{0xAA}, 700), 1500)
			if name == "extra.dat" {
				// Same-sector small change & shrink test.
				_ = f.Truncate(100)
			}
			_ = f.Close()
		}
		_ = s.SyncDir(".")
		return s
	}

	opts := simvfs.CrashOptions{DropProb: 0.3, TearProb: 0.4, AllowSizeRevert: true}
	var baseline map[string][]byte
	for run := range 5 {
		sim := buildWorkload()
		crashed, err := sim.CrashPowerLoss(99887766, opts)
		if err != nil {
			t.Fatalf("CrashPowerLoss run %d: %v", run, err)
		}
		snapshot := make(map[string][]byte, 3)
		for _, name := range []string{"db.ghala", "db.ghala-wal", "extra.dat"} {
			f, err := crashed.Open(name, vfs.OpenOptions{ReadOnly: true})
			if err != nil {
				t.Fatalf("reopen %s: %v", name, err)
			}
			sz, _ := f.Size()
			buf := make([]byte, sz)
			if sz > 0 {
				_, _ = f.ReadAt(buf, 0)
			}
			_ = f.Close()
			snapshot[name] = buf
		}
		if run == 0 {
			baseline = snapshot
		} else {
			for name, want := range baseline {
				if !bytes.Equal(snapshot[name], want) {
					t.Fatalf("non-deterministic crash output for %s on run %d", name, run)
				}
			}
		}
	}

	// Verify 1-byte tear fallback and AllowSizeRevert: false never panic.
	s2, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("New s2: %v", err)
	}
	f2, err := s2.Open("tiny.dat", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open tiny.dat: %v", err)
	}
	_ = s2.SyncDir(".")
	_, _ = f2.WriteAt([]byte("X"), 0)
	_ = f2.Close()
	for seed := range uint64(10) {
		c, err := s2.CrashPowerLoss(seed, simvfs.CrashOptions{
			DropProb:        0.0,
			TearProb:        1.0,
			AllowSizeRevert: false,
		})
		if err != nil {
			t.Fatalf("1-byte tear crash: %v", err)
		}
		rf, err := c.Open("tiny.dat", vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("reopen tiny.dat: %v", err)
		}
		b := make([]byte, 1)
		_, _ = rf.ReadAt(b, 0)
		_ = rf.Close()
	}
}

func TestSimFS_FaultInjectionMetricsAndClock(t *testing.T) {
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	s, err := simvfs.New(simvfs.SimFSOptions{
		SectorSize: 512,
		StartTime:  start,
		Faults: simvfs.FaultConfig{
			MaxTotalBytes: 16,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !s.Clock().Now().Equal(start) {
		t.Fatalf("initial clock: got %v, want %v", s.Clock().Now(), start)
	}
	s.Clock().Advance(-time.Second) // no-op
	if !s.Clock().Now().Equal(start) {
		t.Fatalf("negative advance mutated clock")
	}
	s.Clock().Advance(5 * time.Second)
	s.Clock().Set(start) // clamped monotonically
	if !s.Clock().Now().Equal(start.Add(5 * time.Second)) {
		t.Fatalf("clock did not clamp monotonically: %v", s.Clock().Now())
	}
	future := start.Add(10 * time.Second)
	s.Clock().Set(future) // advances forward
	if !s.Clock().Now().Equal(future) {
		t.Fatalf("clock did not advance on Set(future): %v", s.Clock().Now())
	}
	nowAfterFuture := s.Clock().Now()

	f, err := s.Open("cap.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := f.WriteAt([]byte("0123456789"), 0); err != nil {
		t.Fatalf("write 10B: %v", err)
	}
	// Exceeding MaxTotalBytes fails atomically with ErrNoSpace.
	if _, err := f.WriteAt([]byte("01234567"), 10); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("write over MaxTotalBytes: got %v, want ErrNoSpace", err)
	}
	if sz, _ := f.Size(); sz != 10 {
		t.Fatalf("file grew on ErrNoSpace: %d", sz)
	}
	if err := f.Truncate(17); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("truncate over MaxTotalBytes: got %v, want ErrNoSpace", err)
	}

	// Test countdown faults (1-based: FailAfter* = 2 succeeds 1st, fails 2nd, then resets).
	_ = s.SetFaults(simvfs.FaultConfig{
		FailAfterWrites:    2,
		FailAfterReads:     2,
		FailAfterSyncs:     2,
		FailAfterTruncates: 2,
	})
	if _, err := f.WriteAt([]byte("AB"), 0); err != nil {
		t.Fatalf("write 1st: %v", err)
	}
	if _, err := f.WriteAt([]byte("CD"), 0); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("write 2nd: got %v, want ErrInjected", err)
	}
	if _, err := f.WriteAt([]byte("EF"), 0); err != nil {
		t.Fatalf("write 3rd after reset: %v", err)
	}

	// ReadAt zero-len must NOT trigger FailAfterReads or increment Metrics.Reads.
	beforeReads := s.Metrics().Reads
	if n, err := f.ReadAt(nil, 99); err != nil || n != 0 {
		t.Fatalf("zero ReadAt: n=%d err=%v", n, err)
	}
	if s.Metrics().Reads != beforeReads {
		t.Fatalf("zero ReadAt incremented Metrics.Reads")
	}

	buf := make([]byte, 2)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatalf("read 1st: %v", err)
	}
	if _, err := f.ReadAt(buf, 0); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("read 2nd: got %v, want ErrInjected", err)
	}

	// SyncDir counts toward FailAfterSyncs too.
	if err := f.Sync(vfs.SyncOS); err != nil {
		t.Fatalf("sync 1st: %v", err)
	}
	if err := s.SyncDir("."); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("SyncDir 2nd sync op: got %v, want ErrInjected", err)
	}

	if err := f.Truncate(8); err != nil {
		t.Fatalf("truncate 1st: %v", err)
	}
	if err := f.Truncate(6); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("truncate 2nd: got %v, want ErrInjected", err)
	}

	// ShortWriteProb & ShortReadProb on len == 1 and len > 1.
	_ = s.SetFaults(simvfs.FaultConfig{
		ShortWriteProb: 1.0,
		ShortReadProb:  1.0,
		FaultSeed:      7,
	})
	if n, err := f.WriteAt([]byte("Z"), 0); !errors.Is(err, vfs.ErrShortWrite) || n != 0 {
		t.Fatalf("1-byte short write: n=%d err=%v", n, err)
	}
	if n, err := f.WriteAt([]byte("123456"), 0); !errors.Is(err, vfs.ErrShortWrite) || n < 1 || n >= 6 {
		t.Fatalf("multi-byte short write: n=%d err=%v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 1), 0); !errors.Is(err, vfs.ErrShortRead) || n != 0 {
		t.Fatalf("1-byte short read: n=%d err=%v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 6), 0); !errors.Is(err, vfs.ErrShortRead) || n < 1 || n >= 6 {
		t.Fatalf("multi-byte short read: n=%d err=%v", n, err)
	}
	// ShortReadProb must NOT trigger past EOF (normal io.EOF instead).
	if n, err := f.ReadAt(make([]byte, 20), 2); !errors.Is(err, io.EOF) || n != 6 {
		t.Fatalf("read past EOF with ShortReadProb=1: n=%d err=%v", n, err)
	}

	_ = f.Close()
	c := s.CrashProcess()
	if !c.Clock().Now().Equal(nowAfterFuture) {
		t.Fatalf("clock lost across crash")
	}
	if m := c.Metrics(); m.Reads != 0 || m.Writes != 0 {
		t.Fatalf("expected zeroed Metrics after crash, got %+v", m)
	}
	s.ResetMetrics()
	if m := s.Metrics(); m.Reads != 0 || m.Writes != 0 {
		t.Fatalf("ResetMetrics did not zero: %+v", m)
	}
}

func TestSimFS_ConcurrencyRace(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = s.SyncDir(".")
	f, err := s.Open("concurrent.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, 32)
			data := bytes.Repeat([]byte{byte('a' + id)}, 32)
			for i := range 20 {
				off := int64((id*20 + i) * 32)
				_, _ = f.WriteAt(data, off)
				_, _ = f.ReadAt(buf, off)
				s.Clock().Advance(time.Millisecond)
				_ = s.Metrics()
			}
			_ = f.Sync(vfs.SyncOS)
		}(g)
	}
	wg.Wait()
	_ = f.Close()
}

func TestSimFS_NamespaceGuardsAndProbabilisticFaults(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.MkdirAll("dir/sub"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fa, err := s.Open("dir/a.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	_, _ = fa.WriteAt([]byte("hello"), 0)
	_ = fa.Close()

	fb, err := s.Open("dir/b.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	_, _ = fb.WriteAt([]byte("world!"), 0)
	_ = fb.Close()

	// Directory & path guards
	if _, err := s.Stat("dir"); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("Stat dir: %v", err)
	}
	if err := s.Remove("dir"); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("Remove dir: %v", err)
	}
	if err := s.SyncDir("dir/a.db"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("SyncDir file: %v", err)
	}
	if err := s.MkdirAll("dir/a.db/sub"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("MkdirAll under file: %v", err)
	}
	if err := s.Rename("dir/a.db", "dir/a.db"); err != nil {
		t.Fatalf("self Rename: %v", err)
	}
	if err := s.Rename("dir/a.db", "dir/sub"); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("Rename to dir: %v", err)
	}
	if err := s.Rename("dir/a.db", "dir/b.db"); err != nil {
		t.Fatalf("Rename overwrite: %v", err)
	}
	fi, err := s.Stat("dir/b.db")
	if err != nil || fi.Size() != 5 || fi.ReadOnly() {
		t.Fatalf("Stat after rename: fi=%v err=%v", fi, err)
	}
	if err := s.Remove("dir/b.db"); err != nil {
		t.Fatalf("Remove b: %v", err)
	}
	if err := s.Remove("dir/b.db"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("Remove missing: %v", err)
	}

	// ReadOnly, Lock/Unlock, and Closed handle guards
	f, err := s.Open("dir/ro.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("create ro.db: %v", err)
	}
	_, _ = f.WriteAt([]byte("abc"), 0)
	_ = f.Close()

	ro, err := s.Open("dir/ro.db", vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	if !ro.ReadOnly() {
		t.Fatalf("expected ReadOnly")
	}
	if _, err := ro.WriteAt([]byte("x"), 0); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("ro WriteAt: %v", err)
	}
	if err := ro.Truncate(0); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("ro Truncate: %v", err)
	}
	if err := ro.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("ro Sync: %v", err)
	}
	if err := ro.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("ro LockExclusive: %v", err)
	}
	if err := ro.Lock(vfs.LockNone); err != nil {
		t.Fatalf("ro LockNone: %v", err)
	}
	if err := ro.Unlock(); err != nil {
		t.Fatalf("ro Unlock: %v", err)
	}
	_ = ro.Close()
	_ = ro.Close()
	if _, err := ro.Size(); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Size: %v", err)
	}
	if err := ro.Truncate(0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Truncate: %v", err)
	}
	if err := ro.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Sync: %v", err)
	}
	if err := ro.Lock(vfs.LockShared); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Lock: %v", err)
	}
	if err := ro.Unlock(); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Unlock: %v", err)
	}

	// Probabilistic fault injection paths (1.0 probability)
	rw, err := s.Open("dir/ro.db", vfs.OpenOptions{})
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	_ = s.SetFaults(simvfs.FaultConfig{
		ReadErrProb:     1.0,
		WriteErrProb:    1.0,
		SyncErrProb:     1.0,
		TruncateErrProb: 1.0,
	})
	if _, err := rw.ReadAt(make([]byte, 1), 0); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("ReadErrProb: %v", err)
	}
	if _, err := rw.WriteAt([]byte("x"), 0); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("WriteErrProb: %v", err)
	}
	if err := rw.Sync(vfs.SyncFull); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("SyncErrProb: %v", err)
	}
	if err := rw.Truncate(1); !errors.Is(err, simvfs.ErrInjected) {
		t.Fatalf("TruncateErrProb: %v", err)
	}
	_ = rw.Close()
}

func TestSimFS_VFSContractMatrixAndOverflowGuards(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Empty paths
	if _, err := s.Stat(""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Stat empty: %v", err)
	}
	if err := s.Remove(""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Remove empty: %v", err)
	}
	if err := s.Rename("", "a"); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Rename src empty: %v", err)
	}
	if err := s.Rename("a", ""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Rename dst empty: %v", err)
	}
	if err := s.SyncDir(""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("SyncDir empty: %v", err)
	}
	if err := s.MkdirAll(""); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("MkdirAll empty: %v", err)
	}

	// OpenOptions matrix
	for _, tc := range []struct {
		name string
		path string
		opts vfs.OpenOptions
		want error
	}{
		{"ro_create", "x.db", vfs.OpenOptions{ReadOnly: true, Create: true}, vfs.ErrReadOnly},
		{"ro_trunc", "x.db", vfs.OpenOptions{ReadOnly: true, Truncate: true}, vfs.ErrReadOnly},
		{"excl_no_create", "x.db", vfs.OpenOptions{Exclusive: true}, vfs.ErrInvalidOptions},
		{"bad_lock", "x.db", vfs.OpenOptions{Create: true, Lock: vfs.LockMode(99)}, vfs.ErrInvalidOptions},
		{"trunc_missing", "x.db", vfs.OpenOptions{Truncate: true}, vfs.ErrNotExist},
		{"missing_parent", "missing_dir/x.db", vfs.OpenOptions{Create: true}, vfs.ErrNotExist},
	} {
		if _, err := s.Open(tc.path, tc.opts); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	f, err := s.Open("a.db", vfs.OpenOptions{Create: true, Exclusive: true})
	if err != nil {
		t.Fatalf("first exclusive create: %v", err)
	}
	if _, err := s.Open("a.db", vfs.OpenOptions{Create: true, Exclusive: true}); !errors.Is(err, vfs.ErrExist) {
		t.Fatalf("second exclusive create: %v", err)
	}
	if _, err := s.Open("a.db/child", vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("create under regular file: %v", err)
	}

	// File bounds, empty WriteAt, exact EOF, invalid modes, MaxInt64 overflow
	if _, err := f.ReadAt(make([]byte, 1), -1); !errors.Is(err, vfs.ErrInvalidOffset) {
		t.Fatalf("ReadAt negative off: %v", err)
	}
	if _, err := f.WriteAt([]byte("x"), -1); !errors.Is(err, vfs.ErrInvalidOffset) {
		t.Fatalf("WriteAt negative off: %v", err)
	}
	if err := f.Truncate(-1); !errors.Is(err, vfs.ErrInvalidSize) {
		t.Fatalf("Truncate negative: %v", err)
	}
	if err := f.Sync(vfs.SyncMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("invalid SyncMode: %v", err)
	}
	if err := f.Lock(vfs.LockMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("invalid LockMode: %v", err)
	}
	if n, err := f.WriteAt(nil, 200); err != nil || n != 0 {
		t.Fatalf("empty WriteAt: n=%d err=%v", n, err)
	}
	if sz, _ := f.Size(); sz != 0 {
		t.Fatalf("empty WriteAt extended size to %d", sz)
	}
	if _, err := f.WriteAt([]byte("data"), 0); err != nil {
		t.Fatalf("WriteAt data: %v", err)
	}
	if n, err := f.ReadAt(make([]byte, 2), 4); !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt exact EOF: n=%d err=%v", n, err)
	}

	// Extreme int64 offset must not overflow or panic.
	if _, err := f.WriteAt([]byte("12345678"), math.MaxInt64-1); !errors.Is(err, vfs.ErrInvalidOffset) {
		t.Fatalf("WriteAt MaxInt64-1: got %v, want ErrInvalidOffset", err)
	}
	_ = s.SetFaults(simvfs.FaultConfig{ShortReadProb: 1.0, FaultSeed: 1})
	if n, err := f.ReadAt(make([]byte, 8), math.MaxInt64-1); !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt MaxInt64-1 with ShortReadProb: n=%d err=%v", n, err)
	}
	_ = s.SetFaults(simvfs.FaultConfig{})

	// Concurrent shared locks block exclusive lock.
	s1, err := s.Open("a.db", vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		t.Fatalf("shared 1: %v", err)
	}
	s2, err := s.Open("a.db", vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		t.Fatalf("shared 2: %v", err)
	}
	if err := f.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("exclusive while shared held: %v", err)
	}
	_ = s1.Close()
	_ = s2.Close()
	_ = f.Close()

	if _, err := f.ReadAt(make([]byte, 1), 0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed ReadAt: %v", err)
	}
	if _, err := f.WriteAt([]byte("x"), 0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed WriteAt: %v", err)
	}

	// Rename edge cases
	if err := s.Rename("missing.db", "b.db"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("Rename missing src: %v", err)
	}
	if err := s.Rename("a.db", "missing_parent/b.db"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("Rename missing parent: %v", err)
	}
	if err := s.Rename("a.db", "a.db/child"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("Rename file ancestor: %v", err)
	}
}

func TestSimFS_DSTOpenUnlinkedQuotaTruncateReplayAndPostCrashConfig(t *testing.T) {
	s, err := simvfs.New(simvfs.SimFSOptions{
		SectorSize: 512,
		Faults:     simvfs.FaultConfig{MaxTotalBytes: 20},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = s.SyncDir(".")

	// 1. Open-unlinked inode counts toward MaxTotalBytes until Close().
	uf, err := s.Open("unlinked.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("open unlinked: %v", err)
	}
	if _, err := uf.WriteAt(bytes.Repeat([]byte("u"), 12), 0); err != nil {
		t.Fatalf("write unlinked: %v", err)
	}
	if err := s.Remove("unlinked.db"); err != nil {
		t.Fatalf("remove unlinked: %v", err)
	}
	other, err := s.Open("other.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("open other: %v", err)
	}
	if _, err := other.WriteAt(bytes.Repeat([]byte("o"), 9), 0); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("quota should include open-unlinked inode: got %v, want ErrNoSpace", err)
	}
	_ = uf.Close()
	if _, err := other.WriteAt(bytes.Repeat([]byte("o"), 12), 0); err != nil {
		t.Fatalf("quota should be freed after open-unlinked Close: %v", err)
	}
	_ = other.Close()

	// 2. Truncate-only extend crash replay (intermediate sector size) & Open(Truncate) crash.
	s2, err := simvfs.New(simvfs.SimFSOptions{
		SectorSize: 512,
		Faults:     simvfs.FaultConfig{FailAfterWrites: 100},
	})
	if err != nil {
		t.Fatalf("New s2: %v", err)
	}
	tf, err := s2.Open("trunc.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("open trunc: %v", err)
	}
	_ = s2.SyncDir(".")
	_, _ = tf.WriteAt(bytes.Repeat([]byte{0x42}, 512), 0)
	_ = tf.Sync(vfs.SyncFull)

	// Extend purely via Truncate (baseSize=512, osSize=2048 -> intermediate sector 1024 or 1536).
	if err := tf.Truncate(2048); err != nil {
		t.Fatalf("Truncate extend: %v", err)
	}
	_ = tf.Close()
	// Arm FailAfterWrites=1 before crash to verify post-crash FaultConfig resets.
	_ = s2.SetFaults(simvfs.FaultConfig{FailAfterWrites: 1})

	seenSizes := make(map[int64]bool)
	for seed := range uint64(24) {
		c, err := s2.CrashPowerLoss(seed, simvfs.CrashOptions{
			DropProb:        0.2,
			TearProb:        0.2,
			AllowSizeRevert: true,
		})
		if err != nil {
			t.Fatalf("CrashPowerLoss seed %d: %v", seed, err)
		}
		fi, err := c.Stat("trunc.db")
		if err != nil {
			t.Fatalf("Stat trunc.db seed %d: %v", seed, err)
		}
		seenSizes[fi.Size()] = true
		// Verify post-crash FaultConfig was reset (write succeeds despite pre-crash FailAfterWrites=1)
		// and SectorSize=512 was preserved.
		cf, _ := c.Open("trunc.db", vfs.OpenOptions{Truncate: true})
		if _, err := cf.WriteAt(bytes.Repeat([]byte("A"), 1200), 0); err != nil {
			t.Fatalf("post-crash write failed (FaultConfig not reset): %v", err)
		}
		_ = cf.Close()
		c2, err := c.CrashPowerLoss(seed+1, simvfs.DefaultCrashOptions())
		if err != nil {
			t.Fatalf("nested CrashPowerLoss: %v", err)
		}
		fi2, _ := c2.Stat("trunc.db")
		if fi2.Size() != fi.Size() && fi2.Size()%512 != 0 && fi2.Size() != 1200 {
			t.Fatalf("unexpected sector size alignment after crash: %d", fi2.Size())
		}
	}
	if !seenSizes[1024] && !seenSizes[1536] {
		t.Fatalf("expected intermediate 512B sector size candidate in %v", seenSizes)
	}
	_ = s2.SetFaults(simvfs.FaultConfig{})

	// Open(..., Truncate: true) on a SyncFull'd file followed by CrashPowerLoss can revert.
	to, err := s2.Open("trunc.db", vfs.OpenOptions{Truncate: true})
	if err != nil {
		t.Fatalf("Open Truncate: %v", err)
	}
	_ = to.Close()
	revertedZero := false
	revertedFull := false
	for seed := range uint64(20) {
		c, err := s2.CrashPowerLoss(seed, simvfs.CrashOptions{
			DropProb:        0.5,
			TearProb:        0.0,
			AllowSizeRevert: true,
		})
		if err != nil {
			t.Fatalf("CrashPowerLoss after Open Truncate: %v", err)
		}
		fi, _ := c.Stat("trunc.db")
		switch fi.Size() {
		case 0:
			revertedZero = true
		case 512:
			revertedFull = true
		}
	}
	if !revertedZero || !revertedFull {
		t.Fatalf(
			"expected Open(Truncate) crash to produce both 0 and 512 sizes: zero=%v full=%v",
			revertedZero,
			revertedFull,
		)
	}

	// 3. MaxTotalBytes signed int64 overflow guard when another file has non-zero bytes.
	s3, err := simvfs.New(simvfs.SimFSOptions{
		Faults: simvfs.FaultConfig{MaxTotalBytes: 100},
	})
	if err != nil {
		t.Fatalf("New s3: %v", err)
	}
	f1, _ := s3.Open("one.db", vfs.OpenOptions{Create: true})
	_, _ = f1.WriteAt([]byte("1"), 0)
	_ = f1.Close()
	f2, _ := s3.Open("two.db", vfs.OpenOptions{Create: true})
	if _, err := f2.WriteAt([]byte("x"), math.MaxInt64-1); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("WriteAt MaxInt64-1 overflow check: got %v, want ErrNoSpace", err)
	}
	if err := f2.Truncate(math.MaxInt64); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("Truncate MaxInt64 overflow check: got %v, want ErrNoSpace", err)
	}
	_ = f2.Close()

	// 4. Unsynced Remove reverts on CrashOS (file survives), and cross-dir Rename with only dst
	// SyncDir'd replays the shared inode deterministically.
	s4, _ := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
	_ = s4.MkdirAll("dst")
	_ = s4.SyncDir(".")
	rf, _ := s4.Open("keep.db", vfs.OpenOptions{Create: true})
	_, _ = rf.WriteAt(bytes.Repeat([]byte{0x5A}, 600), 0)
	_ = rf.Sync(vfs.SyncFull)
	_ = rf.Close()
	_ = s4.SyncDir(".")

	// Unsynced Remove must revert on crash so keep.db survives.
	if err := s4.Remove("keep.db"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	afterUnsyncedRm, err := s4.CrashOS(7, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashOS after unsynced Remove: %v", err)
	}
	if _, err := afterUnsyncedRm.Stat("keep.db"); err != nil {
		t.Fatalf("expected keep.db to survive unsynced Remove: %v", err)
	}

	// Cross-dir Rename where only dst is SyncDir'd leaves shared inode at both paths
	// post-crash; verify deterministic replay across repeated runs.
	var firstKeep, firstMoved []byte
	for run := range 5 {
		s5, _ := simvfs.New(simvfs.SimFSOptions{SectorSize: 512})
		_ = s5.MkdirAll("dst")
		_ = s5.SyncDir(".")
		_ = s5.SyncDir("dst")
		xf, _ := s5.Open("shared.db", vfs.OpenOptions{Create: true})
		_, _ = xf.WriteAt(bytes.Repeat([]byte{0x11}, 512), 0)
		_ = xf.Sync(vfs.SyncFull)
		_ = s5.SyncDir(".")
		_, _ = xf.WriteAt(bytes.Repeat([]byte{0x99}, 512), 0)
		_ = xf.Close()
		_ = s5.Rename("shared.db", "dst/moved.db")
		_ = s5.SyncDir("dst") // src "." intentionally not SyncDir'd

		c5, err := s5.CrashPowerLoss(12345, simvfs.DefaultCrashOptions())
		if err != nil {
			t.Fatalf("CrashPowerLoss cross-dir: %v", err)
		}
		kbuf := make([]byte, 512)
		mbuf := make([]byte, 512)
		kf, err := c5.Open("shared.db", vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("open shared.db: %v", err)
		}
		_, _ = kf.ReadAt(kbuf, 0)
		_ = kf.Close()
		mf, err := c5.Open("dst/moved.db", vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("open dst/moved.db: %v", err)
		}
		_, _ = mf.ReadAt(mbuf, 0)
		_ = mf.Close()

		if !bytes.Equal(kbuf, mbuf) {
			t.Fatalf("shared inode diverged across paths")
		}
		if run == 0 {
			firstKeep, firstMoved = kbuf, mbuf
		} else if !bytes.Equal(kbuf, firstKeep) || !bytes.Equal(mbuf, firstMoved) {
			t.Fatalf("non-deterministic cross-dir shared-inode crash on run %d", run)
		}
	}
}
