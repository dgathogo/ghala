package pager

import (
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func FuzzPagerCrashRecovery(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 0, 2, 1}, false)
	f.Add([]byte{0, 0, 1, 2, 0, 2, 1, 2, 0}, true)

	f.Fuzz(func(t *testing.T, script []byte, encrypted bool) {
		if len(script) == 0 {
			return
		}
		ctx := t.Context()
		var key []byte
		if encrypted {
			key = testKey(script[0])
		}

		fs := newTestSimFS(t, 4096, simvfs.FaultConfig{})
		oracle := newOracleModel()
		p, err := Open(ctx, "fuzz.db", Options{
			FS:             fs,
			EncryptionKey:  key,
			CacheSizeBytes: MinCacheFrames * page.PageSize,
			Durability:     DurabilityPowerLoss,
		})
		if err != nil {
			t.Fatalf("Open initial: %v", err)
		}
		t.Cleanup(func() {
			if p != nil {
				_ = p.Close()
			}
		})
		if encrypted {
			oracle.minEncWrite = p.Stats().EncryptedPageWrites
		}

		var tagSeq uint64
		maxSteps := min(len(script), 12)
		for step := range maxSteps {
			op := script[step]
			staged := oracle.clone()
			tx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite step %d: %v", step, err)
			}
			// Allocate a fresh page or overwrite/free an existing page.
			if op&16 != 0 && len(staged.pages) > 0 {
				var target page.ID
				for id := range staged.pages {
					if target == 0 || id < target {
						target = id
					}
				}
				w, werr := tx.WritePage(ctx, target)
				if werr != nil {
					t.Fatalf("WritePage(%d): %v", target, werr)
				}
				tagSeq++
				writePatternPage(w, tagSeq)
				staged.pages[target] = tagSeq
				w.Release()
			} else {
				allocCount := 1 + int(op&1)
				for range allocCount {
					w, aerr := tx.AllocPage(ctx, page.KindTableLeaf)
					if aerr != nil {
						t.Fatalf("AllocPage: %v", aerr)
					}
					tagSeq++
					writePatternPage(w, tagSeq)
					staged.pages[w.ID()] = tagSeq
					staged.totalPages++
					w.Release()
				}
			}
			if op&2 != 0 {
				staged.schemaEpoch++
				if err := tx.SetSchemaMeta(ctx, staged.schemaRoot, staged.schemaEpoch); err != nil {
					t.Fatalf("SetSchemaMeta: %v", err)
				}
			}

			if op&4 != 0 {
				if err := tx.Rollback(); err != nil {
					t.Fatalf("Rollback: %v", err)
				}
			} else {
				if err := tx.Commit(ctx); err != nil {
					t.Fatalf("Commit: %v", err)
				}
				oracle = staged
				if encrypted {
					oracle.minEncWrite = p.Stats().EncryptedPageWrites
				}
			}

			if op&8 != 0 {
				crashSeed := uint64(op)*131 + uint64(step) + 1
				var err error
				switch op % 3 {
				case 0:
					fs = fs.CrashProcess()
				case 1:
					fs, err = fs.CrashOS(crashSeed, simvfs.DefaultCrashOptions())
				case 2:
					fs, err = fs.CrashPowerLoss(crashSeed, simvfs.DefaultCrashOptions())
				}
				if err != nil {
					t.Fatalf("crash injection failed: %v", err)
				}
				// Stop the crashed Pager's background goroutines after crash-cloning fs so continuous fuzzing does not leak.
				_ = p.Close()
				p = nil

				func() {
					ro, rerr := Open(ctx, "fuzz.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
					if rerr != nil {
						t.Fatalf("ro Open after crash: %v", rerr)
					}
					defer func() { _ = ro.Close() }()
					verifyModelParity(t, ro, oracle, encrypted)
				}()

				p, err = Open(ctx, "fuzz.db", Options{
					FS:             fs,
					EncryptionKey:  key,
					CacheSizeBytes: MinCacheFrames * page.PageSize,
					Durability:     DurabilityPowerLoss,
				})
				if err != nil {
					t.Fatalf("rw Open after crash: %v", err)
				}
				verifyModelParity(t, p, oracle, encrypted)
				if encrypted {
					oracle.minEncWrite = p.Stats().EncryptedPageWrites
				}
			}
		}
		if p != nil {
			if err := p.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			p = nil
		}
	})
}

func FuzzCorruptFileOpenAndInspect(f *testing.F) {
	readMemFile := func(fs vfs.FS, path string) []byte {
		fh, err := fs.Open(path, vfs.OpenOptions{ReadOnly: true})
		if err != nil {
			return nil
		}
		defer func() { _ = fh.Close() }()
		sz, err := fh.Size()
		if err != nil || sz <= 0 {
			return nil
		}
		out := make([]byte, sz)
		n, _ := fh.ReadAt(out, 0)
		return out[:n]
	}

	buildSeed := func(encrypted bool) ([]byte, []byte) {
		fs := vfs.NewMemFS()
		var key []byte
		if encrypted {
			key = testKey(9)
		}
		ctx := f.Context()
		p, err := Open(ctx, "seed.db", Options{
			FS:             fs,
			EncryptionKey:  key,
			CacheSizeBytes: MinCacheFrames * page.PageSize,
			Durability:     DurabilityProcessCrash,
		})
		if err != nil {
			f.Fatalf("seed Open: %v", err)
		}
		if err := p.Update(ctx, func(rw PageReadWriter) error {
			w, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			writePatternPage(w, 42)
			w.Release()
			return nil
		}); err != nil {
			f.Fatalf("seed Update: %v", err)
		}
		if err := p.Close(); err != nil {
			f.Fatalf("seed Close: %v", err)
		}
		return readMemFile(fs, "seed.db"), readMemFile(fs, "seed.db-wal")
	}

	plainDB, plainWAL := buildSeed(false)
	encDB, encWAL := buildSeed(true)
	f.Add(plainDB, plainWAL, false)
	f.Add(encDB, encWAL, true)
	f.Add([]byte{}, []byte{}, false)
	f.Add(make([]byte, 512), make([]byte, 128), false)
	f.Add(plainDB[:min(len(plainDB), page.PageSize)], []byte{1, 2, 3}, false)

	f.Fuzz(func(t *testing.T, dbBytes, walBytes []byte, encrypted bool) {
		const maxFileBytes = 64 << 10
		if len(dbBytes) > maxFileBytes {
			dbBytes = dbBytes[:maxFileBytes]
		}
		if len(walBytes) > maxFileBytes {
			walBytes = walBytes[:maxFileBytes]
		}
		fs := vfs.NewMemFS()
		writeFile := func(name string, data []byte) {
			fh, err := fs.Open(name, vfs.OpenOptions{Create: true, Truncate: true})
			if err != nil {
				t.Fatalf("fs.Open(%s): %v", name, err)
			}
			if len(data) > 0 {
				if _, err := fh.WriteAt(data, 0); err != nil {
					_ = fh.Close()
					t.Fatalf("WriteAt(%s): %v", name, err)
				}
			}
			if err := fh.Close(); err != nil {
				t.Fatalf("Close(%s): %v", name, err)
			}
		}
		writeFile("fuzz.db", dbBytes)
		if len(walBytes) > 0 {
			writeFile("fuzz.db-wal", walBytes)
		}

		var key []byte
		if encrypted {
			key = testKey(9)
		}
		iopts := InspectOptions{FS: fs, EncryptionKey: key}
		_, _ = InspectHeader(fs, "fuzz.db", iopts)
		_, _ = InspectWAL(fs, "fuzz.db", iopts)
		_, _ = InspectPage(fs, "fuzz.db", page.ID(0), iopts)
		_, _ = InspectPage(fs, "fuzz.db", page.ID(1), iopts)
		_, _ = InspectFreelist(fs, "fuzz.db", iopts)

		ctx := t.Context()
		for _, ro := range []bool{true, false} {
			p, err := Open(ctx, "fuzz.db", Options{
				FS:             fs,
				ReadOnly:       ro,
				EncryptionKey:  key,
				CacheSizeBytes: MinCacheFrames * page.PageSize,
				Durability:     DurabilityProcessCrash,
				NoCreate:       true,
			})
			if err != nil {
				continue
			}
			_ = p.View(ctx, func(rtx *ReadTx) error {
				if v, verr := rtx.ReadPage(ctx, page.ID(0)); verr == nil {
					v.Release()
				}
				if v, verr := rtx.ReadPage(ctx, page.ID(1)); verr == nil {
					v.Release()
				}
				_, _ = p.VerifyFreeList(ctx, rtx)
				if pinned := rtx.PinnedCount(); pinned != 0 {
					t.Fatalf("pin leak (ro=%v): %d", ro, pinned)
				}
				return nil
			})
			_ = p.Close()
		}
	})
}
