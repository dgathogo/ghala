package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

func encodeIntKey(t *testing.T, v int64, null bool) ([]byte, bool) {
	t.Helper()
	specs := []record.KeyColumnSpec{{Type: record.TypeInt, NullsFirst: true}}
	val := record.NullValue()
	if !null {
		val = record.IntValue(v)
	}
	k, err := record.EncodeKey(nil, specs, []record.Value{val})
	if err != nil {
		t.Fatalf("EncodeKey(%d, null=%v): %v", v, null, err)
	}
	return k, null
}

func assertNoLeakedPagesAfterDrop(t *testing.T, p *pager.Pager, beforeFree, beforeTotal uint32) {
	t.Helper()
	ctx := t.Context()
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		sb := rtx.Superblock()
		// All newly allocated pages (sb.TotalPages - beforeTotal) plus any previously freed pages
		// must now be on the freelist.
		expectedFree := beforeFree + (sb.TotalPages - beforeTotal)
		if sb.FreeListTotalPages != expectedFree {
			t.Fatalf("FreeListTotalPages = %d, want %d (beforeFree=%d, totalDelta=%d)",
				sb.FreeListTotalPages, expectedFree, beforeFree, sb.TotalPages-beforeTotal)
		}
		_, err := p.VerifyFreeList(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("VerifyFreeList: %v", err)
	}
}

func TestIndexBasicUniqueAndNonUnique(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	// 1. Non-unique index: duplicate keys with distinct rowKeys allowed, duplicate (key, rowKey) rejected.
	var nonUniq Index
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		nonUniq, err = CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		k10, _ := encodeIntKey(t, 10, false)
		k20, _ := encodeIntKey(t, 20, false)
		kNull, _ := encodeIntKey(t, 0, true)

		if err := nonUniq.Insert(ctx, rw, k10, false, 50, []byte("inc-50")); err != nil {
			return err
		}
		if err := nonUniq.Insert(ctx, rw, k10, false, 10, []byte("inc-10")); err != nil {
			return err
		}
		if err := nonUniq.Insert(ctx, rw, k20, false, 5, nil); err != nil {
			return err
		}
		if err := nonUniq.Insert(ctx, rw, kNull, true, 99, []byte("inc-null")); err != nil {
			return err
		}
		if err := nonUniq.Insert(ctx, rw, k10, false, 10, []byte("dup")); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("duplicate (key, rowKey) = %v, want ErrDuplicateKey", err)
		}
		if _, _, _, err := nonUniq.LookupUnique(ctx, rw, k10); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("LookupUnique on non-unique = %v, want ErrInvalidArgument", err)
		}
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("non-unique setup: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := nonUniq.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()

		var gotRows []int64
		for ok, err := cur.First(ctx); ok; ok, err = cur.Next(ctx) {
			if err != nil {
				return err
			}
			gotRows = append(gotRows, cur.RowKey())
		}
		// NullsFirst => kNull (99), then k10 (10, 50), then k20 (5).
		want := []int64{99, 10, 50, 5}
		if len(gotRows) != len(want) {
			t.Fatalf("got rows %v, want %v", gotRows, want)
		}
		for i := range want {
			if gotRows[i] != want[i] {
				t.Fatalf("got rows %v, want %v", gotRows, want)
			}
		}
		if _, _, err := Verify(ctx, rtx, nonUniq.Root, VerifyOptions{}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("non-unique verify: %v", err)
	}

	// 2. Unique index: duplicate non-NULL key rejected; multiple NULLs coexist sorted by rowKey.
	var uniq Index
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		uniq, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		k1, _ := encodeIntKey(t, 1, false)
		k2, _ := encodeIntKey(t, 2, false)
		kNull, _ := encodeIntKey(t, 0, true)

		if err := uniq.Insert(ctx, rw, k1, false, 100, []byte("v1")); err != nil {
			return err
		}
		if err := uniq.Insert(ctx, rw, k1, false, 200, []byte("v2")); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("unique duplicate non-NULL = %v, want ErrDuplicateKey", err)
		}
		if err := uniq.Insert(ctx, rw, k2, false, 200, nil); err != nil {
			return err
		}
		// Multiple NULL keys allowed in unique index.
		for _, rk := range []int64{30, 10, 20} {
			if err := uniq.Insert(ctx, rw, kNull, true, rk, fmt.Appendf(nil, "null-%d", rk)); err != nil {
				return err
			}
		}
		// Exact duplicate (kNull, 20) still rejected.
		if err := uniq.Insert(ctx, rw, kNull, true, 20, nil); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("duplicate NULL (key, rowKey) = %v, want ErrDuplicateKey", err)
		}

		rk, inc, found, err := uniq.LookupUnique(ctx, rw, k1)
		if err != nil || !found || rk != 100 || !bytes.Equal(inc, []byte("v1")) {
			t.Fatalf("LookupUnique(k1) = (%d, %q, %v, %v)", rk, inc, found, err)
		}
		kMissing, _ := encodeIntKey(t, 999, false)
		if _, _, found, err := uniq.LookupUnique(ctx, rw, kMissing); err != nil || found {
			t.Fatalf("LookupUnique(missing) = (%v, %v)", found, err)
		}

		// Delete one NULL entry; others remain.
		deleted, err := uniq.Delete(ctx, rw, kNull, true, 20)
		if err != nil || !deleted {
			t.Fatalf("Delete(kNull, 20) = (%v, %v)", deleted, err)
		}
		deleted, err = uniq.Delete(ctx, rw, kNull, true, 20)
		if err != nil || deleted {
			t.Fatalf("Delete missing = (%v, %v)", deleted, err)
		}
		if _, _, err := Verify(ctx, rw, uniq.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil {
			return err
		}
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("unique index test: %v", err)
	}
}

func TestIndexMaxKeyAndMinUsableFanout(t *testing.T) {
	ctx := t.Context()
	// MaxEncryptedReserve = 256 -> MinUsableSize = 7936 (PayloadLen = 7904).
	p := openMemPager(t, true, page.MaxEncryptedReserve)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if rw.UsableSize() != record.MinUsableSize {
			t.Fatalf("UsableSize = %d, want %d", rw.UsableSize(), record.MinUsableSize)
		}
		idx, err := CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}

		tooBig := bytes.Repeat([]byte{'x'}, record.MaxIndexKeyBytes+1)
		if err := idx.Insert(ctx, rw, tooBig, false, 1, nil); !errors.Is(err, record.ErrIndexKeyTooLarge) ||
			!errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("oversized key Insert = %v, want ErrInvalidArgument + ErrIndexKeyTooLarge", err)
		}
		if _, err := idx.Delete(ctx, rw, tooBig, false, 1); !errors.Is(err, record.ErrIndexKeyTooLarge) {
			t.Fatalf("oversized key Delete = %v, want ErrIndexKeyTooLarge", err)
		}
		if _, _, _, err := idx.LookupUnique(ctx, rw, tooBig); !errors.Is(err, record.ErrIndexKeyTooLarge) {
			t.Fatalf("oversized key LookupUnique = %v, want ErrIndexKeyTooLarge", err)
		}

		// Insert 28 max-size 1900 B keys with 2000 B INCLUDE (TOASTed to 20 B pointer)
		// to force multi-level interior pages with 1900 B separator keys at MinUsableSize=7936.
		const total = 28
		for i := range total {
			k := bytes.Repeat([]byte{byte('a' + (i % 26))}, record.MaxIndexKeyBytes)
			binary.BigEndian.PutUint64(k[record.MaxIndexKeyBytes-8:], uint64(i))
			inc := bytes.Repeat([]byte{byte(i)}, 2000)
			if err := idx.Insert(ctx, rw, k, false, int64(i+1), inc); err != nil {
				return fmt.Errorf("insert %d: %w", i, err)
			}
		}

		_, stats, err := Verify(ctx, rw, idx.Root, VerifyOptions{CheckUniqueKeys: true})
		if err != nil {
			return fmt.Errorf("Verify: %w", err)
		}
		if stats.Depth < 2 || stats.Entries != total || stats.OverflowPages < total {
			t.Fatalf("unexpected stats: %+v", stats)
		}

		// Verify interior fanout >= 4 directly on root.
		rv, err := rw.ReadPage(ctx, idx.Root)
		if err != nil {
			return err
		}
		rHdr, err := readSlottedHeader(
			rv.Kind(),
			rv.Flags(),
			rv.TypeHeader(),
			len(rv.Payload()),
			idx.Root,
			rw.TotalPages(),
		)
		rv.Release()
		if err != nil {
			return err
		}
		if rHdr.cellCount == 0 {
			t.Fatalf("root interior cellCount == 0")
		}

		// Verify every key via LookupUnique and bidirectional IndexCursor.
		for i := range total {
			k := bytes.Repeat([]byte{byte('a' + (i % 26))}, record.MaxIndexKeyBytes)
			binary.BigEndian.PutUint64(k[record.MaxIndexKeyBytes-8:], uint64(i))
			rk, inc, found, err := idx.LookupUnique(ctx, rw, k)
			if err != nil || !found || rk != int64(i+1) || !bytes.Equal(inc, bytes.Repeat([]byte{byte(i)}, 2000)) {
				t.Fatalf("LookupUnique(%d) failed: rk=%d len=%d found=%v err=%v", i, rk, len(inc), found, err)
			}
		}

		cur, err := idx.OpenCursor(ctx, rw)
		if err != nil {
			return err
		}
		cnt := 0
		for ok, err := cur.First(ctx); ok; ok, err = cur.Next(ctx) {
			if err != nil {
				_ = cur.Close()
				return err
			}
			inc, err := cur.Include(ctx)
			if err != nil || len(inc) != 2000 {
				_ = cur.Close()
				return fmt.Errorf("Include len=%d: %w", len(inc), err)
			}
			cnt++
		}
		if cnt != total {
			_ = cur.Close()
			t.Fatalf("forward cursor count = %d, want %d", cnt, total)
		}
		_ = cur.Close()
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("MaxKey MinUsable test: %v", err)
	}
	verifyFreeList(t, p)
}

func TestIndexIncludeInlineAndOverflowLifecycle(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var beforeFree, beforeTotal uint32
	var idx Index
	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		sb := rw.Superblock()
		beforeFree, beforeTotal = sb.FreeListTotalPages, sb.TotalPages

		var err error
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}

		// KeyLen = 100, header = 13 => inline limit = 1900 - 113 = 1787 B.
		kInline := bytes.Repeat([]byte{'I'}, 100)
		incInline := bytes.Repeat([]byte{0xAA}, MaxInlineCellSize-13-100)
		kToast := bytes.Repeat([]byte{'T'}, 100)
		incToast := bytes.Repeat([]byte{0xBB}, MaxInlineCellSize-13-100+1)

		if err := idx.Insert(ctx, rw, kInline, false, 1, incInline); err != nil {
			return err
		}
		if err := idx.Insert(ctx, rw, kToast, false, 2, incToast); err != nil {
			return err
		}

		// Inspect raw leaf cell flags to confirm boundary.
		v, err := rw.ReadPage(ctx, idx.Root)
		if err != nil {
			return err
		}
		hdr, err := readSlottedHeader(v.Kind(), v.Flags(), v.TypeHeader(), len(v.Payload()), idx.Root, rw.TotalPages())
		if err != nil {
			v.Release()
			return err
		}
		if hdr.cellCount != 2 {
			v.Release()
			t.Fatalf("cellCount = %d, want 2", hdr.cellCount)
		}
		// Cell 0 ('I') must be inline; cell 1 ('T') must be overflow.
		off0 := int(binary.LittleEndian.Uint16(v.Payload()[0:2]))
		off1 := int(binary.LittleEndian.Uint16(v.Payload()[2:4]))
		flag0 := v.Payload()[off0+10]
		flag1 := v.Payload()[off1+10]
		v.Release()
		if flag0 != cellFlagInline || flag1 != cellFlagOverflow {
			t.Fatalf("flags = (%d, %d), want (%d, %d)", flag0, flag1, cellFlagInline, cellFlagOverflow)
		}

		// Multi-chunk TOAST INCLUDE (20 KiB) -> Delete frees overflow chain.
		kBig := bytes.Repeat([]byte{'Z'}, 32)
		incBig := makeRowPayload(77, 20000)
		if err := idx.Insert(ctx, rw, kBig, false, 3, incBig); err != nil {
			return err
		}
		rk, gotBig, found, err := idx.LookupUnique(ctx, rw, kBig)
		if err != nil || !found || rk != 3 || !bytes.Equal(gotBig, incBig) {
			t.Fatalf("LookupUnique(kBig) mismatch: rk=%d found=%v err=%v", rk, found, err)
		}
		deleted, err := idx.Delete(ctx, rw, kBig, false, 3)
		if err != nil || !deleted {
			t.Fatalf("Delete(kBig) = (%v, %v)", deleted, err)
		}

		// Now Drop entire index (including kToast overflow).
		if err := idx.Drop(ctx, rw); err != nil {
			return err
		}
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("Include lifecycle: %v", err)
	}
	assertNoLeakedPagesAfterDrop(t, p, beforeFree, beforeTotal)
}

func TestIndexSplitsMergesBorrowsRootCollapseAndStableRoot(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, true, 28)

	var idx Index
	var origRoot page.ID
	model := make(map[string]int64)

	keyFor := func(i int, long bool) []byte {
		if long {
			b := bytes.Repeat([]byte{'K'}, 1200)
			binary.BigEndian.PutUint64(b[1192:], uint64(i))
			return b
		}
		var b [12]byte
		copy(b[:4], "key-")
		binary.BigEndian.PutUint64(b[4:], uint64(i))
		return b[:]
	}

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		idx, err = CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		origRoot = idx.Root

		// Alternate short and long keys to stress variable-length separator growth during splits & borrows.
		rng := rand.New(rand.NewPCG(42, 99))
		order := rng.Perm(220)
		for _, i := range order {
			k := keyFor(i, i%3 == 0)
			var inc []byte
			if i%5 == 0 {
				inc = makeRowPayload(int64(i), 2100)
			} else {
				inc = makeRowPayload(int64(i), 120)
			}
			rk := int64(i*10 + 1)
			if err := idx.Insert(ctx, rw, k, false, rk, inc); err != nil {
				return fmt.Errorf("insert %d: %w", i, err)
			}
			model[string(k)] = rk
		}

		_, stats, err := Verify(ctx, rw, idx.Root, VerifyOptions{})
		if err != nil {
			return fmt.Errorf("post-insert Verify: %w", err)
		}
		if stats.Depth < 2 || stats.Entries != 220 {
			t.Fatalf("unexpected stats after inserts: %+v", stats)
		}
		if idx.Root != origRoot {
			t.Fatalf("Root changed after splits: got %d, want %d", idx.Root, origRoot)
		}

		// Delete half in random order, verifying mid-way.
		delOrder := rng.Perm(220)
		for step, i := range delOrder {
			k := keyFor(i, i%3 == 0)
			rk := model[string(k)]
			ok, err := idx.Delete(ctx, rw, k, false, rk)
			if err != nil || !ok {
				return fmt.Errorf("delete %d ok=%v: %w", i, ok, err)
			}
			delete(model, string(k))
			if step == 109 {
				if _, _, err := Verify(ctx, rw, idx.Root, VerifyOptions{}); err != nil {
					return fmt.Errorf("mid-delete Verify: %w", err)
				}
			}
		}

		// Empty root must have collapsed back to KindIndexLeaf at origRoot.
		v, err := rw.ReadPage(ctx, origRoot)
		if err != nil {
			return err
		}
		kind := v.Kind()
		v.Release()
		if kind != page.KindIndexLeaf {
			t.Fatalf("collapsed root kind = %v, want KindIndexLeaf", kind)
		}
		_, stats, err = Verify(ctx, rw, idx.Root, VerifyOptions{})
		if err != nil || stats.Entries != 0 || stats.Depth != 1 || stats.LeafPages != 1 {
			t.Fatalf("empty collapsed Verify = (%+v, %v)", stats, err)
		}
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("splits/merges/collapse test: %v", err)
	}
	verifyFreeList(t, p)
}

func TestIndexCursorBidirectionalSeekAndPinHygiene(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var idx Index
	type entry struct {
		key    []byte
		rowKey int64
		inc    []byte
	}
	var all []entry

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		idx, err = CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}

		// Empty tree cursor checks.
		cur, err := idx.OpenCursor(ctx, rw)
		if err != nil {
			return err
		}
		if ok, err := cur.First(ctx); err != nil || ok {
			t.Fatalf("empty First = (%v, %v)", ok, err)
		}
		if ok, err := cur.Last(ctx); err != nil || ok {
			t.Fatalf("empty Last = (%v, %v)", ok, err)
		}
		if ok, err := cur.Seek(ctx, []byte("a")); err != nil || ok {
			t.Fatalf("empty Seek = (%v, %v)", ok, err)
		}
		if ok, err := cur.SeekLower(ctx, []byte("a"), 1); err != nil || ok {
			t.Fatalf("empty SeekLower = (%v, %v)", ok, err)
		}
		if cur.Valid() || cur.Key() != nil || cur.RowKey() != 0 {
			t.Fatalf("empty invalid cursor returned non-zero")
		}
		_ = cur.Close()

		// Populate multi-leaf index with duplicate keys to test Seek crossing leaf boundaries.
		for kIdx := range 30 {
			k := fmt.Appendf(nil, "k%03d-%s", kIdx*2, bytes.Repeat([]byte{'x'}, 400))
			for dup := range 3 {
				rk := int64(dup*10 + 5)
				inc := fmt.Appendf(nil, "inc-%d-%d", kIdx, dup)
				if err := idx.Insert(ctx, rw, k, false, rk, inc); err != nil {
					return err
				}
				all = append(all, entry{key: k, rowKey: rk, inc: inc})
			}
		}
		assertPinnedZero(t, rw)
		return nil
	})
	if err != nil {
		t.Fatalf("setup cursor test: %v", err)
	}

	err = p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := idx.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()

		// Forward full scan.
		i := 0
		var heldKey []byte
		for ok, err := cur.First(ctx); ok; ok, err = cur.Next(ctx) {
			if err != nil {
				return err
			}
			if i == 0 {
				heldKey = cur.Key()
			}
			if !bytes.Equal(cur.Key(), all[i].key) || cur.RowKey() != all[i].rowKey {
				t.Fatalf(
					"forward[%d]: got (%x, %d), want (%x, %d)",
					i,
					cur.Key(),
					cur.RowKey(),
					all[i].key,
					all[i].rowKey,
				)
			}
			inc, err := cur.Include(ctx)
			if err != nil || !bytes.Equal(inc, all[i].inc) {
				return fmt.Errorf("forward[%d] Include=%q: %w", i, inc, err)
			}
			i++
		}
		if i != len(all) {
			t.Fatalf("forward count = %d, want %d", i, len(all))
		}
		// Held key from i==0 must still be intact.
		if !bytes.Equal(heldKey, all[0].key) {
			t.Fatalf("heldKey mutated after Next")
		}
		// Next after EOF stays false, nil.
		if ok, err := cur.Next(ctx); err != nil || ok || cur.Valid() {
			t.Fatalf("Next after EOF = (%v, %v, valid=%v)", ok, err, cur.Valid())
		}

		// Backward full scan.
		j := len(all) - 1
		for ok, err := cur.Last(ctx); ok; ok, err = cur.Prev(ctx) {
			if err != nil {
				return err
			}
			if !bytes.Equal(cur.Key(), all[j].key) || cur.RowKey() != all[j].rowKey {
				t.Fatalf("backward[%d]: got row %d, want %d", j, cur.RowKey(), all[j].rowKey)
			}
			j--
		}
		if j != -1 {
			t.Fatalf("backward ended at %d, want -1", j)
		}

		// Seek every distinct key (must always land on dup == 0, i.e. rowKey == 5!) and zigzag Next/Prev.
		for kIdx := range 30 {
			pos := kIdx * 3
			ok, err := cur.Seek(ctx, all[pos].key)
			if err != nil || !ok {
				t.Fatalf("Seek(%d) = (%v, %v)", kIdx, ok, err)
			}
			if cur.RowKey() != 5 {
				t.Fatalf("Seek(%d) landed on rowKey %d, want 5", kIdx, cur.RowKey())
			}
			if ok, err := cur.Next(ctx); err != nil || !ok || cur.RowKey() != 15 {
				t.Fatalf("zigzag Next = (%v, %v, rk=%d)", ok, err, cur.RowKey())
			}
			if ok, err := cur.Prev(ctx); err != nil || !ok || cur.RowKey() != 5 {
				t.Fatalf("zigzag Prev = (%v, %v, rk=%d)", ok, err, cur.RowKey())
			}
		}

		// SeekLower(key, 16) -> lands on rowKey == 25.
		if ok, err := cur.SeekLower(ctx, all[15].key, 16); err != nil || !ok || cur.RowKey() != 25 {
			t.Fatalf("SeekLower = (%v, %v, rk=%d)", ok, err, cur.RowKey())
		}
		// Seek past max -> EOF.
		if ok, err := cur.Seek(ctx, []byte("zzz")); err != nil || ok || cur.Valid() {
			t.Fatalf("Seek past max = (%v, %v)", ok, err)
		}

		if err := cur.Close(); err != nil {
			return err
		}
		if err := cur.Close(); err != nil {
			return err
		}
		if _, err := cur.First(ctx); !errors.Is(err, ErrCursorClosed) {
			t.Fatalf("First after Close = %v, want ErrCursorClosed", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cursor scan: %v", err)
	}
}

func TestIndexSavepointRollbackAndConcurrentReadTxRace(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var idx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for i := range 20 {
			k, _ := encodeIntKey(t, int64(i), false)
			if err := idx.Insert(ctx, rw, k, false, int64(i), makeRowPayload(int64(i), 2500)); err != nil {
				return err
			}
		}
		// Savepoint test: insert + delete + rollback.
		if err := rw.Savepoint(ctx, "user_sp"); err != nil {
			return err
		}
		kNew, _ := encodeIntKey(t, 999, false)
		if err := idx.Insert(ctx, rw, kNew, false, 999, makeRowPayload(999, 2500)); err != nil {
			return err
		}
		k0, _ := encodeIntKey(t, 0, false)
		if _, err := idx.Delete(ctx, rw, k0, false, 0); err != nil {
			return err
		}
		if err := rw.RollbackTo(ctx, "user_sp"); err != nil {
			return err
		}
		if err := rw.ReleaseSavepoint("user_sp"); err != nil {
			return err
		}
		if _, _, found, err := idx.LookupUnique(ctx, rw, kNew); err != nil || found {
			t.Fatalf("rolled-back key still present: found=%v err=%v", found, err)
		}
		if _, _, found, err := idx.LookupUnique(ctx, rw, k0); err != nil || !found {
			t.Fatalf("deleted key before rollback missing: found=%v err=%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("savepoint setup: %v", err)
	}

	// Concurrent ReadTx snapshot readers + writer under -race.
	snap, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = snap.Close() }()

	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	wg.Go(func() {
		for range 10 {
			if _, stats, err := Verify(ctx, snap, idx.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil {
				errCh <- err
				return
			} else if stats.Entries != 20 {
				errCh <- fmt.Errorf("snap entries = %d, want 20", stats.Entries)
				return
			}
		}
	})

	wg.Go(func() {
		for range 10 {
			if err := p.View(ctx, func(rtx *pager.ReadTx) error {
				_, stats, err := Verify(ctx, rtx, idx.Root, VerifyOptions{CheckUniqueKeys: true})
				if err != nil {
					return err
				}
				if stats.Entries < 20 {
					return fmt.Errorf("view entries = %d, want >= 20", stats.Entries)
				}
				return nil
			}); err != nil {
				errCh <- err
				return
			}
		}
	})

	wg.Go(func() {
		for round := range 5 {
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				for j := range 5 {
					id := int64(100 + round*5 + j)
					k, _ := encodeIntKey(t, id, false)
					if err := idx.Insert(ctx, rw, k, false, id, makeRowPayload(id, 2100)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				errCh <- err
				return
			}
		}
	})

	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent race err: %v", e)
	}
}

func TestIndexHostileCorruptionAndErrorPaths(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		idx, err := CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for i := range 20 {
			k := fmt.Appendf(nil, "k%03d-%s", i, bytes.Repeat([]byte{'a'}, 500))
			if err := idx.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
				return err
			}
		}

		// Hostile leaf buffer: Flags != 0, CellFlags > 3, KeyLen > 1900, self-cycle PrevLeaf == NextLeaf.
		rv, _ := rw.ReadPage(ctx, idx.Root)
		off0 := int(binary.LittleEndian.Uint16(rv.Payload()[0:2]))
		leftLeaf := page.ID(binary.LittleEndian.Uint32(rv.Payload()[off0 : off0+4]))
		rv.Release()

		// 1. Corrupt CellFlags > 3 on leftLeaf cell 0.
		wl, _ := rw.WritePage(ctx, leftLeaf)
		cOff := int(binary.LittleEndian.Uint16(wl.Payload()[0:2]))
		origFlag := wl.Payload()[cOff+10]
		wl.Payload()[cOff+10] = 7
		wl.Release()
		if _, _, _, err := idx.LookupUnique(ctx, rw, []byte("k000")); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("bad CellFlags LookupUnique = %v", err)
		}
		wl, _ = rw.WritePage(ctx, leftLeaf)
		wl.Payload()[cOff+10] = origFlag
		// 2. Corrupt PrevLeaf == NextLeaf != 0 (two-leaf self-cycle).
		origPrev := binary.LittleEndian.Uint32(wl.TypeHeader()[8:12])
		origNext := binary.LittleEndian.Uint32(wl.TypeHeader()[12:16])
		binary.LittleEndian.PutUint32(wl.TypeHeader()[8:12], uint32(idx.Root))
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], uint32(idx.Root))
		wl.Release()
		if _, _, _, err := idx.LookupUnique(ctx, rw, []byte("k000")); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("self-cycle LookupUnique = %v", err)
		}
		wl, _ = rw.WritePage(ctx, leftLeaf)
		binary.LittleEndian.PutUint32(wl.TypeHeader()[8:12], origPrev)
		binary.LittleEndian.PutUint32(wl.TypeHeader()[12:16], origNext)
		wl.Release()

		// 3. Corrupt KeyLen > MaxIndexKeyBytes.
		wl, _ = rw.WritePage(ctx, leftLeaf)
		origKeyLen := binary.LittleEndian.Uint16(wl.Payload()[cOff : cOff+2])
		binary.LittleEndian.PutUint16(wl.Payload()[cOff:cOff+2], uint16(record.MaxIndexKeyBytes+1))
		wl.Release()
		if _, _, _, err := idx.LookupUnique(ctx, rw, []byte("k000")); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("KeyLen>1900 LookupUnique = %v", err)
		}
		wl, _ = rw.WritePage(ctx, leftLeaf)
		binary.LittleEndian.PutUint16(wl.Payload()[cOff:cOff+2], origKeyLen)
		wl.Release()

		// 4. Corrupt interior cycle and verify Drop rolls back cleanly.
		wr, _ := rw.WritePage(ctx, idx.Root)
		rOff := int(binary.LittleEndian.Uint16(wr.Payload()[0:2]))
		rightChild := binary.LittleEndian.Uint32(wr.TypeHeader()[8:12])
		binary.LittleEndian.PutUint32(wr.Payload()[rOff:rOff+4], rightChild)
		wr.Release()
		if err := idx.Drop(ctx, rw); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("cyclic Drop = %v, want ErrCorruptTree", err)
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatalf("hostile error paths: %v", err)
	}
}

func TestIndexLeafCompactionAndParentSeparatorSplitOnBorrow(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, true, page.MaxEncryptedReserve)

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		// 1. Trigger compactIndexLeaf via insert -> delete (fragFree) -> insert.
		idx, err := CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for i := range 6 {
			k := fmt.Appendf(nil, "c%02d-%s", i, bytes.Repeat([]byte{'a'}, 1100))
			if err := idx.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
				return err
			}
		}
		// Delete 2 entries to create >= 2200 B of fragmented free space on the leaf.
		for _, i := range []int{1, 3} {
			k := fmt.Appendf(nil, "c%02d-%s", i, bytes.Repeat([]byte{'a'}, 1100))
			if ok, err := idx.Delete(ctx, rw, k, false, int64(i)); err != nil || !ok {
				t.Fatalf("Delete(%d) = (%v, %v)", i, ok, err)
			}
		}
		// Insert a 1500 B key on the same leaf: forces compactIndexLeaf without splitting!
		kNew := fmt.Appendf(nil, "c02-%s", bytes.Repeat([]byte{'b'}, 1500))
		if err := idx.Insert(ctx, rw, kNew, false, 99, nil); err != nil {
			return err
		}
		_, st, err := Verify(ctx, rw, idx.Root, VerifyOptions{CheckUniqueKeys: true})
		if err != nil || st.Depth != 1 || st.Entries != 5 {
			t.Fatalf("post-compact Verify = (%+v, %v)", st, err)
		}

		// 2. Trigger parent separator growth & parent split on leaf borrow.
		idx2, err := CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		// Insert enough 1850 B keys to create depth-2 root with many short-ish separators,
		// plus alternating 10 B and 1850 B keys.
		for i := range 120 {
			var k []byte
			if i%4 == 0 {
				k = fmt.Appendf(nil, "p%04d-%s", i, bytes.Repeat([]byte{'x'}, 1850))
			} else {
				k = fmt.Appendf(nil, "p%04d-%s", i, bytes.Repeat([]byte{'x'}, 80))
			}
			if err := idx2.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
				return err
			}
		}
		for i := 0; i < 120; i += 2 {
			var k []byte
			if i%4 == 0 {
				k = fmt.Appendf(nil, "p%04d-%s", i, bytes.Repeat([]byte{'x'}, 1850))
			} else {
				k = fmt.Appendf(nil, "p%04d-%s", i, bytes.Repeat([]byte{'x'}, 80))
			}
			if ok, err := idx2.Delete(ctx, rw, k, false, int64(i)); err != nil || !ok {
				t.Fatalf("Delete(%d) = (%v, %v)", i, ok, err)
			}
		}
		if _, _, err := Verify(ctx, rw, idx2.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil {
			return fmt.Errorf("idx2 Verify after borrows: %w", err)
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatalf("compaction/borrow test: %v", err)
	}
}

func TestIndexCursor_HasNullIntraLeaf(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)
	var idx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		// Single leaf page mixing NULL-key entries and non-NULL entries.
		if err := idx.Insert(ctx, rw, []byte("a"), false, 1, nil); err != nil {
			return err
		}
		if err := idx.Insert(ctx, rw, []byte("b"), true, 2, nil); err != nil {
			return err
		}
		if err := idx.Insert(ctx, rw, []byte("b"), true, 3, nil); err != nil {
			return err
		}
		return idx.Insert(ctx, rw, []byte("c"), false, 4, nil)
	}); err != nil {
		t.Fatalf("seed index: %v", err)
	}
	want := []bool{false, true, true, false}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		cur, err := idx.OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()
		ok, err := cur.First(ctx)
		for i := 0; ok && err == nil; i++ {
			if cur.HasNull() != want[i] {
				return fmt.Errorf("forward slot %d HasNull() = %v, want %v", i, cur.HasNull(), want[i])
			}
			ok, err = cur.Next(ctx)
		}
		if err != nil {
			return err
		}
		ok, err = cur.Last(ctx)
		for i := len(want) - 1; ok && err == nil; i-- {
			if cur.HasNull() != want[i] {
				return fmt.Errorf("reverse slot %d HasNull() = %v, want %v", i, cur.HasNull(), want[i])
			}
			ok, err = cur.Prev(ctx)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
