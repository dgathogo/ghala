package index

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// sentinelIndexErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelIndexErr(err error) bool {
	return err == nil ||
		errors.Is(err, page.ErrInvalidPageSize) ||
		errors.Is(err, page.ErrInvalidPageType) ||
		errors.Is(err, page.ErrInvalidSlotIndex) ||
		errors.Is(err, page.ErrSlotDeleted) ||
		errors.Is(err, page.ErrRowTooLarge) ||
		errors.Is(err, page.ErrCorruptedPage) ||
		errors.Is(err, ErrWrongNodeType) ||
		errors.Is(err, page.ErrInvalidRowIDSize)
}

// seedLeafPage builds a valid B-Tree leaf page with n entries for fuzz seeds.
func seedLeafPage(t testing.TB, n int) []byte {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := range n {
		key := []byte{byte(i >> 8), byte(i)}
		if _, err := bp.InsertLeaf(key, page.NewRowID(page.ID(i), uint16(i))); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, page.PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

// seedInteriorPage builds a valid B-Tree interior page with n child separators.
func seedInteriorPage(t testing.TB, n int) []byte {
	bp := NewBTreePage(page.PageTypeBTreeInterior)
	for i := range n {
		key := []byte{byte(i >> 8), byte(i)}
		if _, err := bp.InsertInterior(key, page.ID(10+i)); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, page.PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

// FuzzBTreeDecode decodes arbitrary buffers as B-Tree pages (leaf and interior)
// and probes lookups. Contract: decode + binary-search + GetEntry on hostile
// slot data must return entries or sentinel errors — never panic.
func FuzzBTreeDecode(f *testing.F) {
	validLeaf := seedLeafPage(f, 8)
	validInternal := seedInteriorPage(f, 8)
	f.Add(validLeaf)
	f.Add(validInternal)

	shifted := make([]byte, page.PageSize)
	copy(shifted[page.SlottedHeaderSize:], validLeaf[page.SlottedHeaderSize:page.SlottedHeaderSize+64])
	f.Add(shifted)

	f.Add(make([]byte, page.PageSize))

	f.Fuzz(func(t *testing.T, data []byte) {
		buf := make([]byte, page.PageSize)
		copy(buf, data)
		sp, err := page.WrapSlottedPage(buf)
		if err != nil {
			return
		}
		bp, err := WrapBTreePage(sp)
		if !sentinelIndexErr(err) {
			t.Fatalf("WrapBTreePage unexpected error: %v", err)
		}
		if err != nil {
			return
		}

		probe := []byte{0x00, 0x04}
		if bp.IsLeaf() {
			if _, _, err := bp.LookupLeaf(probe); !sentinelIndexErr(err) {
				t.Fatalf("LookupLeaf unexpected error: %v", err)
			}
		} else {
			if _, _, err := bp.LookupInterior(probe); !sentinelIndexErr(err) {
				t.Fatalf("LookupInterior unexpected error: %v", err)
			}
		}
		for i := uint16(0); i < bp.Count() && i < 64; i++ {
			if _, _, err := bp.GetEntry(i); !sentinelIndexErr(err) {
				t.Fatalf("GetEntry(%d) unexpected error: %v", i, err)
			}
		}
	})
}

type btreeModelEntry struct {
	key []byte
	rid page.RowID
}

func makeFuzzBTreeKey(bucket uint8, seq uint16) []byte {
	// 128-byte keys fill an 8 KiB B+Tree page after ~55 entries so bursts
	// rapidly exercise leaf splits, interior splits, and multi-level descent.
	k := make([]byte, 128)
	k[0] = bucket % 32
	k[1] = byte(seq >> 8)
	k[2] = byte(seq)
	for i := 3; i < len(k); i++ {
		k[i] = byte(int(bucket) + i)
	}
	return k
}

func ridSetFromSlice(rids []page.RowID) map[page.RowID]struct{} {
	out := make(map[page.RowID]struct{}, len(rids))
	for _, r := range rids {
		out[r] = struct{}{}
	}
	return out
}

func verifyBTreeModel(t *testing.T, tree *Tree, model []btreeModelEntry) {
	t.Helper()
	if got := tree.Count(); got != len(model) {
		t.Fatalf("Count() = %d, model %d", got, len(model))
	}
	allGot, err := tree.LookupRange(nil, nil, true, true)
	if err != nil {
		t.Fatalf("LookupRange(nil, nil): %v", err)
	}
	allWant := make(map[page.RowID]struct{}, len(model))
	for _, e := range model {
		allWant[e.rid] = struct{}{}
	}
	if !maps.Equal(ridSetFromSlice(allGot), allWant) {
		t.Fatalf("full range mismatch: got %d entries, want %d", len(allGot), len(allWant))
	}
}

// FuzzBTreeOps drives random Insert, DeleteEntry, Delete, LookupAll,
// LookupRange, FirstAtOrAfter, LastAtOrBefore, and persist/LoadTree reload
// sequences against a multi-level Tree and checks exact agreement with a
// reference model slice.
func FuzzBTreeOps(f *testing.F) {
	// Seeds exercising inserts, multi-page splits, range scans, deletes, and reloads.
	f.Add([]byte{5, 0, 15, 5, 1, 15, 5, 2, 15, 5, 3, 15, 6, 0, 0, 3, 0, 2, 4, 1, 0})
	f.Add([]byte{0, 0, 0, 0, 0, 1, 1, 0, 0, 2, 0, 0, 3, 0, 0, 6, 0, 0})
	f.Add(bytes.Repeat([]byte{5, 7, 15, 6, 0, 0, 3, 5, 9, 2, 7, 0}, 6))

	f.Fuzz(func(t *testing.T, ops []byte) {
		nextPageID := uint32(10)
		alloc := func() (uint32, error) {
			id := nextPageID
			nextPageID++
			return id, nil
		}
		disk := make(map[uint32][]byte)
		readDisk := func(pid uint32, dst []byte) error {
			src, ok := disk[pid]
			if !ok {
				return errors.New("page not found")
			}
			copy(dst, src)
			return nil
		}

		tree := NewTree(1, alloc)
		var model []btreeModelEntry
		var ridSeq uint32 = 1
		nextRID := func() page.RowID {
			ridSeq++
			return page.NewRowID(page.ID(ridSeq>>12+1), uint16(ridSeq&0x0FFF))
		}

		for i := 0; i+2 < len(ops); i += 3 {
			op, a1, a2 := ops[i], ops[i+1], ops[i+2]
			switch op % 7 {
			case 0: // Insert single entry
				k := makeFuzzBTreeKey(a1, uint16(a2%4))
				rid := nextRID()
				if err := tree.Insert(k, rid); err != nil {
					t.Fatalf("Insert: %v", err)
				}
				model = append(model, btreeModelEntry{key: k, rid: rid})

			case 1: // DeleteEntry (existing entry or miss)
				if len(model) > 0 && a2&1 == 0 {
					idx := int(a1) % len(model)
					target := model[idx]
					if err := tree.DeleteEntry(target.key, target.rid); err != nil {
						t.Fatalf("DeleteEntry(live): %v", err)
					}
					model = append(model[:idx], model[idx+1:]...)
				} else {
					k := makeFuzzBTreeKey(a1, uint16(a2%4))
					bogus := page.NewRowID(page.ID(0xFFFF), 0xFFFF)
					if err := tree.DeleteEntry(k, bogus); err != nil {
						t.Fatalf("DeleteEntry(miss): %v", err)
					}
				}

			case 2: // Delete by key (valid deterministic removal when at most 1 entry shares key)
				k := makeFuzzBTreeKey(a1, uint16(a2%4))
				matchCount := 0
				for _, e := range model {
					if bytes.Equal(e.key, k) {
						matchCount++
					}
				}
				if matchCount > 1 {
					// Tree.Delete removes one entry per page matching the key;
					// surgical duplicate removal uses DeleteEntry instead.
					continue
				}
				if err := tree.Delete(k); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if matchCount == 1 {
					kept := model[:0]
					for _, e := range model {
						if !bytes.Equal(e.key, k) {
							kept = append(kept, e)
						}
					}
					model = kept
				}

			case 3: // LookupAll + LookupRange
				lo := makeFuzzBTreeKey(a1, 0)
				hi := makeFuzzBTreeKey(a2, 3)
				inclLo := (op & 0x10) != 0
				inclHi := (op & 0x20) != 0

				gotEq, err := tree.LookupAll(lo)
				if err != nil {
					t.Fatalf("LookupAll: %v", err)
				}
				wantEq := make(map[page.RowID]struct{})
				for _, e := range model {
					if bytes.Equal(e.key, lo) {
						wantEq[e.rid] = struct{}{}
					}
				}
				if !maps.Equal(ridSetFromSlice(gotEq), wantEq) {
					t.Fatalf("LookupAll mismatch: got=%d want=%d", len(gotEq), len(wantEq))
				}

				var loArg, hiArg []byte
				if (op & 0x40) == 0 {
					loArg = lo
				}
				if (op & 0x80) == 0 {
					hiArg = hi
				}
				gotRng, err := tree.LookupRange(loArg, hiArg, inclLo, inclHi)
				if err != nil {
					t.Fatalf("LookupRange: %v", err)
				}
				wantRng := make(map[page.RowID]struct{})
				for _, e := range model {
					if loArg != nil {
						c := bytes.Compare(e.key, loArg)
						if c < 0 || (!inclLo && c == 0) {
							continue
						}
					}
					if hiArg != nil {
						c := bytes.Compare(e.key, hiArg)
						if c > 0 || (!inclHi && c == 0) {
							continue
						}
					}
					wantRng[e.rid] = struct{}{}
				}
				if !maps.Equal(ridSetFromSlice(gotRng), wantRng) {
					t.Fatalf("LookupRange mismatch: got=%d want=%d", len(gotRng), len(wantRng))
				}

			case 4: // FirstAtOrAfter & LastAtOrBefore
				probe := makeFuzzBTreeKey(a1, uint16(a2%4))
				gotGe, foundGe, err := tree.FirstAtOrAfter(probe)
				if err != nil {
					t.Fatalf("FirstAtOrAfter: %v", err)
				}
				var wantGe []byte
				for _, e := range model {
					if bytes.Compare(e.key, probe) >= 0 && (wantGe == nil || bytes.Compare(e.key, wantGe) < 0) {
						wantGe = e.key
					}
				}
				if foundGe != (wantGe != nil) || (foundGe && !bytes.Equal(gotGe, wantGe)) {
					t.Fatalf("FirstAtOrAfter: found=%v (want %v)", foundGe, wantGe != nil)
				}

				gotLe, foundLe, err := tree.LastAtOrBefore(probe)
				if err != nil {
					t.Fatalf("LastAtOrBefore: %v", err)
				}
				var wantLe []byte
				for _, e := range model {
					if bytes.Compare(e.key, probe) <= 0 && (wantLe == nil || bytes.Compare(e.key, wantLe) > 0) {
						wantLe = e.key
					}
				}
				if foundLe != (wantLe != nil) || (foundLe && !bytes.Equal(gotLe, wantLe)) {
					t.Fatalf("LastAtOrBefore: found=%v (want %v)", foundLe, wantLe != nil)
				}

			case 5: // Burst insert to force rapid multi-level splits
				count := 1 + int(a2&0x1F)
				for j := range count {
					k := makeFuzzBTreeKey(a1+byte(j), uint16(j))
					rid := nextRID()
					if err := tree.Insert(k, rid); err != nil {
						t.Fatalf("burst Insert: %v", err)
					}
					model = append(model, btreeModelEntry{key: k, rid: rid})
				}

			case 6: // Persist every tree page via Flush & reload via LoadTree
				if err := tree.Flush(func(pid uint32, buf []byte) error {
					cp := make([]byte, page.PageSize)
					copy(cp, buf)
					disk[pid] = cp
					return nil
				}); err != nil {
					t.Fatalf("Flush: %v", err)
				}
				reloaded, err := LoadTree(tree.HeadID(), readDisk, alloc)
				if err != nil {
					t.Fatalf("LoadTree: %v", err)
				}
				tree = reloaded
			}
		}

		verifyBTreeModel(t, tree, model)
	})
}

// FuzzIndexKeyOrder verifies lossless EncodeIndexKey/DecodeIndexKey round-trips,
// order-preserving byte comparisons across scalar types, -0.0 normalization,
// and composite key + prefix-bounds ordering.
func FuzzIndexKeyOrder(f *testing.F) {
	f.Add(int64(-10), int64(20), math.Float64bits(-1.5), math.Float64bits(2.5), "alpha", "beta", uint8(0))
	f.Add(
		int64(math.MinInt64),
		int64(math.MaxInt64),
		math.Float64bits(math.Copysign(0, -1)),
		math.Float64bits(0.0),
		"",
		"\x00a",
		uint8(3),
	)
	f.Add(
		int64(0),
		int64(0),
		math.Float64bits(math.Inf(-1)),
		math.Float64bits(math.Inf(1)),
		"a\x00b",
		"a\x00c",
		uint8(7),
	)

	f.Fuzz(func(t *testing.T, i1, i2 int64, u1, u2 uint64, s1, s2 string, flags uint8) {
		f1, f2 := math.Float64frombits(u1), math.Float64frombits(u2)

		assertScalar := func(meta KeyMeta, a, b any, wantCmp int, eqCheck func(a, b any) bool) {
			ka, okA, err := EncodeIndexKey(meta, a)
			if err != nil || !okA {
				t.Fatalf("EncodeIndexKey(%v): ok=%v err=%v", meta.TypeID, okA, err)
			}
			kb, okB, err := EncodeIndexKey(meta, b)
			if err != nil || !okB {
				t.Fatalf("EncodeIndexKey(%v): ok=%v err=%v", meta.TypeID, okB, err)
			}
			da, err := DecodeIndexKey(meta, ka)
			if err != nil {
				t.Fatalf("DecodeIndexKey(%v): %v", meta.TypeID, err)
			}
			if !eqCheck(da, a) {
				t.Fatalf("round-trip(%v): got %#v want %#v", meta.TypeID, da, a)
			}
			if gotCmp := bytes.Compare(ka, kb); gotCmp != wantCmp {
				t.Fatalf("order(%v, %#v vs %#v): got cmp=%d want=%d", meta.TypeID, a, b, gotCmp, wantCmp)
			}
		}

		// 1. Int64
		assertScalar(KeyMeta{TypeID: encoding.TypeInt}, i1, i2, cmp.Compare(i1, i2),
			func(a, b any) bool { return a.(int64) == b.(int64) })

		// 2. Float64 (non-NaN comparisons and -0.0/+0.0 canonical equality)
		if !math.IsNaN(f1) && !math.IsNaN(f2) {
			assertScalar(KeyMeta{TypeID: encoding.TypeDouble}, f1, f2, cmp.Compare(f1, f2),
				func(a, b any) bool { return a.(float64) == b.(float64) })
		} else {
			knan, ok, err := EncodeIndexKey(KeyMeta{TypeID: encoding.TypeDouble}, math.NaN())
			if err != nil || !ok {
				t.Fatalf("EncodeIndexKey(NaN): ok=%v err=%v", ok, err)
			}
			dec, err := DecodeIndexKey(KeyMeta{TypeID: encoding.TypeDouble}, knan)
			if err != nil || !math.IsNaN(dec.(float64)) {
				t.Fatalf("DecodeIndexKey(NaN): dec=%v err=%v", dec, err)
			}
		}

		// 3. Boolean
		b1, b2 := (flags&1) != 0, (flags&2) != 0
		cmpBool := 0
		if b1 != b2 {
			if !b1 {
				cmpBool = -1
			} else {
				cmpBool = 1
			}
		}
		assertScalar(KeyMeta{TypeID: encoding.TypeBoolean}, b1, b2, cmpBool,
			func(a, b any) bool { return a.(bool) == b.(bool) })

		// 4. Varchar
		assertScalar(KeyMeta{TypeID: encoding.TypeVarchar}, s1, s2, cmp.Compare(s1, s2),
			func(a, b any) bool { return a.(string) == b.(string) })

		// 5. Date, TimeOfDay, TimestampTZ, UUID
		d1, d2 := encoding.Date{Days: int32(i1)}, encoding.Date{Days: int32(i2)}
		assertScalar(KeyMeta{TypeID: encoding.TypeDate}, d1, d2, cmp.Compare(d1.Days, d2.Days),
			func(a, b any) bool { return a.(encoding.Date) == b.(encoding.Date) })

		const dayNs = 86_400_000_000_000
		tod1 := encoding.TimeOfDay{Nanos: int64(u1 % dayNs)}
		tod2 := encoding.TimeOfDay{Nanos: int64(u2 % dayNs)}
		assertScalar(KeyMeta{TypeID: encoding.TypeTime}, tod1, tod2, cmp.Compare(tod1.Nanos, tod2.Nanos),
			func(a, b any) bool { return a.(encoding.TimeOfDay) == b.(encoding.TimeOfDay) })

		ts1, ts2 := encoding.TimestampTZ{Nanos: i1}, encoding.TimestampTZ{Nanos: i2}
		assertScalar(KeyMeta{TypeID: encoding.TypeTimestampTZ}, ts1, ts2, cmp.Compare(ts1.Nanos, ts2.Nanos),
			func(a, b any) bool { return a.(encoding.TimestampTZ) == b.(encoding.TimestampTZ) })

		var id1, id2 encoding.UUID
		binary.BigEndian.PutUint64(id1[:8], uint64(i1))
		binary.BigEndian.PutUint64(id1[8:], u1)
		binary.BigEndian.PutUint64(id2[:8], uint64(i2))
		binary.BigEndian.PutUint64(id2[8:], u2)
		assertScalar(KeyMeta{TypeID: encoding.TypeUUID}, id1, id2, bytes.Compare(id1[:], id2[:]),
			func(a, b any) bool { return a.(encoding.UUID) == b.(encoding.UUID) })

		// 6. Composite (Varchar, Int) round-trip (including NULLs & escaping) and
		// prefix-bounds inclusion/exclusion.
		compMetas := []KeyMeta{{TypeID: encoding.TypeVarchar}, {TypeID: encoding.TypeInt}}
		var cVal1 any = s1
		var cVal2 any = i1
		if flags&4 != 0 {
			cVal1 = nil
		}
		if flags&8 != 0 {
			cVal2 = nil
		}
		compKey, allOK, err := EncodeCompositeIndexKey(compMetas, []any{cVal1, cVal2})
		if err != nil {
			t.Fatalf("EncodeCompositeIndexKey: %v", err)
		}
		if gotOK := (cVal1 != nil && cVal2 != nil); allOK != gotOK {
			t.Fatalf("EncodeCompositeIndexKey ok=%v want=%v", allOK, gotOK)
		}
		decVals, _, err := DecodeCompositeComponentsInto(nil, compMetas, compKey, nil)
		if err != nil || len(decVals) != 2 {
			t.Fatalf("DecodeCompositeComponentsInto: len=%d err=%v", len(decVals), err)
		}
		if decVals[0] != cVal1 || decVals[1] != cVal2 {
			t.Fatalf("composite round-trip: got=%v want=[%v %v]", decVals, cVal1, cVal2)
		}
		if cVal1 != nil {
			leadKey, _, _ := EncodeIndexKey(compMetas[0], cVal1)
			lo, hi := CompositePrefixBounds(leadKey)
			inBounds := bytes.Compare(compKey, lo) >= 0 && bytes.Compare(compKey, hi) < 0
			if !inBounds {
				t.Fatalf("composite key %x not within prefix bounds [%x, %x)", compKey, lo, hi)
			}
		}
	})
}
