package btree

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func FuzzTableBTreeOps(f *testing.F) {
	f.Add([]byte{0, 1, 20, 0, 2, 120, 1, 1, 0, 2, 1, 0})
	f.Add([]byte{0, 5, 250, 0, 6, 250, 0, 7, 250, 2, 6, 0, 0, 6, 30})

	f.Fuzz(func(t *testing.T, ops []byte) {
		ctx := t.Context()
		p := openMemPager(t, false, 0)
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		tbl, err := CreateTable(ctx, tx)
		if err != nil {
			t.Fatalf("CreateTable: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit create: %v", err)
		}

		model := make(map[int64][]byte)
		maxSteps := min(len(ops)/3, 80)
		wtx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite ops: %v", err)
		}
		for s := range maxSteps {
			op := ops[s*3] % 4
			key := int64(int8(ops[s*3+1]))
			sz := 16 + int(ops[s*3+2])*2
			if ops[s*3+2] > 240 {
				// Occasionally exceed MaxInlineCellSize to exercise KindOverflow TOAST chains.
				sz = 2000 + int(ops[s*3+2])*2
			}
			switch op {
			case 0, 1: // Put
				val := makeRowPayload(key, sz)
				if err := tbl.Put(ctx, wtx, key, val); err != nil {
					t.Fatalf("Put(%d): %v", key, err)
				}
				model[key] = val
			case 2: // Delete
				del, err := tbl.Delete(ctx, wtx, key)
				if err != nil {
					t.Fatalf("Delete(%d): %v", key, err)
				}
				_, want := model[key]
				if del != want {
					t.Fatalf("Delete(%d) = %v, model = %v", key, del, want)
				}
				delete(model, key)
			case 3: // GetInto
				got, found, err := tbl.GetInto(ctx, wtx, key, nil)
				if err != nil {
					t.Fatalf("GetInto(%d): %v", key, err)
				}
				want, ok := model[key]
				if found != ok || (found && !bytes.Equal(got, want)) {
					t.Fatalf("GetInto(%d) mismatch: found=%v (want %v)", key, found, ok)
				}
			}
		}
		if err := wtx.Commit(ctx); err != nil {
			t.Fatalf("Commit ops: %v", err)
		}

		rtx, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead: %v", err)
		}
		defer rtx.Close()

		_, stats, err := Verify(ctx, rtx, tbl.Root, VerifyOptions{ExpectedKind: page.KindTableLeaf})
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if stats.Entries != int64(len(model)) {
			t.Fatalf("Verify Entries = %d, want %d", stats.Entries, len(model))
		}

		cur, err := tbl.OpenCursor(ctx, rtx)
		if err != nil {
			t.Fatalf("OpenCursor: %v", err)
		}
		defer func() { _ = cur.Close() }()

		wantKeys := make([]int64, 0, len(model))
		for k := range model {
			wantKeys = append(wantKeys, k)
		}
		slices.Sort(wantKeys)

		idx := 0
		ok, err := cur.First(ctx)
		for err == nil && ok {
			if idx >= len(wantKeys) || cur.Key() != wantKeys[idx] {
				t.Fatalf("cursor key mismatch at %d: got %d", idx, cur.Key())
			}
			val, verr := cur.Value(ctx)
			if verr != nil || !bytes.Equal(val, model[wantKeys[idx]]) {
				t.Fatalf("cursor value mismatch at key %d: err=%v", cur.Key(), verr)
			}
			idx++
			ok, err = cur.Next(ctx)
		}
		if err != nil || idx != len(wantKeys) {
			t.Fatalf("cursor scan count=%d want=%d err=%v", idx, len(wantKeys), err)
		}
	})
}

func FuzzSecondaryIndexOps(f *testing.F) {
	f.Add([]byte{0, 1, 10, 0, 2, 11, 1, 1, 10, 2, 2, 11})

	f.Fuzz(func(t *testing.T, ops []byte) {
		ctx := t.Context()
		p := openMemPager(t, false, 0)
		tx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		idxTree, err := CreateIndex(ctx, tx, false)
		if err != nil {
			t.Fatalf("CreateIndex: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit create: %v", err)
		}

		type idxEntry struct {
			k  int64
			rk int64
		}
		model := make(map[idxEntry]bool)
		spec := []record.KeyColumnSpec{{Type: record.TypeInt, NullsFirst: true}}

		maxSteps := min(len(ops)/3, 80)
		wtx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite ops: %v", err)
		}
		for s := range maxSteps {
			op := ops[s*3] % 3
			kVal := int64(int8(ops[s*3+1]))
			rk := int64(ops[s*3+2]) + 1
			encKey, kerr := record.EncodeKey(nil, spec, []record.Value{record.IntValue(kVal)})
			if kerr != nil {
				t.Fatalf("EncodeKey: %v", kerr)
			}
			ent := idxEntry{k: kVal, rk: rk}
			switch op {
			case 0:
				if !model[ent] {
					var inc [8]byte
					binary.LittleEndian.PutUint64(inc[:], uint64(rk))
					if err := idxTree.Insert(ctx, wtx, encKey, false, rk, inc[:]); err != nil {
						t.Fatalf("Index.Insert: %v", err)
					}
					model[ent] = true
				}
			case 1:
				deleted, err := idxTree.Delete(ctx, wtx, encKey, false, rk)
				if err != nil {
					t.Fatalf("Index.Delete: %v", err)
				}
				if deleted != model[ent] {
					t.Fatalf("Index.Delete = %v, want %v", deleted, model[ent])
				}
				delete(model, ent)
			case 2: // Cursor Seek verification
				cur, cerr := idxTree.OpenCursor(ctx, wtx)
				if cerr != nil {
					t.Fatalf("OpenCursor Seek: %v", cerr)
				}
				found, serr := cur.SeekLower(ctx, encKey, rk)
				if serr != nil {
					_ = cur.Close()
					t.Fatalf("SeekLower: %v", serr)
				}
				exact := found && bytes.Equal(cur.Key(), encKey) && cur.RowKey() == rk
				if err := cur.Close(); err != nil {
					t.Fatalf("cur.Close: %v", err)
				}
				if exact != model[ent] {
					t.Fatalf("SeekLower(%d,%d) exact=%v, model=%v", kVal, rk, exact, model[ent])
				}
			}
		}
		if err := wtx.Commit(ctx); err != nil {
			t.Fatalf("Commit ops: %v", err)
		}

		rtx, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead: %v", err)
		}
		defer rtx.Close()

		_, stats, err := Verify(ctx, rtx, idxTree.Root, VerifyOptions{ExpectedKind: page.KindIndexLeaf})
		if err != nil {
			t.Fatalf("Index Verify: %v", err)
		}
		if stats.Entries != int64(len(model)) {
			t.Fatalf("Index Entries = %d, want %d", stats.Entries, len(model))
		}

		wantEntries := make([]idxEntry, 0, len(model))
		for e := range model {
			wantEntries = append(wantEntries, e)
		}
		slices.SortFunc(wantEntries, func(a, b idxEntry) int {
			return cmp.Or(cmp.Compare(a.k, b.k), cmp.Compare(a.rk, b.rk))
		})

		cur, err := idxTree.OpenCursor(ctx, rtx)
		if err != nil {
			t.Fatalf("OpenCursor verify: %v", err)
		}
		defer func() { _ = cur.Close() }()

		idx := 0
		ok, err := cur.First(ctx)
		for err == nil && ok {
			if idx >= len(wantEntries) {
				t.Fatalf("extra cursor entry %d (rowKey=%d)", idx, cur.RowKey())
			}
			want := wantEntries[idx]
			wantKey, kerr := record.EncodeKey(nil, spec, []record.Value{record.IntValue(want.k)})
			if kerr != nil {
				t.Fatalf("EncodeKey want: %v", kerr)
			}
			if !bytes.Equal(cur.Key(), wantKey) || cur.RowKey() != want.rk {
				t.Fatalf("index entry %d mismatch: got rowKey=%d, want=%+v", idx, cur.RowKey(), want)
			}
			inc, ierr := cur.Include(ctx)
			if ierr != nil || len(inc) != 8 || binary.LittleEndian.Uint64(inc) != uint64(want.rk) {
				t.Fatalf("index include mismatch at %d: inc=%x err=%v", idx, inc, ierr)
			}
			idx++
			ok, err = cur.Next(ctx)
		}
		if err != nil || idx != len(wantEntries) {
			t.Fatalf("index cursor scan count=%d want=%d err=%v", idx, len(wantEntries), err)
		}
	})
}

func FuzzCorruptBTreePageDecode(f *testing.F) {
	// Extract valid table leaf and index leaf payload images as seeds.
	extractSeed := func(isIndex bool) []byte {
		p, err := pager.Open(f.Context(), "seed_btree.db", pager.Options{
			FS:         vfs.NewMemFS(),
			Durability: pager.DurabilityProcessCrash,
		})
		if err != nil {
			f.Fatalf("seed Open: %v", err)
		}
		defer func() { _ = p.Close() }()
		ctx := f.Context()
		var root page.ID
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if isIndex {
				idx, err := CreateIndex(ctx, rw, true)
				if err != nil {
					return err
				}
				root = idx.Root
				spec := []record.KeyColumnSpec{{Type: record.TypeInt, NullsFirst: true}}
				k, err := record.EncodeKey(nil, spec, []record.Value{record.IntValue(7)})
				if err != nil {
					return err
				}
				return idx.Insert(ctx, rw, k, false, 42, []byte("inc"))
			}
			tbl, err := CreateTable(ctx, rw)
			if err != nil {
				return err
			}
			root = tbl.Root
			return tbl.Insert(ctx, rw, 7, []byte("hello-world"))
		}); err != nil {
			f.Fatalf("seed setup: %v", err)
		}
		var out []byte
		if err := p.View(ctx, func(rtx *pager.ReadTx) error {
			v, err := rtx.ReadPage(ctx, root)
			if err != nil {
				return err
			}
			defer v.Release()
			hdr := v.TypeHeader()
			pay := v.Payload()
			out = make([]byte, len(hdr)+len(pay))
			copy(out, hdr)
			copy(out[len(hdr):], pay)
			return nil
		}); err != nil {
			f.Fatalf("seed read: %v", err)
		}
		return out
	}

	tblSeed := extractSeed(false)
	idxSeed := extractSeed(true)
	f.Add(tblSeed, uint8(0), int64(7))
	f.Add(idxSeed, uint8(2), int64(7))
	f.Add(tblSeed[:min(len(tblSeed), 16)], uint8(1), int64(0))
	f.Add([]byte{}, uint8(3), int64(-1))
	f.Add(make([]byte, 64), uint8(0), int64(1))

	f.Fuzz(func(t *testing.T, raw []byte, mode uint8, key int64) {
		ctx := t.Context()
		p := openMemPager(t, false, 0)
		defer func() { _ = p.Close() }()

		isIndex := mode&2 != 0
		var kind page.Kind
		switch mode & 3 {
		case 0:
			kind = page.KindTableLeaf
		case 1:
			kind = page.KindTableInterior
		case 2:
			kind = page.KindIndexLeaf
		case 3:
			kind = page.KindIndexInterior
		}

		var (
			tbl Table
			idx Index
		)
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			var root page.ID
			if isIndex {
				var err error
				idx, err = CreateIndex(ctx, rw, mode&4 != 0)
				if err != nil {
					return err
				}
				root = idx.Root
			} else {
				var err error
				tbl, err = CreateTable(ctx, rw)
				if err != nil {
					return err
				}
				root = tbl.Root
			}
			w, err := rw.WritePage(ctx, root)
			if err != nil {
				return err
			}
			if err := w.SetKind(kind); err != nil {
				w.Release()
				return err
			}
			hdr := w.TypeHeader()
			pay := w.Payload()
			clear(hdr)
			clear(pay)
			if len(raw) > 0 {
				nHdr := copy(hdr, raw)
				if nHdr < len(raw) {
					copy(pay, raw[nHdr:])
				}
			}
			w.Release()
			return nil
		}); err != nil {
			t.Fatalf("setup corrupt root: %v", err)
		}

		if err := p.View(ctx, func(rtx *pager.ReadTx) error {
			const maxScanSteps = 512
			if isIndex {
				var keyBuf [8]byte
				binary.BigEndian.PutUint64(keyBuf[:], uint64(key))
				_, _, _, _ = idx.LookupUnique(ctx, rtx, keyBuf[:])
				if cur, cerr := idx.OpenCursor(ctx, rtx); cerr == nil {
					ok, serr := cur.First(ctx)
					steps := 0
					for serr == nil && ok {
						steps++
						if steps > maxScanSteps {
							_ = cur.Close()
							t.Fatalf("index cursor exceeded %d steps on corrupt page", maxScanSteps)
						}
						_, _ = cur.Include(ctx)
						ok, serr = cur.Next(ctx)
					}
					_ = cur.Close()
				}
				_, _, _ = Verify(ctx, rtx, idx.Root, VerifyOptions{ExpectedKind: page.KindIndexLeaf})
			} else {
				_, _, _ = tbl.GetInto(ctx, rtx, key, nil)
				if cur, cerr := tbl.OpenCursor(ctx, rtx); cerr == nil {
					ok, serr := cur.First(ctx)
					steps := 0
					for serr == nil && ok {
						steps++
						if steps > maxScanSteps {
							_ = cur.Close()
							t.Fatalf("table cursor exceeded %d steps on corrupt page", maxScanSteps)
						}
						_, _ = cur.Value(ctx)
						ok, serr = cur.Next(ctx)
					}
					_ = cur.Close()
				}
				_, _, _ = Verify(ctx, rtx, tbl.Root, VerifyOptions{ExpectedKind: page.KindTableLeaf})
			}
			if pinned := rtx.PinnedCount(); pinned != 0 {
				t.Fatalf("pin leak after corrupt page operations: %d", pinned)
			}
			return nil
		}); err != nil {
			t.Fatalf("View: %v", err)
		}
	})
}
