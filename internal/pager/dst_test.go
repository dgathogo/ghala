package pager

import (
	"encoding/binary"
	"errors"
	"maps"
	"math/rand/v2"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs/simvfs"
)

type oracleModel struct {
	totalPages  uint32
	schemaRoot  page.ID
	schemaEpoch uint64
	pages       map[page.ID]uint64
	minEncWrite uint64
}

func newOracleModel() *oracleModel {
	return &oracleModel{
		totalPages: 1,
		pages:      make(map[page.ID]uint64),
	}
}

func (m *oracleModel) clone() *oracleModel {
	cp := &oracleModel{
		totalPages:  m.totalPages,
		schemaRoot:  m.schemaRoot,
		schemaEpoch: m.schemaEpoch,
		pages:       make(map[page.ID]uint64, len(m.pages)),
		minEncWrite: m.minEncWrite,
	}
	maps.Copy(cp.pages, m.pages)
	return cp
}

func verifyModelParity(t *testing.T, p *Pager, m *oracleModel, encrypted bool) {
	t.Helper()
	ctx := t.Context()
	if err := p.View(ctx, func(rtx *ReadTx) error {
		sb := rtx.Superblock()
		if sb.TotalPages != m.totalPages {
			t.Fatalf("TotalPages = %d, oracle = %d", sb.TotalPages, m.totalPages)
		}
		if sb.SchemaRootPageID != m.schemaRoot || sb.SchemaEpoch != m.schemaEpoch {
			t.Fatalf(
				"Schema = (%d,%d), oracle = (%d,%d)",
				sb.SchemaRootPageID, sb.SchemaEpoch, m.schemaRoot, m.schemaEpoch,
			)
		}
		if encrypted && p.Stats().EncryptedPageWrites < m.minEncWrite {
			t.Fatalf("EncryptedPageWrites = %d < oracle min %d", p.Stats().EncryptedPageWrites, m.minEncWrite)
		}
		for id, wantTag := range m.pages {
			v, err := rtx.ReadPage(ctx, id)
			if err != nil {
				return err
			}
			got := binary.LittleEndian.Uint64(v.Payload()[:8])
			v.Release()
			if got != wantTag {
				t.Fatalf("page %d tag = %d, oracle = %d", id, got, wantTag)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verifyModelParity failed: %v", err)
	}
}

func runDSTSeed(t *testing.T, seed uint64, sectorSize int, encrypted bool) {
	t.Helper()
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(seed, seed^0xA5A5A5A5))
	var key []byte
	if encrypted {
		key = testKey(byte(seed))
	}

	fs := newTestSimFS(t, sectorSize, simvfs.FaultConfig{})
	oracle := newOracleModel()

	p, err := Open(ctx, "dst.db", Options{
		FS:             fs,
		EncryptionKey:  key,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
		Durability:     DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if encrypted {
		oracle.minEncWrite = p.Stats().EncryptedPageWrites
	}

	tagSeq := uint64(100)
	for step := range 12 {
		// Run a transaction with allocations, updates, and occasional savepoint/rollback.
		staged := oracle.clone()
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("step %d BeginWrite: %v", step, err)
		}

		ops := 3 + rng.IntN(6)
		for op := range ops {
			if staged.totalPages == 1 || rng.IntN(3) == 0 {
				w, err := tx.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					t.Fatalf("AllocPage: %v", err)
				}
				tagSeq++
				writePatternPage(w, tagSeq)
				staged.pages[w.ID()] = tagSeq
				staged.totalPages++
				w.Release()
			} else {
				id := page.ID(1 + rng.IntN(int(staged.totalPages-1)))
				w, err := tx.WritePage(ctx, id)
				if err != nil {
					t.Fatalf("WritePage(%d): %v", id, err)
				}
				tagSeq++
				writePatternPage(w, tagSeq)
				staged.pages[id] = tagSeq
				w.Release()
			}
			if op == 1 && rng.IntN(2) == 0 {
				if err := tx.Savepoint(ctx, "sp"); err != nil {
					t.Fatalf("Savepoint: %v", err)
				}
				snap := staged.clone()
				// Mutate one page after savepoint, then maybe roll back to sp.
				id := page.ID(1 + rng.IntN(int(staged.totalPages-1)))
				w, err := tx.WritePage(ctx, id)
				if err != nil {
					t.Fatalf("WritePage post-sp: %v", err)
				}
				tagSeq++
				writePatternPage(w, tagSeq)
				w.Release()
				if rng.IntN(2) == 0 {
					if err := tx.RollbackTo(ctx, "sp"); err != nil {
						t.Fatalf("RollbackTo: %v", err)
					}
					staged = snap
				} else {
					staged.pages[id] = tagSeq
					_ = tx.ReleaseSavepoint("sp")
				}
			}
		}

		if rng.IntN(4) == 0 && staged.totalPages > 1 {
			staged.schemaRoot = 1
			staged.schemaEpoch++
			if err := tx.SetSchemaMeta(ctx, staged.schemaRoot, staged.schemaEpoch); err != nil {
				t.Fatalf("SetSchemaMeta: %v", err)
			}
		}

		if rng.IntN(5) == 0 {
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

		// Periodically crash using CrashProcess, CrashOS, or CrashPowerLoss (and chained CrashProcess -> rw Open -> Commit -> CrashPowerLoss).
		if step%3 == 2 {
			switch rng.IntN(3) {
			case 0:
				// Chained CrashProcess -> rw Open -> DurabilityPowerLoss Commit -> CrashPowerLoss!
				fs1 := fs.CrashProcess()
				p1, err := Open(ctx, "dst.db", Options{
					FS:             fs1,
					EncryptionKey:  key,
					CacheSizeBytes: MinCacheFrames * page.PageSize,
					Durability:     DurabilityPowerLoss,
				})
				if err != nil {
					t.Fatalf("chained Open after CrashProcess: %v", err)
				}
				verifyModelParity(t, p1, oracle, encrypted)

				// Start uncommitted dirty write on p1? No, do a DurabilityPowerLoss Commit, then CrashPowerLoss.
				wtx, err := p1.BeginWrite(ctx)
				if err != nil {
					t.Fatalf("chained BeginWrite: %v", err)
				}
				cw, err := wtx.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					t.Fatalf("chained AllocPage: %v", err)
				}
				tagSeq++
				writePatternPage(cw, tagSeq)
				oracle.pages[cw.ID()] = tagSeq
				oracle.totalPages++
				cw.Release()
				if err := wtx.Commit(ctx); err != nil {
					t.Fatalf("chained Commit: %v", err)
				}
				if encrypted {
					oracle.minEncWrite = p1.Stats().EncryptedPageWrites
				}
				fs, err = fs1.CrashPowerLoss(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashPowerLoss: %v", err)
				}
			case 1:
				var err error
				fs, err = fs.CrashOS(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashOS: %v", err)
				}
			case 2:
				var err error
				fs, err = fs.CrashPowerLoss(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashPowerLoss: %v", err)
				}
			}

			// Verify zero-write ReadOnly open matches oracle, then reopen rw.
			ro, err := Open(ctx, "dst.db", Options{FS: fs, ReadOnly: true, EncryptionKey: key})
			if err != nil {
				t.Fatalf("ro Open after crash: %v", err)
			}
			verifyModelParity(t, ro, oracle, encrypted)
			_ = ro.Close()

			p, err = Open(ctx, "dst.db", Options{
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

	_ = p.Close()
}

func TestSimVFSMultiSeedCrashDST(t *testing.T) {
	seeds := []uint64{1, 7, 42, 1337}
	sectors := []int{512, 4096}
	for _, sec := range sectors {
		for _, enc := range []bool{false, true} {
			for _, seed := range seeds {
				runDSTSeed(t, seed, sec, enc)
			}
		}
	}
}

func TestSimVFSFaultInjectionDST(t *testing.T) {
	ctx := t.Context()
	fs := newTestSimFS(t, 512, simvfs.FaultConfig{})
	key := testKey(11)
	oracle := newOracleModel()

	p, err := Open(ctx, "fault.db", Options{
		FS:             fs,
		EncryptionKey:  key,
		CacheSizeBytes: MinCacheFrames * page.PageSize,
		Durability:     DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Inject probabilistic short reads/writes/sync faults across commits, then crash and verify committed oracle!
	_ = fs.SetFaults(simvfs.FaultConfig{
		ShortReadProb:  0.10,
		ShortWriteProb: 0.10,
		SyncErrProb:    0.10,
		FaultSeed:      99,
	})

	tag := uint64(500)
	for i := range 20 {
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			if errors.Is(err, ErrPagerBroken) {
				break
			}
			t.Fatalf("BeginWrite %d: %v", i, err)
		}
		staged := oracle.clone()
		w, err := tx.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			_ = tx.Rollback()
			if errors.Is(err, ErrPagerBroken) {
				break
			}
			continue
		}
		tag++
		writePatternPage(w, tag)
		staged.pages[w.ID()] = tag
		staged.totalPages++
		w.Release()

		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback()
			if errors.Is(err, ErrPagerBroken) {
				break
			}
			continue
		}
		oracle = staged
		oracle.minEncWrite = p.Stats().EncryptedPageWrites
	}

	_ = fs.SetFaults(simvfs.FaultConfig{})
	_ = p.Close()

	crashed, err := fs.CrashPowerLoss(777, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	p2, err := Open(ctx, "fault.db", Options{
		FS:            crashed,
		EncryptionKey: key,
		Durability:    DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("reopen after faulted DST: %v", err)
	}
	verifyModelParity(t, p2, oracle, true)
	_ = p2.Close()
}
