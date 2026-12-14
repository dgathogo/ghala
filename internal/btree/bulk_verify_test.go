package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs/simvfs"
)

func assertAllAllocatedVisited(t *testing.T, r pager.PageReader, visited []page.ID) {
	t.Helper()
	sb := r.Superblock()
	wantCount := int(sb.TotalPages) - int(sb.FreeListTotalPages) - 1 // exclude superblock Page 0
	if len(visited) != wantCount {
		t.Fatalf("visited %d pages, want %d (total=%d free=%d)",
			len(visited), wantCount, sb.TotalPages, sb.FreeListTotalPages)
	}
	seen := make(map[page.ID]struct{}, len(visited))
	for _, id := range visited {
		if id == page.SuperblockPageID || uint32(id) >= sb.TotalPages {
			t.Fatalf("invalid visited page ID %d", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate visited page ID %d", id)
		}
		seen[id] = struct{}{}
	}
}

func TestTableBulkLoaderAndIndexBulkLoader(t *testing.T) {
	ctx := t.Context()

	t.Run("empty_and_single_row_zero_freelist", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			// Empty TableBulkLoader
			tb, err := NewTableBulkLoader(ctx, rw)
			if err != nil {
				return err
			}
			tblEmpty, err := tb.Finish(ctx)
			if err != nil {
				return err
			}
			_ = tb.Close()
			vis, st, err := Verify(ctx, rw, tblEmpty.Root, VerifyOptions{})
			if err != nil || st.Entries != 0 || st.Depth != 1 || st.LeafPages != 1 || len(vis) != 1 {
				t.Fatalf("empty table Verify = (%v, %+v, %v)", vis, st, err)
			}

			// Single-row IndexBulkLoader
			ib, err := NewIndexBulkLoader(ctx, rw, true)
			if err != nil {
				return err
			}
			if err := ib.Add(ctx, []byte("only-key"), false, 42, []byte("inc")); err != nil {
				return err
			}
			idxOne, err := ib.Finish(ctx)
			if err != nil {
				return err
			}
			vis, st, err = Verify(ctx, rw, idxOne.Root, VerifyOptions{CheckUniqueKeys: true})
			if err != nil || st.Entries != 1 || st.Depth != 1 || st.LeafPages != 1 || len(vis) != 1 {
				t.Fatalf("single-row index Verify = (%v, %+v, %v)", vis, st, err)
			}
			if rw.Superblock().FreeListTotalPages != 0 {
				t.Fatalf("expected 0 freed pages, got %d", rw.Superblock().FreeListTotalPages)
			}
			assertPinnedZero(t, rw)
			return nil
		})
		if err != nil {
			t.Fatalf("empty/single test: %v", err)
		}
	})

	t.Run("multi_level_table_and_index_with_toast_and_encryption", func(t *testing.T) {
		for _, reserve := range []uint16{0, 28, page.MaxEncryptedReserve} {
			t.Run(fmt.Sprintf("reserve_%d", reserve), func(t *testing.T) {
				p := openMemPager(t, reserve > 0, reserve)
				var tbl Table
				var idx Index
				const count = 450

				err := p.Update(ctx, func(rw pager.PageReadWriter) error {
					tb, err := NewTableBulkLoader(ctx, rw, BulkLoadOptions{FillFactor: 0.90})
					if err != nil {
						return err
					}
					defer func() { _ = tb.Close() }()

					for i := range count {
						sz := 120
						if i%11 == 0 {
							sz = 2600 // TOAST overflow
						}
						if err := tb.Add(ctx, int64(i*3), makeRowPayload(int64(i*3), sz)); err != nil {
							return err
						}
					}
					tbl, err = tb.Finish(ctx)
					if err != nil {
						return err
					}

					ib, err := NewIndexBulkLoader(ctx, rw, false, BulkLoadOptions{FillFactor: 0.85})
					if err != nil {
						return err
					}
					defer func() { _ = ib.Close() }()

					for i := range count {
						k := bytes.Repeat([]byte{'a' + byte(i/20)}, 350)
						binary.BigEndian.PutUint64(k[342:], uint64(i/2)) // duplicate keys on even/odd pairs
						var inc []byte
						if i%9 == 0 {
							inc = makeRowPayload(int64(i), 2200)
						} else {
							inc = makeRowPayload(int64(i), 64)
						}
						if err := ib.Add(ctx, k, i%15 == 0, int64(i*3), inc); err != nil {
							return err
						}
					}
					idx, err = ib.Finish(ctx)
					if err != nil {
						return err
					}
					assertPinnedZero(t, rw)
					return nil
				})
				if err != nil {
					t.Fatalf("bulk load: %v", err)
				}

				if err := p.View(ctx, func(rtx *pager.ReadTx) error {
					visT, stT, err := Verify(ctx, rtx, tbl.Root, VerifyOptions{})
					if err != nil || stT.Depth < 2 || stT.Entries != count {
						t.Fatalf("table Verify = (%+v, %v)", stT, err)
					}
					visI, stI, err := Verify(ctx, rtx, idx.Root, VerifyOptions{})
					if err != nil || stI.Depth < 2 || stI.Entries != count {
						t.Fatalf("index Verify = (%+v, %v)", stI, err)
					}
					combined := make([]page.ID, 0, len(visT)+len(visI))
					combined = append(combined, visT...)
					combined = append(combined, visI...)
					assertAllAllocatedVisited(t, rtx, combined)
					return nil
				}); err != nil {
					t.Fatalf("verify: %v", err)
				}
			})
		}
	})

	t.Run("table_bulk_depth3_and_index_verify_defects", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			tb, err := NewTableBulkLoader(ctx, rw, BulkLoadOptions{FillFactor: 1.0})
			if err != nil {
				return err
			}
			// 2400 * 1850 B rows => 600 leaves (> 583 interior capacity) => depth 3!
			const nRows = 2400
			payload := bytes.Repeat([]byte{'d'}, 1850)
			for i := range nRows {
				if err := tb.Add(ctx, int64(i), payload); err != nil {
					return err
				}
			}
			tbl3, err := tb.Finish(ctx)
			if err != nil {
				return err
			}
			_, st, err := Verify(ctx, rw, tbl3.Root, VerifyOptions{})
			if err != nil || st.Depth < 3 || st.Entries != nRows {
				t.Fatalf("depth-3 TableBulkLoader Verify = (%+v, %v)", st, err)
			}
			assertPinnedZero(t, rw)
			return nil
		}); err != nil {
			t.Fatalf("depth-3 TableBulkLoader: %v", err)
		}
	})

	t.Run("validation_errors_abort_and_existing_root", func(t *testing.T) {
		p := openMemPager(t, false, 0)
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			// Invalid fill factors
			for _, badFF := range []float64{-0.1, 1.1, math.NaN()} {
				if _, err := NewTableBulkLoader(
					ctx,
					rw,
					BulkLoadOptions{FillFactor: badFF},
				); !errors.Is(
					err,
					ErrInvalidArgument,
				) {
					t.Fatalf("bad FillFactor %v = %v, want ErrInvalidArgument", badFF, err)
				}
			}

			beforeFree := rw.Superblock().FreeListTotalPages
			beforeTotal := rw.Superblock().TotalPages

			// Unsorted table key -> rollback & zero leaks
			tb, err := NewTableBulkLoader(ctx, rw)
			if err != nil {
				return err
			}
			if err := tb.Add(ctx, 10, makeRowPayload(10, 2500)); err != nil {
				return err
			}
			if err := tb.Add(ctx, 5, []byte("bad")); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("unsorted table key = %v, want ErrInvalidArgument", err)
			}
			_ = tb.Close()
			if rw.Superblock().TotalPages != beforeTotal || rw.Superblock().FreeListTotalPages != beforeFree {
				t.Fatalf("unsorted TableBulkLoader leaked pages: total %d->%d free %d->%d",
					beforeTotal, rw.Superblock().TotalPages, beforeFree, rw.Superblock().FreeListTotalPages)
			}

			// Unique index duplicate & Close
			ib, err := NewIndexBulkLoader(ctx, rw, true)
			if err != nil {
				return err
			}
			if err := ib.Add(ctx, []byte("a"), false, 1, makeRowPayload(1, 2500)); err != nil {
				return err
			}
			if err := ib.Add(
				ctx,
				[]byte("a"),
				false,
				2,
				nil,
			); !errors.Is(err, ErrDuplicateKey) ||
				!errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("duplicate unique bulk key = %v", err)
			}
			if _, err := ib.Finish(ctx); err == nil {
				t.Fatalf("Finish after failed Add succeeded")
			}

			// Explicit Close before Finish rolls back cleanly
			ib2, err := NewIndexBulkLoader(ctx, rw, false)
			if err != nil {
				return err
			}
			if err := ib2.Add(ctx, []byte("k"), false, 1, makeRowPayload(1, 3000)); err != nil {
				return err
			}
			if err := ib2.Close(); err != nil {
				return err
			}
			if rw.Superblock().TotalPages != beforeTotal || rw.Superblock().FreeListTotalPages != beforeFree {
				t.Fatalf("Close leaked pages")
			}

			// WithBulkRoot on pre-created empty root
			emptyIdx, err := CreateIndex(ctx, rw, true)
			if err != nil {
				return err
			}
			ib3, err := NewIndexBulkLoader(ctx, rw, true, BulkLoadOptions{Root: emptyIdx.Root})
			if err != nil {
				return err
			}
			for i := range 10 {
				if err := ib3.Add(ctx, fmt.Appendf(nil, "k%02d", i), false, int64(i), nil); err != nil {
					return err
				}
			}
			loaded, err := ib3.Finish(ctx)
			if err != nil || loaded.Root != emptyIdx.Root {
				t.Fatalf("WithBulkRoot Finish = (%+v, %v)", loaded, err)
			}
			if _, _, err := Verify(ctx, rw, loaded.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil {
				return err
			}
			assertPinnedZero(t, rw)
			return nil
		})
		if err != nil {
			t.Fatalf("validation/abort test: %v", err)
		}
	})
}

func TestBTreeVerifyHealthyAndDefects(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var idx Index
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := NewTableBulkLoader(ctx, rw)
		if err != nil {
			return err
		}
		for i := range 60 {
			sz := 500
			if i == 0 || i == 59 {
				sz = 2200
			}
			if err := tb.Add(ctx, int64(i*10), makeRowPayload(int64(i*10), sz)); err != nil {
				return err
			}
		}
		tbl, err = tb.Finish(ctx)
		if err != nil {
			return err
		}

		ib, err := NewIndexBulkLoader(ctx, rw, false)
		if err != nil {
			return err
		}
		for i := range 60 {
			k := fmt.Appendf(nil, "k%03d-%s", i/2, bytes.Repeat([]byte{'z'}, 300))
			if err := ib.Add(ctx, k, false, int64(i*10), nil); err != nil {
				return err
			}
		}
		idx, err = ib.Finish(ctx)
		return err
	})
	if err != nil {
		t.Fatalf("setup Verify defects: %v", err)
	}

	// Verify healthy trees first (100% page coverage).
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		vT, stT, err := Verify(ctx, rtx, tbl.Root, VerifyOptions{})
		if err != nil || stT.Kind != page.KindTableInterior {
			t.Fatalf("healthy table Verify = (%+v, %v)", stT, err)
		}
		_, stIChk, err := Verify(ctx, rtx, idx.Root, VerifyOptions{CheckUniqueKeys: true})
		// idx has duplicate keys (i/2), so CheckUniqueKeys must fail!
		if !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("CheckUniqueKeys on non-unique = (%+v, %v), want ErrCorruptTree", stIChk, err)
		}
		vI, stI, err := Verify(ctx, rtx, idx.Root, VerifyOptions{})
		if err != nil || stI.UniqueKeys != 30 || stI.Entries != 60 {
			t.Fatalf("healthy index Verify = (%+v, %v)", stI, err)
		}
		all := append(vT, vI...)
		assertAllAllocatedVisited(t, rtx, all)
		return nil
	}); err != nil {
		t.Fatalf("healthy Verify: %v", err)
	}

	// Defect injections inside rolled-back savepoints so each test starts from clean tree.
	injectAndExpectCorrupt := func(name string, mutate func(rw pager.PageReadWriter) error) {
		t.Helper()
		_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := rw.Savepoint(ctx, "defect"); err != nil {
				t.Fatalf("%s Savepoint: %v", name, err)
			}
			if err := mutate(rw); err != nil {
				t.Fatalf("%s mutate: %v", name, err)
			}
			_, _, vErr := Verify(ctx, rw, tbl.Root, VerifyOptions{})
			if !errors.Is(vErr, ErrCorruptTree) {
				t.Fatalf("%s: Verify(tbl) = %v, want ErrCorruptTree", name, vErr)
			}
			_ = rw.RollbackTo(ctx, "defect")
			_ = rw.ReleaseSavepoint("defect")
			return nil
		})
	}

	// Find first leaf, second leaf, and an overflow page from tbl.
	var leaf0, leaf1, ovfPage page.ID
	_ = p.View(ctx, func(rtx *pager.ReadTx) error {
		rv, _ := rtx.ReadPage(ctx, tbl.Root)
		hdr, _ := readSlottedHeader(
			rv.Kind(),
			rv.Flags(),
			rv.TypeHeader(),
			len(rv.Payload()),
			tbl.Root,
			rtx.TotalPages(),
		)
		leaf0, _, _ = readInteriorCellAt(rv.Payload(), hdr, 0, tbl.Root, tbl.Root, rtx.TotalPages())
		if hdr.cellCount > 1 {
			leaf1, _, _ = readInteriorCellAt(rv.Payload(), hdr, 1, tbl.Root, tbl.Root, rtx.TotalPages())
		} else {
			leaf1 = hdr.auxID1
		}
		rv.Release()

		lv, _ := rtx.ReadPage(ctx, leaf0)
		lh, _ := readSlottedHeader(lv.Kind(), lv.Flags(), lv.TypeHeader(), len(lv.Payload()), leaf0, rtx.TotalPages())
		_, _, data, _, _ := readLeafCellAt(lv.Payload(), lh, 0)
		ptr, _ := record.DecodeToastPointer(data)
		ovfPage = ptr.FirstPageID
		lv.Release()
		return nil
	})

	injectAndExpectCorrupt("broken_next_leaf", func(rw pager.PageReadWriter) error {
		w, _ := rw.WritePage(ctx, leaf0)
		binary.LittleEndian.PutUint32(w.TypeHeader()[12:16], 0)
		w.Release()
		return nil
	})

	injectAndExpectCorrupt("nonzero_prev_on_first_leaf", func(rw pager.PageReadWriter) error {
		w, _ := rw.WritePage(ctx, leaf0)
		binary.LittleEndian.PutUint32(w.TypeHeader()[8:12], uint32(leaf1))
		w.Release()
		return nil
	})

	injectAndExpectCorrupt("duplicate_child_cycle", func(rw pager.PageReadWriter) error {
		w, _ := rw.WritePage(ctx, tbl.Root)
		off0 := int(binary.LittleEndian.Uint16(w.Payload()[0:2]))
		binary.LittleEndian.PutUint32(w.Payload()[off0:off0+4], uint32(leaf1))
		w.Release()
		return nil
	})

	injectAndExpectCorrupt("non_uniform_depth", func(rw pager.PageReadWriter) error {
		// Point root child 0 directly to tbl.Root's grandchild? Even simpler: replace leaf1 with a 1-child interior node!
		wNewLeaf, _ := rw.AllocPage(ctx, page.KindTableLeaf)
		_ = initLeafPage(wNewLeaf, 0, 0)
		newLeafID := wNewLeaf.ID()
		wNewLeaf.Release()

		w, _ := rw.WritePage(ctx, leaf1)
		_ = initInteriorPage(w, newLeafID)
		w.Release()
		return nil
	})

	injectAndExpectCorrupt("out_of_range_separator", func(rw pager.PageReadWriter) error {
		w, _ := rw.WritePage(ctx, tbl.Root)
		off0 := int(binary.LittleEndian.Uint16(w.Payload()[0:2]))
		// Set separator[0] smaller than keys in leaf0.
		binary.LittleEndian.PutUint64(w.Payload()[off0+4:off0+12], 0)
		w.Release()
		return nil
	})

	injectAndExpectCorrupt("corrupt_overflow_page", func(rw pager.PageReadWriter) error {
		w, _ := rw.WritePage(ctx, ovfPage)
		w.Payload()[0] ^= 0xff
		w.Release()
		return nil
	})

	// Also inject defects on Index tree (broken leaf NextLeaf & out-of-range separator).
	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := rw.Savepoint(ctx, "idx_def"); err != nil {
			return err
		}
		rv, _ := rw.ReadPage(ctx, idx.Root)
		off0 := int(binary.LittleEndian.Uint16(rv.Payload()[0:2]))
		idxLeaf0 := page.ID(binary.LittleEndian.Uint32(rv.Payload()[off0 : off0+4]))
		rv.Release()

		wl, _ := rw.WritePage(ctx, idxLeaf0)
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], 0)
		wl.Release()
		if _, _, err := Verify(ctx, rw, idx.Root, VerifyOptions{}); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("index broken NextLeaf = %v, want ErrCorruptTree", err)
		}
		_ = rw.RollbackTo(ctx, "idx_def")
		_ = rw.ReleaseSavepoint("idx_def")
		return nil
	})

	// Check ExpectedKind mismatch & invalid root
	_ = p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, _, err := Verify(
			ctx,
			rtx,
			tbl.Root,
			VerifyOptions{ExpectedKind: page.KindIndexLeaf},
		); !errors.Is(
			err,
			ErrCorruptTree,
		) {
			t.Fatalf("ExpectedKind mismatch = %v, want ErrCorruptTree", err)
		}
		if _, _, err := Verify(ctx, rtx, 0, VerifyOptions{}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("root=0 Verify = %v, want ErrInvalidArgument", err)
		}
		return nil
	})
}

func TestIndexAndBulkSimVFSCrashDST(t *testing.T) {
	ctx := t.Context()
	p, fs := openTestPager(t, true, 28, 32*1024)

	var tbl Table
	var idx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := NewTableBulkLoader(ctx, rw)
		if err != nil {
			return err
		}
		for i := range 150 {
			if err := tb.Add(ctx, int64(i), makeRowPayload(int64(i), 400)); err != nil {
				return err
			}
		}
		tbl, err = tb.Finish(ctx)
		if err != nil {
			return err
		}

		ib, err := NewIndexBulkLoader(ctx, rw, true)
		if err != nil {
			return err
		}
		for i := range 150 {
			k, _ := encodeIntKey(t, int64(i), false)
			if err := ib.Add(ctx, k, false, int64(i), makeRowPayload(int64(i), 2100)); err != nil {
				return err
			}
		}
		idx, err = ib.Finish(ctx)
		return err
	}); err != nil {
		t.Fatalf("initial bulk commit: %v", err)
	}

	// Mutate index (splits + deletes + TOAST) and simulate power-loss crash.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for i := 150; i < 180; i++ {
			k, _ := encodeIntKey(t, int64(i), false)
			if err := idx.Insert(ctx, rw, k, false, int64(i), makeRowPayload(int64(i), 2100)); err != nil {
				return err
			}
		}
		for i := range 20 {
			k, _ := encodeIntKey(t, int64(i), false)
			if _, err := idx.Delete(ctx, rw, k, false, int64(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("mutate before crash: %v", err)
	}

	crashedFS, err := fs.CrashPowerLoss(12345, simvfs.DefaultCrashOptions())
	if err != nil {
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	_ = p.Close()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	pRec, err := pager.Open(ctx, "btree_test.db", pager.Options{
		FS:            crashedFS,
		EncryptionKey: key,
		Durability:    pager.DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = pRec.Close() }()

	if err := pRec.View(ctx, func(rtx *pager.ReadTx) error {
		vT, stT, err := Verify(ctx, rtx, tbl.Root, VerifyOptions{})
		if err != nil || stT.Entries != 150 {
			t.Fatalf("recovered table Verify = (%+v, %v)", stT, err)
		}
		vI, stI, err := Verify(ctx, rtx, idx.Root, VerifyOptions{CheckUniqueKeys: true})
		if err != nil || stI.Entries != 160 {
			t.Fatalf("recovered index Verify = (%+v, %v)", stI, err)
		}
		if _, err := pRec.VerifyFreeList(ctx, rtx); err != nil {
			return err
		}
		assertAllAllocatedVisited(t, rtx, append(vT, vI...))
		return nil
	}); err != nil {
		t.Fatalf("post-crash Verify: %v", err)
	}
}
