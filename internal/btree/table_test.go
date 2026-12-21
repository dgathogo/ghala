package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func openMemPager(t *testing.T, encrypted bool, reserve uint16) *pager.Pager {
	t.Helper()
	opts := pager.Options{
		FS:         vfs.NewMemFS(),
		Durability: pager.DurabilityProcessCrash,
	}
	if encrypted {
		key := make([]byte, 32)
		for i := range key {
			key[i] = byte(i + 1)
		}
		opts.EncryptionKey = key
		opts.ReservedBytes = reserve
	}
	p, err := pager.Open(t.Context(), "mem_btree.db", opts)
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("pager.Close: %v", err)
		}
	})
	return p
}

func openTestPager(t *testing.T, encrypted bool, reserve uint16, cacheBytes int64) (*pager.Pager, *simvfs.SimFS) {
	t.Helper()
	fs, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 4096})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	opts := pager.Options{
		FS:             fs,
		CacheSizeBytes: cacheBytes,
		Durability:     pager.DurabilityPowerLoss,
	}
	if encrypted {
		key := make([]byte, 32)
		for i := range key {
			key[i] = byte(i + 1)
		}
		opts.EncryptionKey = key
		opts.ReservedBytes = reserve
	}
	p, err := pager.Open(t.Context(), "btree_test.db", opts)
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("pager.Close: %v", err)
		}
	})
	return p, fs
}

func makeRowPayload(key int64, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte((int(key)*37 + i*13 + (i >> 8)) & 0xff)
	}
	if size >= 8 {
		binary.LittleEndian.PutUint64(out[:8], uint64(key))
	}
	return out
}

func verifyFreeList(t *testing.T, p *pager.Pager) {
	t.Helper()
	ctx := t.Context()
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		_, err := p.VerifyFreeList(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("VerifyFreeList: %v", err)
	}
}

func assertPinnedZero(t *testing.T, rw pager.PageReadWriter) {
	t.Helper()
	if wt, ok := rw.(*pager.WriteTx); ok && wt.PinnedCount() != 0 {
		t.Fatalf("PinnedCount = %d, want 0", wt.PinnedCount())
	}
}

func treeDepth(t *testing.T, r pager.PageReader, root page.ID) int {
	t.Helper()
	ctx := t.Context()
	curr := root
	depth := 1
	for {
		v, err := r.ReadPage(ctx, curr)
		if err != nil {
			t.Fatalf("ReadPage(%d): %v", curr, err)
		}
		k := v.Kind()
		if k == page.KindTableLeaf {
			v.Release()
			return depth
		}
		if k != page.KindTableInterior {
			v.Release()
			t.Fatalf("unexpected page kind %d at depth %d", k, depth)
		}
		th := v.TypeHeader()
		cellCount := int(binary.LittleEndian.Uint16(th[0:2]))
		var next page.ID
		if cellCount > 0 {
			pl := v.Payload()
			off := int(binary.LittleEndian.Uint16(pl[0:2]))
			next = page.ID(binary.LittleEndian.Uint32(pl[off : off+4]))
		} else {
			next = page.ID(binary.LittleEndian.Uint32(th[8:12]))
		}
		v.Release()
		curr = next
		depth++
		if depth > MaxTreeDepth+1 {
			t.Fatalf("depth exceeded %d", MaxTreeDepth)
		}
	}
}

func verifyTableMatchesOracle(t *testing.T, p *pager.Pager, tbl Table, oracle map[int64][]byte) {
	t.Helper()
	ctx := t.Context()
	keys := make([]int64, 0, len(oracle))
	for k := range oracle {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	err := p.View(ctx, func(rtx *pager.ReadTx) error {
		step := 1
		if len(keys) > 400 {
			step = len(keys) / 200
		}
		for i := 0; i < len(keys); i += step {
			k := keys[i]
			got, found, err := tbl.GetInto(ctx, rtx, k, nil)
			if err != nil {
				return err
			}
			if !found {
				t.Fatalf("GetInto(%d) missing", k)
			}
			if !bytes.Equal(got, oracle[k]) {
				t.Fatalf("GetInto(%d) mismatch: got len=%d want len=%d", k, len(got), len(oracle[k]))
			}
		}

		// Forward cursor scan
		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()

		ok, err := cur.First(ctx)
		if err != nil {
			return err
		}
		var fwdKeys []int64
		for ok {
			val, err := cur.Value(ctx)
			if err != nil {
				return err
			}
			k := cur.Key()
			if !bytes.Equal(val, oracle[k]) {
				t.Fatalf("forward cursor key %d mismatch", k)
			}
			fwdKeys = append(fwdKeys, k)
			ok, err = cur.Next(ctx)
			if err != nil {
				return err
			}
		}
		if !slices.Equal(fwdKeys, keys) {
			t.Fatalf("forward cursor keys len=%d want=%d", len(fwdKeys), len(keys))
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount after EOF = %d, want 0", rtx.PinnedCount())
		}

		// Reverse cursor scan
		ok, err = cur.Last(ctx)
		if err != nil {
			return err
		}
		var revKeys []int64
		for ok {
			val, err := cur.Value(ctx)
			if err != nil {
				return err
			}
			k := cur.Key()
			if !bytes.Equal(val, oracle[k]) {
				t.Fatalf("reverse cursor key %d mismatch", k)
			}
			revKeys = append(revKeys, k)
			ok, err = cur.Prev(ctx)
			if err != nil {
				return err
			}
		}
		slices.Reverse(revKeys)
		if !slices.Equal(revKeys, keys) {
			t.Fatalf("reverse cursor keys len=%d want=%d", len(revKeys), len(keys))
		}
		if err := cur.Close(); err != nil {
			return err
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount after Close = %d, want 0", rtx.PinnedCount())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("View verification failed: %v", err)
	}
}

func TestTableMultiLevelSplitsMergesBorrowsAndCollapse(t *testing.T) {
	configs := []struct {
		name      string
		encrypted bool
		reserve   uint16
		totalRows int
		wantDepth int
		useMemFS  bool
	}{
		{name: "plaintext", encrypted: false, reserve: 0, totalRows: 160, wantDepth: 2, useMemFS: false},
		{name: "encrypted_28", encrypted: true, reserve: 28, totalRows: 160, wantDepth: 2, useMemFS: false},
		{name: "encrypted_256_depth3", encrypted: true, reserve: 256, totalRows: 2300, wantDepth: 3, useMemFS: true},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			ctx := t.Context()
			var p *pager.Pager
			if cfg.useMemFS {
				p = openMemPager(t, cfg.encrypted, cfg.reserve)
			} else {
				p, _ = openTestPager(t, cfg.encrypted, cfg.reserve, int64(pager.MinCacheFrames*page.PageSize))
			}

			var tbl Table
			err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				var err error
				tbl, err = CreateTable(ctx, rw)
				if err != nil {
					return err
				}
				assertPinnedZero(t, rw)
				return nil
			})
			if err != nil {
				t.Fatalf("CreateTable: %v", err)
			}
			origRoot := tbl.Root

			oracle := make(map[int64][]byte)

			totalRows := cfg.totalRows
			keys := make([]int64, totalRows)
			for i := range totalRows {
				keys[i] = int64(i*2 - 2000)
			}
			rng := rand.New(rand.NewPCG(42, 99))
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

			batchSize := 400
			if cfg.useMemFS {
				batchSize = totalRows
			}
			for start := 0; start < len(keys); start += batchSize {
				end := min(start+batchSize, len(keys))
				err := p.Update(ctx, func(rw pager.PageReadWriter) error {
					for _, k := range keys[start:end] {
						row := makeRowPayload(k, 1800)
						if err := tbl.Insert(ctx, rw, k, row); err != nil {
							return err
						}
						oracle[k] = row
					}
					assertPinnedZero(t, rw)
					return nil
				})
				if err != nil {
					t.Fatalf("batch insert [%d:%d]: %v", start, end, err)
				}
			}

			if tbl.Root != origRoot {
				t.Fatalf("Root changed after splits: got %d want %d", tbl.Root, origRoot)
			}

			_ = p.View(ctx, func(rtx *pager.ReadTx) error {
				d := treeDepth(t, rtx, tbl.Root)
				if d < cfg.wantDepth {
					t.Fatalf("tree depth = %d, want >= %d", d, cfg.wantDepth)
				}
				return nil
			})

			err = p.Update(ctx, func(rw pager.PageReadWriter) error {
				err := tbl.Insert(ctx, rw, keys[0], []byte("dup"))
				if !errors.Is(err, ErrDuplicateKey) {
					t.Fatalf("duplicate Insert err = %v, want ErrDuplicateKey", err)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("dup check update: %v", err)
			}

			verifyTableMatchesOracle(t, p, tbl, oracle)

			// Put updates: shrink & grow across MaxInlineCellSize boundary
			err = p.Update(ctx, func(rw pager.PageReadWriter) error {
				for i := range min(200, totalRows) {
					k := keys[i]
					var row []byte
					switch i % 3 {
					case 0:
						row = makeRowPayload(k, 32)
					case 1:
						row = makeRowPayload(k, MaxInlineCellSize)
					case 2:
						row = makeRowPayload(k, MaxInlineCellSize+2500)
					}
					if err := tbl.Put(ctx, rw, k, row); err != nil {
						return err
					}
					oracle[k] = row
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Put updates: %v", err)
			}
			verifyTableMatchesOracle(t, p, tbl, oracle)

			// Delete ~95% of keys -> triggers borrows & merges
			delLimit := totalRows - 60
			for start := 0; start < delLimit; start += batchSize {
				end := min(start+batchSize, delLimit)
				err := p.Update(ctx, func(rw pager.PageReadWriter) error {
					for _, k := range keys[start:end] {
						deleted, err := tbl.Delete(ctx, rw, k)
						if err != nil {
							return err
						}
						if !deleted {
							t.Fatalf("Delete(%d) = false, want true", k)
						}
						delete(oracle, k)
					}
					deleted, err := tbl.Delete(ctx, rw, math.MaxInt64)
					if err != nil || deleted {
						t.Fatalf("Delete missing = (%v, %v), want (false, nil)", deleted, err)
					}
					return nil
				})
				if err != nil {
					t.Fatalf("batch delete: %v", err)
				}
			}
			verifyTableMatchesOracle(t, p, tbl, oracle)

			// Delete remaining keys -> triggers root collapse back to single leaf at origRoot
			err = p.Update(ctx, func(rw pager.PageReadWriter) error {
				for _, k := range keys[delLimit:] {
					deleted, err := tbl.Delete(ctx, rw, k)
					if err != nil {
						return err
					}
					if !deleted {
						t.Fatalf("final Delete(%d) = false", k)
					}
					delete(oracle, k)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("final delete: %v", err)
			}
			if tbl.Root != origRoot {
				t.Fatalf("Root changed after collapse: got %d want %d", tbl.Root, origRoot)
			}
			_ = p.View(ctx, func(rtx *pager.ReadTx) error {
				if d := treeDepth(t, rtx, tbl.Root); d != 1 {
					t.Fatalf("collapsed depth = %d, want 1", d)
				}
				return nil
			})
			verifyTableMatchesOracle(t, p, tbl, oracle)
			verifyFreeList(t, p)
		})
	}
}

func TestWholeRowTOASTLifecycleAndDropZeroLeak(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, true, 256, int64(pager.MinCacheFrames*page.PageSize))

	var tbl Table
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		return err
	})
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	big1 := makeRowPayload(1, 3*7904+111)
	big2 := makeRowPayload(2, 2*7904+55)
	big3 := makeRowPayload(3, MaxInlineCellSize+1)
	small := makeRowPayload(2, 40)

	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := tbl.Insert(ctx, rw, 1, big1); err != nil {
			return err
		}
		if err := tbl.Insert(ctx, rw, 2, big2); err != nil {
			return err
		}
		if err := tbl.Insert(ctx, rw, 3, big3); err != nil {
			return err
		}
		if err := tbl.Put(ctx, rw, 2, small); err != nil {
			return err
		}
		big1b := makeRowPayload(1, 2*7904+17)
		if err := tbl.Put(ctx, rw, 1, big1b); err != nil {
			return err
		}
		big1 = big1b
		deleted, err := tbl.Delete(ctx, rw, 3)
		if err != nil || !deleted {
			t.Fatalf("Delete(3) = (%v, %v)", deleted, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TOAST update/delete: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		v1, ok, err := tbl.GetInto(ctx, rtx, 1, nil)
		if err != nil || !ok || !bytes.Equal(v1, big1) {
			t.Fatalf("GetInto(1) = (%v, %v), len=%d", ok, err, len(v1))
		}
		v2, ok, err := tbl.GetInto(ctx, rtx, 2, nil)
		if err != nil || !ok || !bytes.Equal(v2, small) {
			t.Fatalf("GetInto(2) = (%v, %v), len=%d", ok, err, len(v2))
		}
		_, ok, err = tbl.GetInto(ctx, rtx, 3, nil)
		if err != nil || ok {
			t.Fatalf("GetInto(3) = (%v, %v), want (false, nil)", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		for k := int64(10); k < 60; k++ {
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1000)); err != nil {
				return err
			}
		}
		if err := tbl.Insert(ctx, rw, 999, makeRowPayload(999, 25000)); err != nil {
			return err
		}
		return tbl.Drop(ctx, rw)
	})
	if err != nil {
		t.Fatalf("Drop: %v", err)
	}

	verifyFreeList(t, p)

	var totalPages uint32
	_ = p.View(ctx, func(rtx *pager.ReadTx) error {
		totalPages = rtx.TotalPages()
		return nil
	})
	stats := p.Stats()
	if stats.FreePagesAvailable+stats.FreePagesPending != totalPages-1 {
		t.Fatalf(
			"freed pages = %d (avail=%d pending=%d), want TotalPages-1 = %d",
			stats.FreePagesAvailable+stats.FreePagesPending,
			stats.FreePagesAvailable,
			stats.FreePagesPending,
			totalPages-1,
		)
	}
}

func TestTableCursorSeekAndZigZagBoundaries(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))

	var tbl Table
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		return err
	})
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		if ok, err := cur.First(ctx); err != nil || ok {
			t.Fatalf("empty First = (%v, %v)", ok, err)
		}
		if ok, err := cur.Last(ctx); err != nil || ok {
			t.Fatalf("empty Last = (%v, %v)", ok, err)
		}
		if ok, err := cur.Seek(ctx, 10); err != nil || ok {
			t.Fatalf("empty Seek = (%v, %v)", ok, err)
		}
		if cur.Valid() {
			t.Fatalf("empty cursor Valid = true")
		}
		if err := cur.Close(); err != nil {
			return err
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("idempotent Close err: %v", err)
		}
		if _, err := cur.First(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("First after Close = %v, want ErrCursorClosed", err)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d", rtx.PinnedCount())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("empty cursor view: %v", err)
	}

	const count = 60
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		for i := 1; i <= count; i++ {
			k := int64(i * 10)
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1500)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("populate: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()

		ok, err := cur.Seek(ctx, -5)
		if err != nil || !ok || cur.Key() != 10 {
			t.Fatalf("Seek(-5) = (%v, %v, key=%d)", ok, err, cur.Key())
		}
		ok, err = cur.Prev(ctx)
		if err != nil || ok || cur.Valid() {
			t.Fatalf("Prev at min = (%v, %v, valid=%v)", ok, err, cur.Valid())
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount after Prev EOF = %d", rtx.PinnedCount())
		}

		for i := 1; i <= count; i++ {
			exact := int64(i * 10)
			ok, err = cur.Seek(ctx, exact)
			if err != nil || !ok || cur.Key() != exact {
				t.Fatalf("Seek(%d) = (%v, %v, key=%d)", exact, ok, err, cur.Key())
			}
			ok, err = cur.Seek(ctx, exact-3)
			if err != nil || !ok || cur.Key() != exact {
				t.Fatalf("Seek(%d) = (%v, %v, key=%d)", exact-3, ok, err, cur.Key())
			}
		}

		ok, err = cur.Seek(ctx, count*10+1)
		if err != nil || ok || cur.Valid() {
			t.Fatalf("Seek(>max) = (%v, %v, valid=%v)", ok, err, cur.Valid())
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount after Seek(>max) = %d", rtx.PinnedCount())
		}

		if ok, err := cur.First(ctx); err != nil || !ok {
			t.Fatalf("First: %v %v", ok, err)
		}
		for i := 1; i < count; i++ {
			wantNext := int64((i + 1) * 10)
			wantCurr := int64(i * 10)
			ok, err := cur.Next(ctx)
			if err != nil || !ok || cur.Key() != wantNext {
				t.Fatalf("zigzag Next(%d) = (%v, %v, %d)", wantNext, ok, err, cur.Key())
			}
			ok, err = cur.Prev(ctx)
			if err != nil || !ok || cur.Key() != wantCurr {
				t.Fatalf("zigzag Prev(%d) = (%v, %v, %d)", wantCurr, ok, err, cur.Key())
			}
			ok, err = cur.Next(ctx)
			if err != nil || !ok || cur.Key() != wantNext {
				t.Fatalf("zigzag Next2(%d) = (%v, %v, %d)", wantNext, ok, err, cur.Key())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cursor View: %v", err)
	}
}

func TestMVCCSnapshotIsolationConcurrentWritersAndReaders(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, false, 0, int64(32*page.PageSize))

	var tbl Table
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		for k := int64(1); k <= 50; k++ {
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 800)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	snap, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = snap.Close() }()

	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	wg.Go(func() {
		for round := range 5 {
			err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				base := int64(100 + round*40)
				for i := range int64(40) {
					sz := 900
					if i%7 == 0 {
						sz = 5000
					}
					if err := tbl.Put(ctx, rw, base+i, makeRowPayload(base+i, sz)); err != nil {
						return err
					}
				}
				if round%2 == 1 {
					for k := int64(1); k <= 25; k++ {
						if _, err := tbl.Delete(ctx, rw, k); err != nil {
							return err
						}
					}
				}
				return nil
			})
			if err != nil {
				errCh <- err
				return
			}
		}
	})

	for range 2 {
		wg.Go(func() {
			for range 15 {
				err := p.View(ctx, func(rtx *pager.ReadTx) error {
					cur, err := tbl.OpenCursor(ctx, rtx)
					if err != nil {
						return err
					}
					defer func() { _ = cur.Close() }()
					ok, err := cur.First(ctx)
					var prev int64 = math.MinInt64
					for err == nil && ok {
						if cur.Key() <= prev {
							return errors.New("non-increasing key in concurrent scan")
						}
						prev = cur.Key()
						if _, err := cur.Value(ctx); err != nil {
							return err
						}
						ok, err = cur.Next(ctx)
					}
					return err
				})
				if err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}

	for k := int64(1); k <= 50; k++ {
		got, ok, err := tbl.GetInto(ctx, snap, k, nil)
		if err != nil || !ok || !bytes.Equal(got, makeRowPayload(k, 800)) {
			t.Fatalf("old snapshot GetInto(%d) = (%v, %v, len=%d)", k, ok, err, len(got))
		}
	}
	if snap.PinnedCount() != 0 {
		t.Fatalf("snap PinnedCount = %d", snap.PinnedCount())
	}
}

func TestSavepointRollbackPreservesTreeAndFreeList(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))

	var tbl Table
	oracle := make(map[int64][]byte)
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		for k := int64(1); k <= 30; k++ {
			row := makeRowPayload(k, 1200)
			if err := tbl.Insert(ctx, rw, k, row); err != nil {
				return err
			}
			oracle[k] = row
		}

		if err := rw.Savepoint(ctx, "sp1"); err != nil {
			return err
		}
		for k := int64(31); k <= 80; k++ {
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 3000)); err != nil {
				return err
			}
		}
		for k := int64(1); k <= 15; k++ {
			if _, err := tbl.Delete(ctx, rw, k); err != nil {
				return err
			}
		}
		if err := rw.RollbackTo(ctx, "sp1"); err != nil {
			return err
		}
		return rw.ReleaseSavepoint("sp1")
	})
	if err != nil {
		t.Fatalf("savepoint Update: %v", err)
	}

	verifyTableMatchesOracle(t, p, tbl, oracle)
	verifyFreeList(t, p)
}

func TestCorruptTreePagesAdversarial(t *testing.T) {
	ctx := t.Context()

	t.Run("bad_kind_and_flags", func(t *testing.T) {
		p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
		var tbl Table
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			w, err := rw.WritePage(ctx, tbl.Root)
			if err != nil {
				return err
			}
			_ = w.SetKind(page.KindOverflow)
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("bad kind GetInto err = %v, want ErrCorruptTree", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})
	})

	t.Run("truncated_slot_dir_and_oob_cell_offset", func(t *testing.T) {
		p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
		var tbl Table
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			if err := tbl.Insert(ctx, rw, 1, []byte("hello")); err != nil {
				return err
			}
			w, err := rw.WritePage(ctx, tbl.Root)
			if err != nil {
				return err
			}
			binary.LittleEndian.PutUint16(w.TypeHeader()[0:2], 5000)
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("truncated slot dir err = %v, want ErrCorruptTree", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})

		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := rw.WritePage(ctx, tbl.Root)
			if err != nil {
				return err
			}
			binary.LittleEndian.PutUint16(w.TypeHeader()[0:2], 1)
			binary.LittleEndian.PutUint16(w.TypeHeader()[2:4], 8100)
			binary.LittleEndian.PutUint16(w.Payload()[0:2], 8158)
			w.Release()
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("OOB cell offset err = %v, want ErrCorruptTree", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})
	})

	t.Run("unsorted_and_duplicate_separator_keys", func(t *testing.T) {
		p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
		var rootID, c1, c2, c3 page.ID
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			w1, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c1 = w1.ID()
			w1.Release()
			w2, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c2 = w2.ID()
			w2.Release()
			w3, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c3 = w3.ID()
			w3.Release()

			wr, _ := rw.AllocPage(ctx, page.KindTableInterior)
			rootID = wr.ID()
			pl := wr.Payload()
			th := wr.TypeHeader()
			binary.LittleEndian.PutUint16(th[0:2], 2)
			off1 := uint16(len(pl) - 12)
			off2 := uint16(len(pl) - 24)
			binary.LittleEndian.PutUint16(th[2:4], off2)
			binary.LittleEndian.PutUint32(th[8:12], uint32(c3))
			binary.LittleEndian.PutUint16(pl[0:2], off1)
			binary.LittleEndian.PutUint16(pl[2:4], off2)
			binary.LittleEndian.PutUint32(pl[off1:off1+4], uint32(c1))
			binary.LittleEndian.PutUint64(pl[off1+4:off1+12], 50)
			binary.LittleEndian.PutUint32(pl[off2:off2+4], uint32(c2))
			binary.LittleEndian.PutUint64(pl[off2+4:off2+12], 20)
			wr.Release()
			return nil
		})
		tbl := Table{Root: rootID}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 10, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("unsorted sep err = %v, want ErrCorruptTree", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})

		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			wr, _ := rw.WritePage(ctx, rootID)
			pl := wr.Payload()
			off1 := binary.LittleEndian.Uint16(pl[0:2])
			binary.LittleEndian.PutUint64(pl[off1+4:off1+12], 20)
			wr.Release()
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 10, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("duplicate sep err = %v, want ErrCorruptTree", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})
	})

	t.Run("depth_exceeded", func(t *testing.T) {
		p, _ := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
		var rootID page.ID
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			leaf, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			childID := leaf.ID()
			leaf.Release()
			for range MaxTreeDepth {
				in, _ := rw.AllocPage(ctx, page.KindTableInterior)
				binary.LittleEndian.PutUint16(in.TypeHeader()[0:2], 0)
				binary.LittleEndian.PutUint16(in.TypeHeader()[2:4], uint16(len(in.Payload())))
				binary.LittleEndian.PutUint32(in.TypeHeader()[8:12], uint32(childID))
				childID = in.ID()
				in.Release()
			}
			rootID = childID
			return nil
		})
		tbl := Table{Root: rootID}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrDepthExceeded) {
				t.Fatalf("depth > 32 err = %v, want ErrDepthExceeded", err)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})
	})
}

func TestSimVFSCrashRecoveryDST(t *testing.T) {
	ctx := t.Context()
	const seed = uint64(20261209)
	rng := rand.New(rand.NewPCG(seed, seed^0x5a5a5a5a))

	fs, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 4096})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	opts := pager.Options{
		FS:             fs,
		CacheSizeBytes: int64(pager.MinCacheFrames * page.PageSize),
		Durability:     pager.DurabilityPowerLoss,
	}
	p, err := pager.Open(ctx, "dst_btree.db", opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var tbl Table
	oracle := make(map[int64][]byte)
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		return err
	})
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	for step := range 8 {
		staged := maps.Clone(oracle)
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			for range 40 {
				k := int64(rng.IntN(200))
				switch rng.IntN(4) {
				case 0, 1:
					sz := 200 + rng.IntN(2400)
					row := makeRowPayload(k, sz)
					if err := tbl.Put(ctx, rw, k, row); err != nil {
						return err
					}
					staged[k] = row
				case 2:
					deleted, err := tbl.Delete(ctx, rw, k)
					if err != nil {
						return err
					}
					_, existed := staged[k]
					if deleted != existed {
						t.Fatalf("Delete(%d) = %v, oracle=%v", k, deleted, existed)
					}
					delete(staged, k)
				case 3:
					if _, _, err := tbl.GetInto(ctx, rw, k, nil); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("step %d Update: %v", step, err)
		}
		oracle = staged

		if step == 2 {
			if _, err := p.Checkpoint(ctx, pager.CheckpointPassive); err != nil {
				t.Fatalf("Checkpoint: %v", err)
			}
		}

		if step%2 == 1 {
			if err := p.Close(); err != nil {
				t.Fatalf("Close before crash: %v", err)
			}
			if step == 3 {
				fs = fs.CrashProcess()
			} else {
				fs, err = fs.CrashPowerLoss(seed+uint64(step), simvfs.DefaultCrashOptions())
				if err != nil {
					t.Fatalf("CrashPowerLoss: %v", err)
				}
			}
			opts.FS = fs
			p, err = pager.Open(ctx, "dst_btree.db", opts)
			if err != nil {
				t.Fatalf("reopen after crash step %d: %v", step, err)
			}
			verifyTableMatchesOracle(t, p, tbl, oracle)
			verifyFreeList(t, p)
		}
	}
	if err := p.Close(); err != nil {
		t.Fatalf("final Close: %v", err)
	}
}

func TestSortedReverseAndLimitsEdgeCases(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, false, 0, 0)

	// Invalid arguments / nil reader / canceled ctx
	if _, err := CreateTable(ctx, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("CreateTable(nil) = %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := (Table{Root: 1}).GetInto(canceledCtx, nil, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetInto = %v", err)
	}
	if _, _, err := (Table{Root: 0}).GetInto(ctx, nil, 1, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Root=0 GetInto = %v", err)
	}

	var tblAsc, tblDesc Table
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tblAsc, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblDesc, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		// Ascending sorted inserts + empty row
		if err := tblAsc.Insert(ctx, rw, math.MinInt64, []byte{}); err != nil {
			return err
		}
		for i := int64(1); i <= 150; i++ {
			if err := tblAsc.Insert(ctx, rw, i, makeRowPayload(i, 900)); err != nil {
				return err
			}
		}
		// Descending sorted inserts
		for i := int64(150); i >= 1; i-- {
			if err := tblDesc.Insert(ctx, rw, i, makeRowPayload(i, 900)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("sorted/reverse inserts: %v", err)
	}

	// Verify MaxValueBytes limit
	limited := Table{Root: tblAsc.Root, MaxValueBytes: 100}
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := limited.Insert(ctx, rw, 9999, makeRowPayload(9999, 200)); !errors.Is(err, ErrValueTooLarge) {
			t.Fatalf("Insert > MaxValueBytes = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("MaxValueBytes update: %v", err)
	}

	// Verify empty row & Drop on both tables
	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		v, ok, err := tblAsc.GetInto(ctx, rtx, math.MinInt64, nil)
		if err != nil || !ok || len(v) != 0 {
			t.Fatalf("GetInto(MinInt64) = (%v, %v, len=%d)", ok, err, len(v))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("View MinInt64: %v", err)
	}

	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := tblAsc.Drop(ctx, rw); err != nil {
			return err
		}
		return tblDesc.Drop(ctx, rw)
	})
	if err != nil {
		t.Fatalf("Drop sorted/reverse: %v", err)
	}
	verifyFreeList(t, p)
}

type failAllocRW struct {
	pager.PageReadWriter
	failAt int
	allocs int
	err    error
}

func (f *failAllocRW) AllocPage(ctx context.Context, kind page.Kind) (pager.WritablePage, error) {
	f.allocs++
	if f.allocs == f.failAt {
		return pager.WritablePage{}, f.err
	}
	return f.PageReadWriter.AllocPage(ctx, kind)
}

func TestAllocFailureCleanupAndCorruptEdgePaths(t *testing.T) {
	ctx := t.Context()
	p, _ := openTestPager(t, false, 0, 0)

	var tbl Table
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		// Fill root leaf near capacity (7252 + 903 = 8155 <= 8160, leaving 5 B free).
		for k := int64(1); k <= 4; k++ {
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800)); err != nil {
				return err
			}
		}
		if err := tbl.Insert(ctx, rw, 100, makeRowPayload(100, 890)); err != nil {
			return err
		}
		// Fail on the 3rd AllocPage (after 1 TOAST + 1 leaf split alloc) -> cleans up TOAST + 1st split leaf!
		injectErr := errors.New("injected alloc failure")
		fRW := &failAllocRW{PageReadWriter: rw, failAt: 3, err: injectErr}
		if err := tbl.Insert(ctx, fRW, 5, makeRowPayload(5, 2500)); !errors.Is(err, injectErr) {
			t.Fatalf("expected injected error, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("alloc failure test: %v", err)
	}
	verifyFreeList(t, p)

	// Verify cursor & error paths on invalid/closed states and corrupt sibling pointers.
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		// Split root now.
		for k := int64(5); k <= 12; k++ {
			if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("split root: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		if cur.Key() != 0 {
			t.Fatalf("unpositioned Key = %d", cur.Key())
		}
		if _, err := cur.Value(ctx); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("unpositioned Value = %v", err)
		}
		if ok, err := cur.Next(ctx); err != nil || ok {
			t.Fatalf("unpositioned Next = (%v, %v)", ok, err)
		}
		if ok, err := cur.Prev(ctx); err != nil || ok {
			t.Fatalf("unpositioned Prev = (%v, %v)", ok, err)
		}
		if err := cur.Close(); err != nil {
			return err
		}
		if _, err := cur.Last(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("closed Last = %v", err)
		}
		if _, err := cur.Seek(ctx, 1); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("closed Seek = %v", err)
		}
		if _, err := cur.Next(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("closed Next = %v", err)
		}
		if _, err := cur.Prev(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("closed Prev = %v", err)
		}
		if _, err := cur.Value(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("closed Value = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cursor closed/invalid view: %v", err)
	}

	// Corrupt NextLeaf pointer on leftmost leaf and verify Seek/Next/Drop wrap or catch it.
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		v, err := rw.ReadPage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		pl := v.Payload()
		off := int(binary.LittleEndian.Uint16(pl[0:2]))
		leftLeaf := page.ID(binary.LittleEndian.Uint32(pl[off : off+4]))
		v.Release()

		wl, err := rw.WritePage(ctx, leftLeaf)
		if err != nil {
			return err
		}
		// Point NextLeaf to an unallocated page ID (beyond TotalPages) -> ErrCorruptTree
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], rw.TotalPages()+99)
		wl.Release()
		return nil
	})
	if err != nil {
		t.Fatalf("corrupt NextLeaf: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()
		if _, err := cur.First(ctx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("corrupt NextLeaf First = %v, want ErrCorruptTree", err)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount after error = %d", rtx.PinnedCount())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("corrupt view: %v", err)
	}

	// Compact leaf via fragmented delete/insert/grow Put, and Drop empty table.
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		fragTbl, err := CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		for k := int64(1); k <= 8; k++ {
			if err := fragTbl.Insert(ctx, rw, k, makeRowPayload(k, 900)); err != nil {
				return err
			}
		}
		// Delete keys 2..6 to create fragmented free space inside content area.
		for k := int64(2); k <= 6; k++ {
			if _, err := fragTbl.Delete(ctx, rw, k); err != nil {
				return err
			}
		}
		// Grow key 1 from 900 B -> 1,900 B (triggers compact-with-replace inside leafReplaceInPlace).
		if err := fragTbl.Put(ctx, rw, 1, makeRowPayload(1, MaxInlineCellSize)); err != nil {
			return err
		}
		// Insert key 9 of 1,900 B -> triggers compactLeaf inside leafInsertInPlace.
		if err := fragTbl.Insert(ctx, rw, 9, makeRowPayload(9, MaxInlineCellSize)); err != nil {
			return err
		}
		return fragTbl.Drop(ctx, rw)
	})
	if err != nil {
		t.Fatalf("fragmented compact & drop: %v", err)
	}
}

func TestBlockingPartialSplitAndFreeToastRollback(t *testing.T) {
	ctx := t.Context()

	t.Run("writepage_root_failure_during_split_no_leak_no_partial_mutation", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		oracle := make(map[int64][]byte)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 8; k++ {
				row := makeRowPayload(k, 1800)
				if err := tbl.Insert(ctx, rw, k, row); err != nil {
					return err
				}
				oracle[k] = row
			}
			return nil
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Fill root interior or force splitLeafNode on root? Better: create a 1-leaf root, then fail WritePage(tbl.Root)
		// Wait: on a 1-leaf root, splitLeafNode releases Root first, allocates 2 pages, writes them, then calls WritePage(Root)!
		// Let's test BOTH: 1-leaf root failing WritePage(tbl.Root) after AllocPage, AND 2-level split failing WritePage(tbl.Root)!
		p1 := openMemPager(t, false, 0)
		var rTbl Table
		rOracle := make(map[int64][]byte)
		if err := p1.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			rTbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 4; k++ {
				row := makeRowPayload(k, 1800)
				if err := rTbl.Insert(ctx, rw, k, row); err != nil {
					return err
				}
				rOracle[k] = row
			}
			row10 := makeRowPayload(10, 890)
			if err := rTbl.Insert(ctx, rw, 10, row10); err != nil {
				return err
			}
			rOracle[10] = row10
			return nil
		}); err != nil {
			t.Fatalf("seed rTbl: %v", err)
		}

		injectErr := errors.New("injected write root fail")
		if err := p1.Update(ctx, func(rw pager.PageReadWriter) error {
			// Fail on the 2nd WritePage(rTbl.Root): 1st is inside splitLeafNode, 2nd is rewriting Root as interior!
			fw := &failNthWritePageRW{PageReadWriter: rw, targetID: rTbl.Root, failAt: 2, err: injectErr}
			if err := rTbl.Insert(ctx, fw, 5, makeRowPayload(5, 2500)); !errors.Is(err, injectErr) {
				t.Fatalf("expected injected write error, got %v", err)
			}
			assertPinnedZero(t, rw)
			return nil
		}); err != nil {
			t.Fatalf("commit after failed insert: %v", err)
		}

		verifyTableMatchesOracle(t, p1, rTbl, rOracle)
		verifyFreeList(t, p1)
		// Also verify TotalPages wasn't leaked (every non-root page is on freelist if allocated, or rolled back).
		var totalPages uint32
		_ = p1.View(ctx, func(rtx *pager.ReadTx) error {
			totalPages = rtx.TotalPages()
			return nil
		})
		if totalPages != 2 {
			t.Fatalf("TotalPages after rolled-back split = %d, want 2 (no leaked pages)", totalPages)
		}

		// Suppress unused warning on tbl/oracle while checking Drop/Put rollback on corrupt TOAST.
		_ = tbl
		_ = oracle
	})

	t.Run("alloc_failure_mid_split_and_corrupt_old_toast_preserves_state", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		oracle := make(map[int64][]byte)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 4; k++ {
				row := makeRowPayload(k, 1800)
				if err := tbl.Insert(ctx, rw, k, row); err != nil {
					return err
				}
				oracle[k] = row
			}
			row10 := makeRowPayload(10, 890)
			if err := tbl.Insert(ctx, rw, 10, row10); err != nil {
				return err
			}
			oracle[10] = row10
			return nil
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Fail on 2nd AllocPage of inline leaf split (after 1st split page already allocated!) and commit WriteTx.
		injectErr := errors.New("alloc 2 fail")
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			fRW := &failAllocRW{PageReadWriter: rw, failAt: 2, err: injectErr}
			if err := tbl.Insert(ctx, fRW, 5, makeRowPayload(5, 500)); !errors.Is(err, injectErr) {
				t.Fatalf("expected alloc 2 error, got %v", err)
			}
			assertPinnedZero(t, rw)
			return nil
		}); err != nil {
			t.Fatalf("commit after alloc 2 fail: %v", err)
		}
		verifyTableMatchesOracle(t, p, tbl, oracle)
		verifyFreeList(t, p)
		var totalPages uint32
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			totalPages = rtx.TotalPages()
			return nil
		})
		if totalPages != 2 {
			t.Fatalf("TotalPages = %d, want 2 (no leaked page from alloc #1)", totalPages)
		}
	})

	t.Run("put_and_delete_preserve_key_when_old_toast_chain_corrupt", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			return tbl.Insert(ctx, rw, 1, makeRowPayload(1, 3000))
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Corrupt overflow page (page 2) kind so FreeToast fails.
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := rw.WritePage(ctx, 2)
			if err != nil {
				return err
			}
			_ = w.SetKind(page.KindTableLeaf)
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("corrupt toast: %v", err)
		}

		// Put and Delete must fail AND leave key 1 intact in the leaf!
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := tbl.Put(ctx, rw, 1, []byte("small")); !errors.Is(err, record.ErrCorruptToast) {
				t.Fatalf("Put with corrupt old toast = %v, want ErrCorruptToast", err)
			}
			if _, err := tbl.Delete(ctx, rw, 1); !errors.Is(err, record.ErrCorruptToast) {
				t.Fatalf("Delete with corrupt old toast = %v, want ErrCorruptToast", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			cur, err := tbl.OpenCursor(ctx, rtx)
			if err != nil {
				return err
			}
			defer func() { _ = cur.Close() }()
			ok, err := cur.First(ctx)
			if err != nil || !ok || cur.Key() != 1 {
				t.Fatalf("key 1 must still exist after rolled-back Put/Delete: ok=%v err=%v key=%d", ok, err, cur.Key())
			}
			return nil
		})
	})
}

type failNthWritePageRW struct {
	pager.PageReadWriter
	targetID page.ID
	failAt   int
	writes   int
	err      error
}

func (f *failNthWritePageRW) WritePage(ctx context.Context, id page.ID) (pager.WritablePage, error) {
	if id == f.targetID {
		f.writes++
		if f.writes == f.failAt {
			return pager.WritablePage{}, f.err
		}
	}
	return f.PageReadWriter.WritePage(ctx, id)
}

func TestHostileSlottedValidationMajor1And2(t *testing.T) {
	ctx := t.Context()

	t.Run("bogus_huge_cellCount_and_overlapping_leaf_cells", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl, _ = CreateTable(ctx, rw)
			_ = tbl.Insert(ctx, rw, 1, []byte("alpha"))
			_ = tbl.Insert(ctx, rw, 2, []byte("bravo"))

			// 1. Bogus cellCount = 1000 with contentStart = 2000 (passes 2*cellCount <= contentStart, exceeds maxLeafCellsPerPage!)
			w, _ := rw.WritePage(ctx, tbl.Root)
			binary.LittleEndian.PutUint16(w.TypeHeader()[0:2], 1000)
			binary.LittleEndian.PutUint16(w.TypeHeader()[2:4], 2000)
			w.Release()
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("bogus cellCount err = %v, want ErrCorruptTree", err)
			}
			return nil
		})

		// 2. Overlapping leaf cell slots with strictly ascending keys (cell 1 starts inside cell 0 payload).
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl2, _ := CreateTable(ctx, rw)
			_ = tbl2.Insert(ctx, rw, 1, bytes.Repeat([]byte("a"), 14))
			_ = tbl2.Insert(ctx, rw, 2, []byte("bbb"))
			w, _ := rw.WritePage(ctx, tbl2.Root)
			pl := w.Payload()
			th := w.TypeHeader()
			off0 := len(pl) - 25 // key=1, flags=inline, len=14 -> [len-25, len)
			off1 := len(pl) - 14 // key=2, flags=inline, len=3  -> [len-14, len) overlaps cell 0!
			binary.LittleEndian.PutUint16(th[2:4], uint16(off0))
			binary.LittleEndian.PutUint16(th[4:6], 0)
			binary.LittleEndian.PutUint16(pl[0:2], uint16(off0))
			binary.LittleEndian.PutUint16(pl[2:4], uint16(off1))
			// Cell 0 header at off0.
			binary.LittleEndian.PutUint64(pl[off0:off0+8], 1)
			pl[off0+8] = cellFlagInline
			binary.LittleEndian.PutUint16(pl[off0+9:off0+11], 14)
			// Cell 1 at off1 (inside cell 0 payload).
			binary.LittleEndian.PutUint64(pl[off1:off1+8], 2)
			pl[off1+8] = cellFlagInline
			binary.LittleEndian.PutUint16(pl[off1+9:off1+11], 3)
			copy(pl[off1+11:off1+14], "bbb")
			w.Release()
			tbl = tbl2
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			v, err := rtx.ReadPage(ctx, tbl.Root)
			if err != nil {
				t.Fatalf("ReadPage overlapping leaf: %v", err)
			}
			defer v.Release()
			hdr, err := readSlottedHeader(
				v.Kind(),
				v.Flags(),
				v.TypeHeader(),
				len(v.Payload()),
				tbl.Root,
				rtx.TotalPages(),
			)
			if err != nil {
				t.Fatalf("readSlottedHeader overlapping leaf: %v", err)
			}
			if _, err := validateLeafFull(v.Payload(), hdr); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("overlapping leaf validateLeafFull err = %v, want ErrCorruptTree", err)
			}
			return nil
		})
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			if _, err := tbl.Delete(ctx, rw, 1); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("overlapping leaf Delete err = %v, want ErrCorruptTree", err)
			}
			return nil
		})

		// 3. Valid disjoint leaf cells with mismatched fragFree byte sum.
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl3, _ := CreateTable(ctx, rw)
			_ = tbl3.Insert(ctx, rw, 1, []byte("alpha"))
			w, _ := rw.WritePage(ctx, tbl3.Root)
			binary.LittleEndian.PutUint16(w.TypeHeader()[4:6], 1)
			w.Release()
			tbl = tbl3
			return nil
		})
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			if _, err := tbl.Delete(ctx, rw, 1); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("leaf fragFree mismatch Delete err = %v, want ErrCorruptTree", err)
			}
			return nil
		})
	})

	t.Run("duplicate_interior_child_and_overlapping_interior_cells", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var rootID, c1, c2, c3 page.ID
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			w1, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c1 = w1.ID()
			w1.Release()
			w2, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c2 = w2.ID()
			w2.Release()
			w3, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			c3 = w3.ID()
			w3.Release()

			wr, _ := rw.AllocPage(ctx, page.KindTableInterior)
			rootID = wr.ID()
			pl := wr.Payload()
			th := wr.TypeHeader()
			binary.LittleEndian.PutUint16(th[0:2], 2)
			off1 := uint16(len(pl) - 12)
			off2 := uint16(len(pl) - 24)
			binary.LittleEndian.PutUint16(th[2:4], off2)
			// Duplicate child ID: cell[0].LeftChild == c1, cell[1].LeftChild == c1, RightChild == c2!
			binary.LittleEndian.PutUint32(th[8:12], uint32(c2))
			binary.LittleEndian.PutUint16(pl[0:2], off1)
			binary.LittleEndian.PutUint16(pl[2:4], off2)
			binary.LittleEndian.PutUint32(pl[off1:off1+4], uint32(c1))
			binary.LittleEndian.PutUint64(pl[off1+4:off1+12], 10)
			binary.LittleEndian.PutUint32(pl[off2:off2+4], uint32(c1))
			binary.LittleEndian.PutUint64(pl[off2+4:off2+12], 20)
			wr.Release()
			return nil
		})
		tbl := Table{Root: rootID}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := tbl.GetInto(ctx, rtx, 5, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("duplicate interior child err = %v, want ErrCorruptTree", err)
			}
			return nil
		})

		// Overlapping interior cells with distinct valid children (c1, c2, c3) and strictly ascending keys.
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			wr, _ := rw.WritePage(ctx, rootID)
			pl := wr.Payload()
			th := wr.TypeHeader()
			off0 := uint16(len(pl) - 20)
			off1 := uint16(len(pl) - 12)
			key0 := uint64(c2) << 32
			key1 := key0 + 10
			binary.LittleEndian.PutUint16(th[0:2], 2)
			binary.LittleEndian.PutUint16(th[2:4], off0)
			binary.LittleEndian.PutUint16(th[4:6], 0)
			binary.LittleEndian.PutUint32(th[8:12], uint32(c3))
			binary.LittleEndian.PutUint16(pl[0:2], off0)
			binary.LittleEndian.PutUint16(pl[2:4], off1)
			binary.LittleEndian.PutUint32(pl[off0:off0+4], uint32(c1))
			binary.LittleEndian.PutUint64(pl[off0+4:off0+12], key0)
			// cell 1 overwrites upper 4 bytes of cell 0's key with uint32(c2), preserving key0!
			binary.LittleEndian.PutUint32(pl[off1:off1+4], uint32(c2))
			binary.LittleEndian.PutUint64(pl[off1+4:off1+12], key1)
			wr.Release()
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			v, err := rtx.ReadPage(ctx, rootID)
			if err != nil {
				t.Fatalf("ReadPage overlapping interior: %v", err)
			}
			defer v.Release()
			hdr, err := readSlottedHeader(
				v.Kind(),
				v.Flags(),
				v.TypeHeader(),
				len(v.Payload()),
				rootID,
				rtx.TotalPages(),
			)
			if err != nil {
				t.Fatalf("readSlottedHeader overlapping interior: %v", err)
			}
			if err := validateInteriorFull(v.Payload(), hdr, rootID, rootID, rtx.TotalPages()); !errors.Is(
				err,
				ErrCorruptTree,
			) {
				t.Fatalf("overlapping interior validateInteriorFull err = %v, want ErrCorruptTree", err)
			}
			if _, _, err := tbl.GetInto(ctx, rtx, 5, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("overlapping interior cell err = %v, want ErrCorruptTree", err)
			}
			return nil
		})

		// Valid disjoint interior cells with mismatched fragFree byte sum.
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			wr, _ := rw.WritePage(ctx, rootID)
			pl := wr.Payload()
			th := wr.TypeHeader()
			off0 := uint16(len(pl) - 24)
			off1 := uint16(len(pl) - 12)
			binary.LittleEndian.PutUint16(th[0:2], 2)
			binary.LittleEndian.PutUint16(th[2:4], off0)
			binary.LittleEndian.PutUint16(th[4:6], 1) // mismatched fragFree!
			binary.LittleEndian.PutUint32(th[8:12], uint32(c3))
			binary.LittleEndian.PutUint16(pl[0:2], off0)
			binary.LittleEndian.PutUint16(pl[2:4], off1)
			binary.LittleEndian.PutUint32(pl[off0:off0+4], uint32(c1))
			binary.LittleEndian.PutUint64(pl[off0+4:off0+12], 10)
			binary.LittleEndian.PutUint32(pl[off1:off1+4], uint32(c2))
			binary.LittleEndian.PutUint64(pl[off1+4:off1+12], 20)
			wr.Release()
			return nil
		})
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			v, err := rtx.ReadPage(ctx, rootID)
			if err != nil {
				t.Fatalf("ReadPage fragFree interior: %v", err)
			}
			defer v.Release()
			hdr, err := readSlottedHeader(
				v.Kind(),
				v.Flags(),
				v.TypeHeader(),
				len(v.Payload()),
				rootID,
				rtx.TotalPages(),
			)
			if err != nil {
				t.Fatalf("readSlottedHeader fragFree interior: %v", err)
			}
			if err := validateInteriorFull(v.Payload(), hdr, rootID, rootID, rtx.TotalPages()); !errors.Is(
				err,
				ErrCorruptTree,
			) {
				t.Fatalf("interior fragFree mismatch err = %v, want ErrCorruptTree", err)
			}
			return nil
		})
	})

	t.Run("cursor_nil_reader_and_max_value_bytes_checks", func(t *testing.T) {
		cur := &TableCursor{}
		if _, err := cur.First(ctx); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("nil-reader First = %v, want ErrInvalidArgument", err)
		}
		if _, err := cur.Seek(ctx, 1); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("nil-reader Seek = %v, want ErrInvalidArgument", err)
		}

		p := openMemPager(t, false, 0)
		var tbl Table
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl, _ = CreateTable(ctx, rw)
			return tbl.Insert(ctx, rw, 1, makeRowPayload(1, 3000))
		})
		badLimit := Table{Root: tbl.Root, MaxValueBytes: record.MaxAllowedValueBytes + 1}
		_ = p.View(ctx, func(rtx *pager.ReadTx) error {
			if _, _, err := badLimit.GetInto(ctx, rtx, 1, nil); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("bad MaxValueBytes GetInto = %v", err)
			}
			if _, err := badLimit.OpenCursor(ctx, rtx); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("bad MaxValueBytes OpenCursor = %v", err)
			}
			smallLimit := Table{Root: tbl.Root, MaxValueBytes: 500}
			if _, _, err := smallLimit.GetInto(ctx, rtx, 1, nil); !errors.Is(err, record.ErrValueTooLarge) {
				t.Fatalf("small MaxValueBytes GetInto = %v, want record.ErrValueTooLarge", err)
			}
			c, err := smallLimit.OpenCursor(ctx, rtx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			if ok, err := c.First(ctx); err != nil || !ok {
				t.Fatalf("First = (%v, %v)", ok, err)
			}
			if _, err := c.Value(ctx); !errors.Is(err, record.ErrValueTooLarge) {
				t.Fatalf("small MaxValueBytes Cursor.Value = %v, want record.ErrValueTooLarge", err)
			}
			return nil
		})
	})

	t.Run("interior_non_root_split_and_borrow", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		oracle := make(map[int64][]byte)
		// Insert 3,800 ascending 1900-B rows (~950 leaves):
		// - splits root at ~2,332 rows into I1 (291 keys) and I2 (291 keys)
		// - grows I2 past 582 keys -> triggers splitInteriorNode(isRoot=false)
		// Wait: after I2 splits into I2a (291) + I2b (291), I1 has 291 and I2a has 291;
		// inserting 300 more rows in I2a (keys 2333..3532? Even simpler: insert 1..2500, then insert into middle!).
		// Actually, inserting 3,600 rows makes I1=291, I2=317+ -> Wait: 900 leaves - 291 = 609 > 582, so I2 splits into I2a(291) and I2b(318).
		// If we instead insert 3,550 rows: I1=291, I2=583 -> I2 splits (isRoot=false!), and if we delete 260 rows from 1..260 while inserting 300 rows at 2350..2650?
		// Better: delete 260 rows from 1..260 -> I1 drops below 40% while I2 has >60% BEFORE I2 splits (at 3,500 rows, I1=291, I2=580 -> 231+1+580 > 582 -> interior borrow!),
		// AND then insert 1,200 more rows at the top (3501..4700) to push I2 past 582 -> splitInteriorNode(isRoot=false)!
		const phase1 = 3500
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for i := int64(1); i <= phase1; i++ {
				row := makeRowPayload(i, MaxInlineCellSize)
				if err := tbl.Insert(ctx, rw, i, row); err != nil {
					return err
				}
				oracle[i] = row
			}
			return nil
		}); err != nil {
			t.Fatalf("insert %d: %v", phase1, err)
		}

		// Delete 260 rows from the left half -> I1 drops below 40% while I2 has ~580 keys (>60%) -> interior borrow!
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			for i := int64(1); i <= 260; i++ {
				ok, err := tbl.Delete(ctx, rw, i)
				if err != nil || !ok {
					t.Fatalf("Delete(%d) = (%v, %v)", i, ok, err)
				}
				delete(oracle, i)
			}
			return nil
		}); err != nil {
			t.Fatalf("delete 1..260: %v", err)
		}

		// Insert 800 more rows at the high end -> pushes I2 past 582 keys -> non-root splitInteriorNode(isRoot=false)!
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			for i := int64(phase1 + 1); i <= phase1+800; i++ {
				row := makeRowPayload(i, MaxInlineCellSize)
				if err := tbl.Insert(ctx, rw, i, row); err != nil {
					return err
				}
				oracle[i] = row
			}
			return nil
		}); err != nil {
			t.Fatalf("insert non-root interior split: %v", err)
		}

		// Verify cursor scan & freelist
		err := p.View(ctx, func(rtx *pager.ReadTx) error {
			cur, err := tbl.OpenCursor(ctx, rtx)
			if err != nil {
				return err
			}
			defer func() { _ = cur.Close() }()
			ok, err := cur.First(ctx)
			count := 0
			for err == nil && ok {
				count++
				ok, err = cur.Next(ctx)
			}
			if err != nil {
				return err
			}
			if count != len(oracle) {
				t.Fatalf("cursor count = %d, want %d", count, len(oracle))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify cursor: %v", err)
		}
		verifyFreeList(t, p)
	})

	t.Run("corrupt_flags_len_reserved2_prevleaf_cycle_and_drop_rollback", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl, _ = CreateTable(ctx, rw)
			for k := int64(1); k <= 12; k++ {
				_ = tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800))
			}
			return nil
		})

		// Corrupt CellFlags > 1 on leaf cell 0 of rightmost leaf, test Get, then restore.
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			v, _ := rw.ReadPage(ctx, tbl.Root)
			pl := v.Payload()
			off0 := int(binary.LittleEndian.Uint16(pl[0:2]))
			leftLeaf := page.ID(binary.LittleEndian.Uint32(pl[off0 : off0+4]))
			rightLeaf := page.ID(binary.LittleEndian.Uint32(v.TypeHeader()[8:12]))
			v.Release()

			// 1. Corrupt CellFlags > 1 on leftLeaf cell 0
			wl, _ := rw.WritePage(ctx, leftLeaf)
			cOff := int(binary.LittleEndian.Uint16(wl.Payload()[0:2]))
			origFlag := wl.Payload()[cOff+8]
			wl.Payload()[cOff+8] = 9
			wl.Release()
			if _, _, err := tbl.GetInto(ctx, rw, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("bad CellFlags GetInto = %v", err)
			}
			// 2. Corrupt overflow PayloadLen != 20
			wl, _ = rw.WritePage(ctx, leftLeaf)
			wl.Payload()[cOff+8] = 1
			origLen := binary.LittleEndian.Uint16(wl.Payload()[cOff+9 : cOff+11])
			binary.LittleEndian.PutUint16(wl.Payload()[cOff+9:cOff+11], 12)
			wl.Release()
			if _, _, err := tbl.GetInto(ctx, rw, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("bad overflow len GetInto = %v", err)
			}
			wl, _ = rw.WritePage(ctx, leftLeaf)
			wl.Payload()[cOff+8] = origFlag
			binary.LittleEndian.PutUint16(wl.Payload()[cOff+9:cOff+11], origLen)
			wl.Release()

			// 3. Corrupt Reserved2 != 0 on interior root
			wr, _ := rw.WritePage(ctx, tbl.Root)
			binary.LittleEndian.PutUint32(wr.TypeHeader()[12:16], 1)
			wr.Release()
			if _, _, err := tbl.GetInto(ctx, rw, 1, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("Reserved2 != 0 GetInto = %v", err)
			}
			wr, _ = rw.WritePage(ctx, tbl.Root)
			binary.LittleEndian.PutUint32(wr.TypeHeader()[12:16], 0)
			wr.Release()

			// 4. Corrupt PrevLeaf on rightLeaf (pointing to leftLeaf while leftLeaf.NextLeaf != rightLeaf)
			// -> Cursor.Prev() across boundary returns ErrCorruptTree
			wrl, _ := rw.WritePage(ctx, rightLeaf)
			origPrev := binary.LittleEndian.Uint32(wrl.TypeHeader()[8:12])
			binary.LittleEndian.PutUint32(wrl.TypeHeader()[8:12], uint32(leftLeaf))
			wrl.Release()
			cur, _ := tbl.OpenCursor(ctx, rw)
			if ok, err := cur.Last(ctx); err != nil || !ok {
				t.Fatalf("Last = (%v, %v)", ok, err)
			}
			for {
				ok, err := cur.Prev(ctx)
				if errors.Is(err, ErrCorruptTree) {
					break
				}
				if err != nil || !ok {
					t.Fatalf("expected ErrCorruptTree on Prev across corrupt boundary, got (%v, %v)", ok, err)
				}
			}
			_ = cur.Close()
			assertPinnedZero(t, rw)
			wrl, _ = rw.WritePage(ctx, rightLeaf)
			binary.LittleEndian.PutUint32(wrl.TypeHeader()[8:12], origPrev)
			wrl.Release()

			// 4b. Fill leftLeaf to capacity, then corrupt middle leaf's PrevLeaf -> splitLeafNode rejects corrupt wNext without mutating leftLeaf!
			for k := int64(-10); k >= -13; k-- {
				if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800)); err != nil {
					t.Fatalf("fill leftLeaf (%d): %v", k, err)
				}
			}
			// Re-read leftLeaf's NextLeaf to be sure we target its actual next sibling.
			vl, _ := rw.ReadPage(ctx, leftLeaf)
			midLeaf := page.ID(binary.LittleEndian.Uint32(vl.TypeHeader()[12:16]))
			vl.Release()
			wmid, _ := rw.WritePage(ctx, midLeaf)
			origMidPrev := binary.LittleEndian.Uint32(wmid.TypeHeader()[8:12])
			binary.LittleEndian.PutUint32(wmid.TypeHeader()[8:12], uint32(rightLeaf))
			wmid.Release()
			// Insert keys into leftLeaf until split triggers (at most 4 keys).
			var splitErr error
			for k := int64(-999); k <= -995; k++ {
				if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800)); err != nil {
					splitErr = err
					break
				}
			}
			if !errors.Is(splitErr, ErrCorruptTree) {
				t.Fatalf("splitLeafNode with corrupt oldNext = %v, want ErrCorruptTree", splitErr)
			}
			wmid, _ = rw.WritePage(ctx, midLeaf)
			binary.LittleEndian.PutUint32(wmid.TypeHeader()[8:12], origMidPrev)
			wmid.Release()

			// 5. Corrupt interior Root by making cell[0].LeftChild == RightChild, then Drop -> must fail and roll back.
			wr, _ = rw.WritePage(ctx, tbl.Root)
			rOff := int(binary.LittleEndian.Uint16(wr.Payload()[0:2]))
			binary.LittleEndian.PutUint32(wr.Payload()[rOff:rOff+4], uint32(rightLeaf))
			wr.Release()
			if err := tbl.Drop(ctx, rw); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("cyclic Drop = %v, want ErrCorruptTree", err)
			}
			assertPinnedZero(t, rw)
			return nil
		})
		verifyFreeList(t, p)
	})
}

func TestCorruptHeaderAndCursorBoundaryErrors(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)
	var tbl Table
	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		tbl, _ = CreateTable(ctx, rw)
		for k := int64(10); k <= 90; k += 10 {
			_ = tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800))
		}
		return nil
	})

	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		v, _ := rw.ReadPage(ctx, tbl.Root)
		off0 := int(binary.LittleEndian.Uint16(v.Payload()[0:2]))
		leftLeaf := page.ID(binary.LittleEndian.Uint32(v.Payload()[off0 : off0+4]))
		rightLeaf := page.ID(binary.LittleEndian.Uint32(v.TypeHeader()[8:12]))
		v.Release()

		// 1. Corrupt NextLeaf on leftLeaf -> Next() and Seek(gap) across boundary return ErrCorruptTree without pin leaks
		wl, _ := rw.WritePage(ctx, leftLeaf)
		origNext := binary.LittleEndian.Uint32(wl.TypeHeader()[12:16])
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], uint32(rightLeaf))
		wl.Release()

		cur, _ := tbl.OpenCursor(ctx, rw)
		if ok, err := cur.First(ctx); err != nil || !ok {
			t.Fatalf("First: %v %v", ok, err)
		}
		for {
			ok, err := cur.Next(ctx)
			if errors.Is(err, ErrCorruptTree) {
				break
			}
			if err != nil || !ok {
				t.Fatalf("expected ErrCorruptTree on Next across bad NextLeaf, got (%v, %v)", ok, err)
			}
		}
		// Seek past last key of leftLeaf (gap before separator) -> crosses NextLeaf -> ErrCorruptTree
		vl, _ := rw.ReadPage(ctx, leftLeaf)
		lHdr, _ := readSlottedHeader(
			vl.Kind(),
			vl.Flags(),
			vl.TypeHeader(),
			len(vl.Payload()),
			leftLeaf,
			rw.TotalPages(),
		)
		lastLeftKey, _, _, _, _ := readLeafCellAt(vl.Payload(), lHdr, int(lHdr.cellCount)-1)
		vl.Release()
		if _, err := cur.Seek(ctx, lastLeftKey+1); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Seek crossing bad NextLeaf = %v, want ErrCorruptTree", err)
		}
		_ = cur.Close()
		assertPinnedZero(t, rw)

		wl, _ = rw.WritePage(ctx, leftLeaf)
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], origNext)
		wl.Release()

		// 2. Corrupt header Flags != 0, Reserved != 0, FragFree > payloadLen-contentStart on leftLeaf
		wl, _ = rw.WritePage(ctx, leftLeaf)
		wl.SetFlags(1)
		wl.Release()
		if _, _, err := tbl.GetInto(ctx, rw, 10, nil); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Flags != 0 GetInto = %v", err)
		}
		wl, _ = rw.WritePage(ctx, leftLeaf)
		wl.SetFlags(0)
		binary.LittleEndian.PutUint16(wl.TypeHeader()[6:8], 1)
		wl.Release()
		if _, _, err := tbl.GetInto(ctx, rw, 10, nil); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Reserved != 0 GetInto = %v", err)
		}
		wl, _ = rw.WritePage(ctx, leftLeaf)
		binary.LittleEndian.PutUint16(wl.TypeHeader()[6:8], 0)
		binary.LittleEndian.PutUint16(wl.TypeHeader()[4:6], 9000)
		wl.Release()
		if _, _, err := tbl.GetInto(ctx, rw, 10, nil); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("FragFree OOB GetInto = %v", err)
		}
		return nil
	})
}

type mockErrorReader struct {
	usableSize int
	totalPages uint32
	readErr    error
}

func (m *mockErrorReader) ReadPage(_ context.Context, _ page.ID) (pager.PageView, error) {
	return pager.PageView{}, m.readErr
}
func (m *mockErrorReader) UsableSize() int                 { return m.usableSize }
func (m *mockErrorReader) TotalPages() uint32              { return m.totalPages }
func (m *mockErrorReader) Superblock() page.SuperblockMeta { return page.SuperblockMeta{} }

func TestWrapPageErrAndUsableSizeValidation(t *testing.T) {
	ctx := t.Context()
	// Invalid usable size
	badUsable := &mockErrorReader{usableSize: 1024, totalPages: 4}
	if _, _, err := (Table{Root: 1}).GetInto(ctx, badUsable, 1, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad UsableSize GetInto = %v, want ErrInvalidArgument", err)
	}

	// Underlying page.ErrCorruptPage / pager.ErrInvalidPageID wrapped as ErrCorruptTree
	for _, baseErr := range []error{page.ErrCorruptPage, page.ErrInvalidPageKind, pager.ErrInvalidPageID} {
		mr := &mockErrorReader{usableSize: page.PageSize, totalPages: 4, readErr: baseErr}
		if _, _, err := (Table{Root: 1}).GetInto(
			ctx,
			mr,
			1,
			nil,
		); !errors.Is(err, ErrCorruptTree) ||
			!errors.Is(err, baseErr) {
			t.Fatalf("wrapped GetInto(%v) = %v", baseErr, err)
		}
		cur, err := (Table{Root: 1}).OpenCursor(ctx, mr)
		if err != nil {
			t.Fatalf("OpenCursor: %v", err)
		}
		if _, err := cur.First(ctx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("wrapped First(%v) = %v", baseErr, err)
		}
		if _, err := cur.Seek(ctx, 1); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("wrapped Seek(%v) = %v", baseErr, err)
		}
		_ = cur.Close()
	}

	// Non-corrupt error passes through unwrapped
	ioErr := errors.New("disk io")
	mrIO := &mockErrorReader{usableSize: page.PageSize, totalPages: 4, readErr: ioErr}
	if _, _, err := (Table{Root: 1}).GetInto(
		ctx,
		mrIO,
		1,
		nil,
	); !errors.Is(err, ioErr) ||
		errors.Is(err, ErrCorruptTree) {
		t.Fatalf("passthrough GetInto = %v", err)
	}

	// Invalid Root on Put/Delete/Drop/OpenCursor
	p := openMemPager(t, false, 0)
	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		badTbl := Table{Root: 0}
		if err := badTbl.Put(ctx, rw, 1, []byte("x")); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Root=0 Put = %v", err)
		}
		if _, err := badTbl.Delete(ctx, rw, 1); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Root=0 Delete = %v", err)
		}
		if err := badTbl.Drop(ctx, rw); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Root=0 Drop = %v", err)
		}
		if _, err := badTbl.OpenCursor(ctx, rw); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Root=0 OpenCursor = %v", err)
		}
		return nil
	})
}

func TestTableSplitRebalanceInvariantsAndDeleteRollback(t *testing.T) {
	ctx := t.Context()

	t.Run("root_leaf_split_rejects_nonzero_sibling_ptrs", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 4; k++ {
				if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1800)); err != nil {
					return err
				}
			}
			// Allocate a decoy page so the bogus sibling ID is in-range.
			decoy, err := rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return err
			}
			decoyID := decoy.ID()
			decoy.Release()

			wr, err := rw.WritePage(ctx, tbl.Root)
			if err != nil {
				return err
			}
			binary.LittleEndian.PutUint32(wr.TypeHeader()[8:12], uint32(decoyID))
			wr.Release()

			if err := tbl.Insert(ctx, rw, 5, makeRowPayload(5, 1800)); !errors.Is(err, ErrCorruptTree) {
				return fmt.Errorf("root split with non-zero PrevLeaf = %w, want ErrCorruptTree", err)
			}
			assertPinnedZero(t, rw)
			return nil
		}); err != nil {
			t.Fatalf("root sibling test: %v", err)
		}
	})

	t.Run("descend_rejects_empty_non_root_leaf", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wL, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			lID := wL.ID()
			wR, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			rID := wR.ID()
			_ = initLeafPage(wL, 0, rID)
			_ = initLeafPage(wR, lID, 0)
			wL.Release()
			wR.Release()
			wr, _ := rw.AllocPage(ctx, page.KindTableInterior)
			tbl = Table{Root: wr.ID()}
			_ = initInteriorPage(wr, rID)
			pl := wr.Payload()
			off := uint16(len(pl) - interiorCellSize)
			binary.LittleEndian.PutUint16(wr.TypeHeader()[0:2], 1)
			binary.LittleEndian.PutUint16(wr.TypeHeader()[2:4], off)
			binary.LittleEndian.PutUint16(pl[0:2], off)
			binary.LittleEndian.PutUint32(pl[off:off+4], uint32(lID))
			binary.LittleEndian.PutUint64(pl[off+4:off+12], 10)
			wr.Release()
			if _, _, err := tbl.GetInto(ctx, rw, 5, nil); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("GetInto empty non-root leaf = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("empty non-root leaf test: %v", err)
		}
	})

	t.Run("rebalance_rejects_bad_parent_sep_and_3leaf_cycle", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			tbl, err := CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 12; k++ {
				if err := tbl.Insert(ctx, rw, k, makeRowPayload(k, 1600)); err != nil {
					return err
				}
			}
			// Read root interior to get child leaf IDs.
			rv, _ := rw.ReadPage(ctx, tbl.Root)
			rh, _ := readSlottedHeader(
				rv.Kind(),
				rv.Flags(),
				rv.TypeHeader(),
				len(rv.Payload()),
				tbl.Root,
				rw.TotalPages(),
			)
			if rh.cellCount < 2 {
				rv.Release()
				t.Fatalf("expected >= 3 leaves, got cellCount=%d", rh.cellCount)
			}
			l0, origSep0, _ := readInteriorCellAt(rv.Payload(), rh, 0, tbl.Root, tbl.Root, rw.TotalPages())
			l1, _, _ := readInteriorCellAt(rv.Payload(), rh, 1, tbl.Root, tbl.Root, rw.TotalPages())
			l2 := rh.auxID1
			rv.Release()

			// Corrupt parent separator 0 to be <= lastLeftKey (use 0).
			wp, _ := rw.WritePage(ctx, tbl.Root)
			updateInteriorSeparatorKey(wp.Payload(), 0, 0)
			wL, _ := rw.WritePage(ctx, l0)
			wR, _ := rw.WritePage(ctx, l1)
			_, _, err = rebalanceLeaves(
				ctx,
				rw,
				len(wp.Payload()),
				tbl.Root,
				wp,
				rh,
				0,
				wL,
				wR,
				false,
			)
			wL.Release()
			wR.Release()
			updateInteriorSeparatorKey(wp.Payload(), 0, origSep0)
			wp.Release()
			if !errors.Is(err, ErrCorruptTree) {
				return fmt.Errorf("rebalanceLeaves bad parent sep = %w, want ErrCorruptTree", err)
			}

			// Build small leaves (lUsed+rUsed == 0 <= mergeLimit) to exercise merge-branch guards unconditionally.
			wLeafA, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			wLeafB, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			wLeafC, _ := rw.AllocPage(ctx, page.KindTableLeaf)
			wPar, _ := rw.AllocPage(ctx, page.KindTableInterior)
			aID, bID, cID, pID := wLeafA.ID(), wLeafB.ID(), wLeafC.ID(), wPar.ID()
			_ = initInteriorPage(wPar, bID)
			pPl := wPar.Payload()
			pOff := uint16(len(pPl) - interiorCellSize)
			binary.LittleEndian.PutUint16(wPar.TypeHeader()[0:2], 1)
			binary.LittleEndian.PutUint16(wPar.TypeHeader()[2:4], pOff)
			binary.LittleEndian.PutUint16(pPl[0:2], pOff)
			binary.LittleEndian.PutUint32(pPl[pOff:pOff+4], uint32(aID))
			binary.LittleEndian.PutUint64(pPl[pOff+4:pOff+12], 10)
			pHdr2, _ := readSlottedHeader(
				wPar.Kind(),
				wPar.Flags(),
				wPar.TypeHeader(),
				len(pPl),
				pID,
				rw.TotalPages(),
			)

			// 1. rHdr.auxID2 == rootID / parentID.
			_ = initLeafPage(wLeafA, 0, bID)
			_ = initLeafPage(wLeafB, aID, pID)
			_, _, err = rebalanceLeaves(ctx, rw, len(pPl), pID, wPar, pHdr2, 0, wLeafA, wLeafB, false)
			if !errors.Is(err, ErrCorruptTree) {
				wLeafA.Release()
				wLeafB.Release()
				wLeafC.Release()
				wPar.Release()
				return fmt.Errorf("rebalanceLeaves root auxID2 = %w, want ErrCorruptTree", err)
			}

			// 2. rHdr.auxID2 == lHdr.auxID1 (early 3-leaf cycle check).
			_ = initLeafPage(wLeafA, cID, bID)
			_ = initLeafPage(wLeafB, aID, cID)
			_, _, err = rebalanceLeaves(ctx, rw, len(pPl), pID, wPar, pHdr2, 0, wLeafA, wLeafB, false)
			if !errors.Is(err, ErrCorruptTree) {
				wLeafA.Release()
				wLeafB.Release()
				wLeafC.Release()
				wPar.Release()
				return fmt.Errorf("rebalanceLeaves rHdr.auxID2==lHdr.auxID1 = %w, want ErrCorruptTree", err)
			}

			// 3. nh.auxID2 == leftID (post-WritePage 3-leaf cycle check).
			_ = initLeafPage(wLeafA, 0, bID)
			_ = initLeafPage(wLeafB, aID, cID)
			_ = initLeafPage(wLeafC, bID, aID)
			wLeafC.Release()
			_, _, err = rebalanceLeaves(ctx, rw, len(pPl), pID, wPar, pHdr2, 0, wLeafA, wLeafB, false)
			wLeafA.Release()
			wLeafB.Release()
			wPar.Release()
			if !errors.Is(err, ErrCorruptTree) {
				return fmt.Errorf("rebalanceLeaves nh.auxID2==leftID = %w, want ErrCorruptTree", err)
			}
			_ = l2
			assertPinnedZero(t, rw)
			return nil
		}); err != nil {
			t.Fatalf("rebalance guards test: %v", err)
		}
	})

	t.Run("mid_rebalance_write_failure_rolls_back", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		oracle := make(map[int64][]byte)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			for k := int64(1); k <= 20; k++ {
				row := makeRowPayload(k, 1400)
				if err := tbl.Insert(ctx, rw, k, row); err != nil {
					return err
				}
				oracle[k] = row
			}
			return nil
		}); err != nil {
			t.Fatalf("seed table: %v", err)
		}

		// Delete keys until a rebalance occurs, injecting WritePage failure on the parent page.
		var targetKey int64
		injected := false
		for k := int64(1); k <= 20 && !injected; k++ {
			injectErr := errors.New("mid-rebalance write fail")
			_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
				fw := &failNthWritePageRW{
					PageReadWriter: rw,
					targetID:       tbl.Root,
					failAt:         1,
					err:            injectErr,
				}
				_, err := tbl.Delete(ctx, fw, k)
				if errors.Is(err, injectErr) {
					injected = true
					targetKey = k
					assertPinnedZero(t, rw)
					return nil
				}
				if err != nil {
					t.Fatalf("unexpected Delete(%d) error: %v", k, err)
				}
				delete(oracle, k)
				return nil
			})
		}
		if !injected {
			t.Fatalf("did not trigger mid-rebalance root WritePage failure")
		}
		if _, ok := oracle[targetKey]; !ok {
			t.Fatalf("targetKey %d missing from oracle", targetKey)
		}
		verifyTableMatchesOracle(t, p, tbl, oracle)
		verifyFreeList(t, p)
	})

	t.Run("table_cursor_value_into_reuses_scratch", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		var tbl Table
		want := []byte("hello-value-into-scratch-buffer")
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var err error
			tbl, err = CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			return tbl.Insert(ctx, rw, 1, want)
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := p.View(ctx, func(rtx *pager.ReadTx) error {
			cur, err := tbl.OpenCursor(ctx, rtx)
			if err != nil {
				return err
			}
			defer func() { _ = cur.Close() }()
			ok, err := cur.First(ctx)
			if err != nil || !ok {
				t.Fatalf("First = (%v, %v)", ok, err)
			}
			buf := make([]byte, 0, 128)
			got, err := cur.ValueInto(ctx, buf)
			if err != nil {
				t.Fatalf("ValueInto: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("ValueInto = %q, want %q", got, want)
			}
			if cap(got) != cap(buf) || &got[0] != &buf[:1][0] {
				t.Fatalf("ValueInto did not reuse caller scratch buffer")
			}
			return nil
		}); err != nil {
			t.Fatalf("View: %v", err)
		}
	})
}
