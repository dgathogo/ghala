package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func seedMultiLeafTableAndIndex(t *testing.T, uniqueIdx bool) (*pager.Pager, Table, Index) {
	t.Helper()
	p := openMemPager(t, false, 0)
	var tbl Table
	var idx Index
	row := bytes.Repeat([]byte("R"), 96)
	inc := bytes.Repeat([]byte("I"), 96)
	if err := p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(t.Context(), rw)
		if err != nil {
			return err
		}
		idx, err = CreateIndex(t.Context(), rw, uniqueIdx)
		if err != nil {
			return err
		}
		for i := int64(1); i <= 400; i++ {
			k := i * 2
			if err := tbl.Insert(t.Context(), rw, k, row); err != nil {
				return err
			}
			ik := fmt.Appendf(nil, "k-%05d", k)
			if err := idx.Insert(t.Context(), rw, ik, false, k, inc); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seedMultiLeafTableAndIndex: %v", err)
	}
	return p, tbl, idx
}

func firstTwoTableLeaves(t *testing.T, p *pager.Pager, tbl Table) (leaf0ID, leaf1ID page.ID, payloadLen int) {
	t.Helper()
	if err := p.View(t.Context(), func(tx *pager.ReadTx) error {
		payloadLen = tx.UsableSize() - page.EnvelopeSize
		c, err := tbl.OpenCursor(t.Context(), tx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		ok, err := c.First(t.Context())
		if err != nil || !ok {
			return fmt.Errorf("First = (%v, %w)", ok, err)
		}
		leaf0ID = c.leafView.ID()
		leaf1ID = c.leafHdr.auxID2
		return nil
	}); err != nil {
		t.Fatalf("firstTwoTableLeaves: %v", err)
	}
	if leaf0ID == 0 || leaf1ID == 0 {
		t.Fatalf("expected 2 leaves, got leaf0=%d leaf1=%d", leaf0ID, leaf1ID)
	}
	return leaf0ID, leaf1ID, payloadLen
}

func firstTwoIndexLeaves(t *testing.T, p *pager.Pager, idx Index) (leaf0ID, leaf1ID page.ID, payloadLen int) {
	t.Helper()
	if err := p.View(t.Context(), func(tx *pager.ReadTx) error {
		payloadLen = tx.UsableSize() - page.EnvelopeSize
		c, err := idx.OpenCursor(t.Context(), tx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		ok, err := c.First(t.Context())
		if err != nil || !ok {
			return fmt.Errorf("First = (%v, %w)", ok, err)
		}
		leaf0ID = c.leafView.ID()
		leaf1ID = c.leafHdr.auxID2
		return nil
	}); err != nil {
		t.Fatalf("firstTwoIndexLeaves: %v", err)
	}
	if leaf0ID == 0 || leaf1ID == 0 {
		t.Fatalf("expected 2 index leaves, got leaf0=%d leaf1=%d", leaf0ID, leaf1ID)
	}
	return leaf0ID, leaf1ID, payloadLen
}

func corruptTableLeafSlots(
	t *testing.T,
	rw pager.PageReadWriter,
	leafID page.ID,
	payloadLen int,
	dstSlot, srcSlot int,
) {
	t.Helper()
	w, err := rw.WritePage(t.Context(), leafID)
	if err != nil {
		t.Fatalf("WritePage(%d): %v", leafID, err)
	}
	defer w.Release()
	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
	if err != nil || int(hdr.cellCount) <= max(dstSlot, srcSlot) {
		t.Fatalf("bad table leaf %d header (%+v, err=%v)", leafID, hdr, err)
	}
	pl := w.Payload()
	offDst := int(binary.LittleEndian.Uint16(pl[dstSlot*2 : dstSlot*2+2]))
	offSrc := int(binary.LittleEndian.Uint16(pl[srcSlot*2 : srcSlot*2+2]))
	copy(pl[offDst:offDst+8], pl[offSrc:offSrc+8])
}

func corruptIndexLeafSlots(
	t *testing.T,
	rw pager.PageReadWriter,
	leafID page.ID,
	payloadLen int,
	dstSlot, srcSlot int,
) {
	t.Helper()
	w, err := rw.WritePage(t.Context(), leafID)
	if err != nil {
		t.Fatalf("WritePage(%d): %v", leafID, err)
	}
	defer w.Release()
	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
	if err != nil || int(hdr.cellCount) <= max(dstSlot, srcSlot) {
		t.Fatalf("bad index leaf %d header (%+v, err=%v)", leafID, hdr, err)
	}
	pl := w.Payload()
	offDst := int(binary.LittleEndian.Uint16(pl[dstSlot*2 : dstSlot*2+2]))
	offSrc := int(binary.LittleEndian.Uint16(pl[srcSlot*2 : srcSlot*2+2]))
	kLenDst := int(binary.LittleEndian.Uint16(pl[offDst : offDst+2]))
	kLenSrc := int(binary.LittleEndian.Uint16(pl[offSrc : offSrc+2]))
	if kLenDst != kLenSrc || kLenDst == 0 {
		t.Fatalf("key len mismatch %d vs %d", kLenDst, kLenSrc)
	}
	copy(pl[offDst+2:offDst+10], pl[offSrc+2:offSrc+10])
	copy(pl[offDst+indexLeafCellHeaderSize:offDst+indexLeafCellHeaderSize+kLenDst],
		pl[offSrc+indexLeafCellHeaderSize:offSrc+indexLeafCellHeaderSize+kLenSrc])
}

func TestTableDescent_RejectsIndexPageKind(t *testing.T) {
	ctx := t.Context()
	p, tbl, _ := seedMultiLeafTableAndIndex(t, false)

	// Allocate a KindIndexLeaf page carrying valid TableInterior bytes so
	// readSlottedHeader & validateInteriorFull would succeed unless Kind is guarded.
	var decoyID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		vRoot, err := rw.ReadPage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		rootTH := append([]byte(nil), vRoot.TypeHeader()...)
		rootPL := append([]byte(nil), vRoot.Payload()...)
		vRoot.Release()

		wi, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			return err
		}
		decoyID = wi.ID()
		copy(wi.TypeHeader(), rootTH)
		copy(wi.Payload(), rootPL)
		wi.Release()

		wr, err := rw.WritePage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		defer wr.Release()
		pl := wr.Payload()
		off0 := int(binary.LittleEndian.Uint16(pl[0:2]))
		binary.LittleEndian.PutUint32(pl[off0:off0+4], uint32(decoyID))
		return nil
	}); err != nil {
		t.Fatalf("inject index child on slot 0: %v", err)
	}

	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		if _, _, err := tbl.GetInto(ctx, tx, 2, nil); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Table.GetInto hitting KindIndexLeaf = %v, want ErrCorruptTree", err)
		}
		c, err := tbl.OpenCursor(t.Context(), tx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		if _, err := c.First(ctx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("TableCursor.First hitting KindIndexLeaf = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View slot-0 index child: %v", err)
	}

	// Also point RightChild (auxID1) to decoyID (KindIndexLeaf) for Last().
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wr, err := rw.WritePage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		defer wr.Release()
		binary.LittleEndian.PutUint32(wr.TypeHeader()[8:12], uint32(decoyID))
		return nil
	}); err != nil {
		t.Fatalf("inject index child on RightChild: %v", err)
	}

	if err := p.View(ctx, func(tx *pager.ReadTx) error {
		c, err := tbl.OpenCursor(t.Context(), tx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Last(ctx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("TableCursor.Last hitting KindIndexLeaf RightChild = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View RightChild index page: %v", err)
	}
}

func TestSiblingHop_ValidatesSiblingLeaf(t *testing.T) {
	ctx := t.Context()

	t.Run("table_cursor_next_seek_and_prev", func(t *testing.T) {
		p, tbl, _ := seedMultiLeafTableAndIndex(t, false)
		leaf0ID, leaf1ID, payloadLen := firstTwoTableLeaves(t, p, tbl)

		var prevMaxKey, delKey, leaf1FirstKey int64
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			v0, err := tx.ReadPage(ctx, leaf0ID)
			if err != nil {
				return err
			}
			h0, err := readSlottedHeader(v0.Kind(), v0.Flags(), v0.TypeHeader(), payloadLen, leaf0ID, tx.TotalPages())
			if err != nil {
				v0.Release()
				return err
			}
			delKey, _, _, _, err = readLeafCellAt(v0.Payload(), h0, int(h0.cellCount)-1)
			if err != nil {
				v0.Release()
				return err
			}
			prevMaxKey, _, _, _, err = readLeafCellAt(v0.Payload(), h0, int(h0.cellCount)-2)
			v0.Release()
			if err != nil {
				return err
			}

			v1, err := tx.ReadPage(ctx, leaf1ID)
			if err != nil {
				return err
			}
			h1, err := readSlottedHeader(v1.Kind(), v1.Flags(), v1.TypeHeader(), payloadLen, leaf1ID, tx.TotalPages())
			if err != nil {
				v1.Release()
				return err
			}
			leaf1FirstKey, _, _, _, err = readLeafCellAt(v1.Payload(), h1, 0)
			v1.Release()
			return err
		}); err != nil {
			t.Fatalf("inspect leaves: %v", err)
		}

		// Delete leaf0's last entry so Seek(delKey) lands at end of leaf0 and hops to leaf1,
		// then corrupt leaf1 slots 1..2 (keeping slot 0 ordered wrt leaf0).
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if _, err := tbl.Delete(ctx, rw, delKey); err != nil {
				return err
			}
			corruptTableLeafSlots(t, rw, leaf1ID, payloadLen, 2, 1)
			return nil
		}); err != nil {
			t.Fatalf("corrupt leaf1: %v", err)
		}

		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			c, err := tbl.OpenCursor(t.Context(), tx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			if _, err := c.Seek(ctx, delKey); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("TableCursor.Seek sibling hop = %v, want ErrCorruptTree", err)
			}
			ok, err := c.Seek(ctx, prevMaxKey)
			if err != nil || !ok {
				t.Fatalf("TableCursor.Seek(prevMaxKey) = (%v, %v)", ok, err)
			}
			if _, err := c.Next(ctx); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("TableCursor.Next sibling hop = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View Next/Seek: %v", err)
		}

		// Also corrupt leaf0 slots 0..1 (keeping leaf0 last slot valid) and verify Prev from leaf1.first.
		p2, tbl2, _ := seedMultiLeafTableAndIndex(t, false)
		l0, _, plLen := firstTwoTableLeaves(t, p2, tbl2)
		if err := p2.Update(ctx, func(rw pager.PageReadWriter) error {
			corruptTableLeafSlots(t, rw, l0, plLen, 1, 0)
			return nil
		}); err != nil {
			t.Fatalf("corrupt leaf0: %v", err)
		}
		if err := p2.View(ctx, func(tx *pager.ReadTx) error {
			c, err := tbl2.OpenCursor(ctx, tx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			ok, err := c.Seek(ctx, leaf1FirstKey)
			if err != nil || !ok {
				t.Fatalf("TableCursor.Seek(leaf1FirstKey) = (%v, %v)", ok, err)
			}
			if _, err := c.Prev(ctx); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("TableCursor.Prev sibling hop = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View Prev: %v", err)
		}
	})

	t.Run("index_cursor_and_unique_conflict_hop", func(t *testing.T) {
		p, _, idx := seedMultiLeafTableAndIndex(t, true)
		leaf0ID, leaf1ID, payloadLen := firstTwoIndexLeaves(t, p, idx)

		var prevMaxKey, delKey []byte
		var delRK int64
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			v0, err := tx.ReadPage(ctx, leaf0ID)
			if err != nil {
				return err
			}
			h0, err := readSlottedHeader(v0.Kind(), v0.Flags(), v0.TypeHeader(), payloadLen, leaf0ID, tx.TotalPages())
			if err != nil {
				v0.Release()
				return err
			}
			dk, drk, _, _, _, err := readIndexLeafCellAt(v0.Payload(), h0, int(h0.cellCount)-1)
			if err != nil {
				v0.Release()
				return err
			}
			delKey, delRK = append([]byte(nil), dk...), drk
			pk, _, _, _, _, err := readIndexLeafCellAt(v0.Payload(), h0, int(h0.cellCount)-2)
			v0.Release()
			if err != nil {
				return err
			}
			prevMaxKey = append([]byte(nil), pk...)
			return nil
		}); err != nil {
			t.Fatalf("inspect index leaves: %v", err)
		}

		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if _, err := idx.Delete(ctx, rw, delKey, false, delRK); err != nil {
				return err
			}
			corruptIndexLeafSlots(t, rw, leaf1ID, payloadLen, 2, 1)
			return nil
		}); err != nil {
			t.Fatalf("corrupt index leaf1: %v", err)
		}

		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			c, err := idx.OpenCursor(t.Context(), tx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			if _, err := c.Seek(ctx, delKey); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("IndexCursor.Seek sibling hop = %v, want ErrCorruptTree", err)
			}
			ok, err := c.Seek(ctx, prevMaxKey)
			if err != nil || !ok {
				t.Fatalf("IndexCursor.Seek(prevMaxKey) = (%v, %v)", ok, err)
			}
			if _, err := c.Next(ctx); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("IndexCursor.Next sibling hop = %v, want ErrCorruptTree", err)
			}
			if _, _, _, err := idx.LookupUnique(ctx, tx, delKey); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("Index.LookupUnique sibling hop = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View IndexCursor Next/Seek: %v", err)
		}

		// Unique Insert at delKey lands at end of leaf0 and must verify leaf1 in checkUniqueNonNullConflict.
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			return idx.Insert(ctx, rw, delKey, false, delRK+1, nil)
		})
		if !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Index.Insert checkUniqueNonNullConflict sibling hop = %v, want ErrCorruptTree", err)
		}

		// Corrupt leaf0 slots 0..1 and test IndexCursor.Prev hopping from leaf1 slot 0 to leaf0.
		p2, _, idx2 := seedMultiLeafTableAndIndex(t, true)
		l0, l1, plLen := firstTwoIndexLeaves(t, p2, idx2)
		var l1SecondKey []byte
		if err := p2.View(ctx, func(tx *pager.ReadTx) error {
			v1, err := tx.ReadPage(ctx, l1)
			if err != nil {
				return err
			}
			defer v1.Release()
			h1, err := readSlottedHeader(v1.Kind(), v1.Flags(), v1.TypeHeader(), plLen, l1, tx.TotalPages())
			if err != nil {
				return err
			}
			sk, _, _, _, _, err := readIndexLeafCellAt(v1.Payload(), h1, 1)
			if err != nil {
				return err
			}
			l1SecondKey = append([]byte(nil), sk...)
			return nil
		}); err != nil {
			t.Fatalf("read l1 second key: %v", err)
		}
		if err := p2.Update(ctx, func(rw pager.PageReadWriter) error {
			corruptIndexLeafSlots(t, rw, l0, plLen, 1, 0)
			return nil
		}); err != nil {
			t.Fatalf("corrupt index leaf0: %v", err)
		}
		if err := p2.View(ctx, func(tx *pager.ReadTx) error {
			c, err := idx2.OpenCursor(ctx, tx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			ok, err := c.Seek(ctx, l1SecondKey)
			if err != nil || !ok {
				t.Fatalf("IndexCursor.Seek(l1SecondKey) = (%v, %v)", ok, err)
			}
			ok, err = c.Prev(ctx)
			if err != nil || !ok {
				t.Fatalf("IndexCursor.Prev(to slot 0) = (%v, %v)", ok, err)
			}
			if _, err := c.Prev(ctx); !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("IndexCursor.Prev sibling hop = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View IndexCursor Prev: %v", err)
		}
	})
}

func TestCollectStorageStats_ValidationAlignment(t *testing.T) {
	ctx := t.Context()

	t.Run("corrupt_leaf", func(t *testing.T) {
		p, tbl, _ := seedMultiLeafTableAndIndex(t, false)
		leaf0ID, _, payloadLen := firstTwoTableLeaves(t, p, tbl)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			corruptTableLeafSlots(t, rw, leaf0ID, payloadLen, 1, 0)
			return nil
		}); err != nil {
			t.Fatalf("corrupt leaf0: %v", err)
		}
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			_, err := CollectStorageStats(ctx, tx, tbl.Root, page.KindTableLeaf, 0, false)
			if !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("CollectStorageStats(corrupt leaf) = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View corrupt leaf: %v", err)
		}
	})

	t.Run("corrupt_interior", func(t *testing.T) {
		p, tbl, _ := seedMultiLeafTableAndIndex(t, false)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wr, err := rw.WritePage(ctx, tbl.Root)
			if err != nil {
				return err
			}
			defer wr.Release()
			pl := wr.Payload()
			off0 := int(binary.LittleEndian.Uint16(pl[0:2]))
			off1 := int(binary.LittleEndian.Uint16(pl[2:4]))
			// Overwrite cell 1 sepKey with cell 0 sepKey -> unsorted interior separators.
			copy(pl[off1+4:off1+12], pl[off0+4:off0+12])
			return nil
		}); err != nil {
			t.Fatalf("corrupt interior: %v", err)
		}
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			_, err := CollectStorageStats(ctx, tx, tbl.Root, page.KindTableLeaf, 0, false)
			if !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("CollectStorageStats(corrupt interior) = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View corrupt interior: %v", err)
		}
	})

	t.Run("corrupt_index_leaf", func(t *testing.T) {
		p, _, idx := seedMultiLeafTableAndIndex(t, true)
		leaf0ID, _, payloadLen := firstTwoIndexLeaves(t, p, idx)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			corruptIndexLeafSlots(t, rw, leaf0ID, payloadLen, 1, 0)
			return nil
		}); err != nil {
			t.Fatalf("corrupt index leaf0: %v", err)
		}
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			_, err := CollectStorageStats(ctx, tx, idx.Root, page.KindIndexLeaf, 0, false)
			if !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("CollectStorageStats(corrupt index leaf) = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View corrupt index leaf: %v", err)
		}
	})

	t.Run("corrupt_index_interior", func(t *testing.T) {
		p, _, idx := seedMultiLeafTableAndIndex(t, true)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wr, err := rw.WritePage(ctx, idx.Root)
			if err != nil {
				return err
			}
			defer wr.Release()
			pl := wr.Payload()
			off0 := int(binary.LittleEndian.Uint16(pl[0:2]))
			off1 := int(binary.LittleEndian.Uint16(pl[2:4]))
			kLen0 := int(binary.LittleEndian.Uint16(pl[off0+4 : off0+6]))
			kLen1 := int(binary.LittleEndian.Uint16(pl[off1+4 : off1+6]))
			if kLen0 != kLen1 || kLen0 == 0 {
				return fmt.Errorf("index interior key len mismatch %d vs %d", kLen0, kLen1)
			}
			copy(pl[off1+6:off1+14], pl[off0+6:off0+14])
			copy(pl[off1+indexInteriorCellHeaderSize:off1+indexInteriorCellHeaderSize+kLen1],
				pl[off0+indexInteriorCellHeaderSize:off0+indexInteriorCellHeaderSize+kLen0])
			return nil
		}); err != nil {
			t.Fatalf("corrupt index interior: %v", err)
		}
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			_, err := CollectStorageStats(ctx, tx, idx.Root, page.KindIndexLeaf, 0, false)
			if !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("CollectStorageStats(corrupt index interior) = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View corrupt index interior: %v", err)
		}
	})

	t.Run("empty_non_root_leaf", func(t *testing.T) {
		p, tbl, _ := seedMultiLeafTableAndIndex(t, false)
		leaf0ID, _, _ := firstTwoTableLeaves(t, p, tbl)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			w, err := rw.WritePage(ctx, leaf0ID)
			if err != nil {
				return err
			}
			defer w.Release()
			return initSlottedLeafPage(w, page.KindTableLeaf, 0, 0)
		}); err != nil {
			t.Fatalf("empty non-root leaf: %v", err)
		}
		if err := p.View(ctx, func(tx *pager.ReadTx) error {
			_, err := CollectStorageStats(ctx, tx, tbl.Root, page.KindTableLeaf, 0, false)
			if !errors.Is(err, ErrCorruptTree) {
				t.Fatalf("CollectStorageStats(empty non-root leaf) = %v, want ErrCorruptTree", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("View empty non-root leaf: %v", err)
		}
	})
}
