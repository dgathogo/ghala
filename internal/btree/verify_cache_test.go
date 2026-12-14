package btree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestBTreeVerificationCacheAndInvalidation(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var idx Index
	row := make([]byte, 96)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for i := int64(1); i <= 400; i++ {
			if err := tbl.Insert(ctx, rw, i, row); err != nil {
				return err
			}
			k := fmt.Appendf(nil, "idx-%05d", i)
			if err := idx.Insert(ctx, rw, k, false, i, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// First read verifies clean root interior and leaf pages and caches their tags.
	var tblLeafID, idxLeafID page.ID
	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		if _, ok, err := tbl.GetInto(ctx, tx, 200, nil); err != nil || !ok {
			t.Fatalf("Table.GetInto(200) = (%v, %v)", ok, err)
		}
		if _, _, ok, err := idx.LookupUnique(ctx, tx, []byte("idx-00200")); err != nil || !ok {
			t.Fatalf("Index.LookupUnique = (%v, %v)", ok, err)
		}

		// Verify roots are stamped as interior nodes.
		tv, err := tx.ReadPage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		rootVal, ok := tv.Verified(tableInteriorVerifyTag)
		tv.Release()
		if !ok || page.ID(rootVal) != tbl.Root {
			t.Fatalf("table root verified = (%d, %v), want (%d, true)", rootVal, ok, tbl.Root)
		}

		iv, err := tx.ReadPage(ctx, idx.Root)
		if err != nil {
			return err
		}
		idxRootVal, ok := iv.Verified(indexInteriorVerifyTag)
		iv.Release()
		if !ok || page.ID(idxRootVal) != idx.Root {
			t.Fatalf("index root verified = (%d, %v), want (%d, true)", idxRootVal, ok, idx.Root)
		}

		// Descend to leaf 200 and confirm leaf frame is stamped too.
		payloadLen := tx.UsableSize() - page.EnvelopeSize
		lv, lid, _, _, err := descendToLeaf(ctx, tx, tbl.Root, payloadLen, 200, nil)
		if err != nil {
			return err
		}
		tblLeafID = lid
		if _, ok := lv.Verified(tableLeafVerifyTag); !ok {
			lv.Release()
			t.Fatalf("table leaf %d not cached verified", lid)
		}
		lv.Release()

		ilv, ilid, _, _, err := descendIndexToLeaf(ctx, tx, idx.Root, payloadLen, []byte("idx-00200"), 200, nil)
		if err != nil {
			return err
		}
		idxLeafID = ilid
		if _, ok := ilv.Verified(indexLeafVerifyTag); !ok {
			ilv.Release()
			t.Fatalf("index leaf %d not cached verified", ilid)
		}
		ilv.Release()
		return nil
	}); err != nil {
		t.Fatalf("View check: %v", err)
	}

	// Valid btree Put keeps leaf verification intact after commit.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return tbl.Put(ctx, rw, 200, row)
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		v, err := tx.ReadPage(ctx, tblLeafID)
		if err != nil {
			return err
		}
		defer v.Release()
		if _, ok := v.Verified(tableLeafVerifyTag); !ok {
			t.Fatalf("leaf verification lost after valid Put")
		}
		return nil
	}); err != nil {
		t.Fatalf("View after Put: %v", err)
	}

	// Concurrent readers reading cached frames stay race-free.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			_ = p.View(ctx, func(tx *pager.ReadTx) error {
				for i := range 100 {
					k := int64(((seed*100 + i) % 400) + 1)
					if _, ok, err := tbl.GetInto(ctx, tx, k, nil); err != nil || !ok {
						t.Errorf("concurrent GetInto(%d): ok=%v err=%v", k, ok, err)
						return nil
					}
					ik := fmt.Appendf(nil, "idx-%05d", k)
					if _, _, ok, err := idx.LookupUnique(ctx, tx, ik); err != nil || !ok {
						t.Errorf("concurrent LookupUnique(%s): ok=%v err=%v", ik, ok, err)
						return nil
					}
				}
				return nil
			})
		}(g)
	}
	wg.Wait()

	// Raw WritePage corrupting leaf cell ordering invalidates cached verification on Release.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, tblLeafID)
		if err != nil {
			return err
		}
		pl := w.Payload()
		// Overwrite slot 0's key with slot 1's key to break strict leaf order.
		off0 := binary.LittleEndian.Uint16(pl[0:2])
		off1 := binary.LittleEndian.Uint16(pl[2:4])
		copy(pl[off0:off0+8], pl[off1:off1+8])
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("corrupt table leaf: %v", err)
	}

	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		_, _, err := tbl.GetInto(ctx, tx, 200, nil)
		if !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Table.GetInto after raw leaf corruption = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View corrupt table leaf: %v", err)
	}

	// Same fail-closed invalidation on index leaf.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, idxLeafID)
		if err != nil {
			return err
		}
		pl := w.Payload()
		off0 := int(binary.LittleEndian.Uint16(pl[0:2]))
		off1 := int(binary.LittleEndian.Uint16(pl[2:4]))
		kLen0 := int(binary.LittleEndian.Uint16(pl[off0 : off0+2]))
		kLen1 := int(binary.LittleEndian.Uint16(pl[off1 : off1+2]))
		if kLen0 == kLen1 && kLen0 > 0 {
			copy(pl[off0+2:off0+10], pl[off1+2:off1+10])
			copy(pl[off0+indexLeafCellHeaderSize:off0+indexLeafCellHeaderSize+kLen0],
				pl[off1+indexLeafCellHeaderSize:off1+indexLeafCellHeaderSize+kLen1])
		}
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("corrupt index leaf: %v", err)
	}

	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		_, _, _, err := idx.LookupUnique(ctx, tx, []byte("idx-00200"))
		if !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Index.LookupUnique after raw leaf corruption = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View corrupt index leaf: %v", err)
	}
}

func TestBTreeColdReloadCatchesUnsortedLeaf(t *testing.T) {
	ctx := t.Context()
	p, fs := openTestPager(t, false, 0, 1024*1024)

	var tbl Table
	var leafID page.ID
	row := make([]byte, 80)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		for i := int64(1); i <= 20; i++ {
			if err := tbl.Insert(ctx, rw, i, row); err != nil {
				return err
			}
		}
		leafID = tbl.Root
		// Force duplicate key at slot 0 == slot 1 inside raw leaf page.
		w, err := rw.WritePage(ctx, leafID)
		if err != nil {
			return err
		}
		pl := w.Payload()
		off0 := binary.LittleEndian.Uint16(pl[0:2])
		off1 := binary.LittleEndian.Uint16(pl[2:4])
		copy(pl[off0:off0+8], pl[off1:off1+8])
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("seed corrupt leaf: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	p2, err := pager.Open(ctx, "btree_test.db", pager.Options{
		FS:             fs,
		CacheSizeBytes: 1024 * 1024,
		Durability:     pager.DurabilityPowerLoss,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if err := p2.View(ctx, func(tx *pager.ReadTx) error {
		// Probe key 20 (right end) — full leaf validation on cold load must catch
		// unsorted keys at slots 0..1 even though binary search probes higher slots.
		_, _, err := tbl.GetInto(ctx, tx, 20, nil)
		if !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("cold Table.GetInto(20) = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View reopened: %v", err)
	}
}
