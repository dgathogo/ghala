package pager

import (
	"testing"

	"ghala.dev/internal/page"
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
			// Allocate a fresh page or overwrite/free an existing page cleanly.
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
