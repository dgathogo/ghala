package record

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs/simvfs"
)

func openTestPager(t *testing.T, encrypted bool, reserve uint16, cacheBytes int64) *pager.Pager {
	t.Helper()
	fs, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 4096})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	opts := pager.Options{
		FS:             fs,
		CacheSizeBytes: cacheBytes,
	}
	if encrypted {
		key := make([]byte, 32)
		for i := range key {
			key[i] = byte(i + 1)
		}
		opts.EncryptionKey = key
		opts.ReservedBytes = reserve
	}
	p, err := pager.Open(t.Context(), "test.db", opts)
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

// mockPageReader checks pre-allocation guards without allocating a huge database.
type mockPageReader struct {
	usableSize int
	totalPages uint32
	sb         page.SuperblockMeta
	readFn     func(ctx context.Context, id page.ID) (pager.PageView, error)
}

func (m *mockPageReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	if m.readFn != nil {
		return m.readFn(ctx, id)
	}
	return pager.PageView{}, pager.ErrInvalidPageID
}

func (m *mockPageReader) UsableSize() int                 { return m.usableSize }
func (m *mockPageReader) TotalPages() uint32              { return m.totalPages }
func (m *mockPageReader) Superblock() page.SuperblockMeta { return m.sb }

// failAfterAllocRW wraps a pager.PageReadWriter to fail on the nth AllocPage call.
type failAfterAllocRW struct {
	pager.PageReadWriter
	failAt int
	allocs int
	err    error
}

func (f *failAfterAllocRW) AllocPage(ctx context.Context, kind page.Kind) (pager.WritablePage, error) {
	f.allocs++
	if f.allocs == f.failAt {
		return pager.WritablePage{}, f.err
	}
	return f.PageReadWriter.AllocPage(ctx, kind)
}

func deterministicBytes(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*131 + int(seed)*17 + i>>8) & 0xff)
	}
	return b
}

func TestTOASTRoundTripPlainAndEncrypted(t *testing.T) {
	configs := []struct {
		name      string
		encrypted bool
		reserve   uint16
		wantChunk int
	}{
		{name: "plaintext_8192", encrypted: false, reserve: 0, wantChunk: 8160},
		{name: "encrypted_28", encrypted: true, reserve: 28, wantChunk: 8132},
		{name: "encrypted_256", encrypted: true, reserve: 256, wantChunk: 7904},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			ctx := t.Context()
			// Use MinCacheFrames (16 frames = 128 KiB) to prove multi-chunk chains > 16 pages
			// release every pin before advancing.
			p := openTestPager(t, cfg.encrypted, cfg.reserve, int64(pager.MinCacheFrames*page.PageSize))

			sizes := []int{
				1,
				cfg.wantChunk,
				cfg.wantChunk + 1,
				18*cfg.wantChunk + 123, // > 16 frames
			}

			var ptrs []ToastPointer
			var payloads [][]byte

			tx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite: %v", err)
			}
			if tx.UsableSize() != page.EnvelopeSize+cfg.wantChunk {
				t.Fatalf("UsableSize = %d, want %d", tx.UsableSize(), page.EnvelopeSize+cfg.wantChunk)
			}
			for i, sz := range sizes {
				raw := deterministicBytes(sz, byte(i+1))
				ptr, err := WriteToast(ctx, tx, raw, 0)
				if err != nil {
					t.Fatalf("WriteToast(%d): %v", sz, err)
				}
				if tx.PinnedCount() != 0 {
					t.Fatalf("PinnedCount after WriteToast(%d) = %d, want 0", sz, tx.PinnedCount())
				}
				wantChunks := uint32((sz + cfg.wantChunk - 1) / cfg.wantChunk)
				if ptr.TotalByteLen != uint32(sz) || ptr.ChunkCount != wantChunks {
					t.Fatalf("ptr = %+v, want len=%d chunks=%d", ptr, sz, wantChunks)
				}
				ptrs = append(ptrs, ptr)
				payloads = append(payloads, raw)
			}

			// Verify tail zeroing and TypeHeader wire format on the last chunk of the multi-chunk chain.
			lastPtr := ptrs[len(ptrs)-1]
			currID := lastPtr.FirstPageID
			for seq := range lastPtr.ChunkCount {
				v, err := tx.ReadPage(ctx, currID)
				if err != nil {
					t.Fatalf("ReadPage(%d): %v", currID, err)
				}
				if v.Kind() != page.KindOverflow || v.Flags() != 0 {
					v.Release()
					t.Fatalf("page %d kind=%d flags=%d", currID, v.Kind(), v.Flags())
				}
				th := v.TypeHeader()
				nextID := page.ID(binary.LittleEndian.Uint32(th[0:4]))
				chunkBytes := int(binary.LittleEndian.Uint16(th[4:6]))
				r1 := binary.LittleEndian.Uint16(th[6:8])
				chainSeq := binary.LittleEndian.Uint32(th[8:12])
				r2 := binary.LittleEndian.Uint32(th[12:16])
				if r1 != 0 || r2 != 0 || chainSeq != seq {
					v.Release()
					t.Fatalf("seq %d header (%d,%d,%d)", seq, r1, r2, chainSeq)
				}
				pl := v.Payload()
				if seq == lastPtr.ChunkCount-1 {
					if nextID != 0 {
						v.Release()
						t.Fatalf("tail nextID = %d, want 0", nextID)
					}
					for idx := chunkBytes; idx < len(pl); idx++ {
						if pl[idx] != 0 {
							v.Release()
							t.Fatalf("tail non-zero byte at %d: %#x", idx, pl[idx])
						}
					}
				}
				v.Release()
				currID = nextID
			}

			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("Commit: %v", err)
			}

			// Read back and verify via ReadTx.
			rtx, err := p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead: %v", err)
			}
			for i, ptr := range ptrs {
				got, err := ReadToast(ctx, rtx, ptr, 0)
				if err != nil {
					t.Fatalf("ReadToast(%d): %v", i, err)
				}
				if rtx.PinnedCount() != 0 {
					t.Fatalf("PinnedCount after ReadToast = %d", rtx.PinnedCount())
				}
				if !bytes.Equal(got, payloads[i]) {
					t.Fatalf("ReadToast(%d) payload mismatch", i)
				}
				visited, err := VerifyToast(ctx, rtx, ptr, 0)
				if err != nil {
					t.Fatalf("VerifyToast(%d): %v", i, err)
				}
				if len(visited) != int(ptr.ChunkCount) {
					t.Fatalf("VerifyToast(%d) visited=%d, want %d", i, len(visited), ptr.ChunkCount)
				}
			}
			if err := rtx.Close(); err != nil {
				t.Fatalf("rtx.Close: %v", err)
			}

			// Free all chains and verify freelist accounting.
			tx2, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite 2: %v", err)
			}
			for i, ptr := range ptrs {
				if err := FreeToast(ctx, tx2, ptr); err != nil {
					t.Fatalf("FreeToast(%d): %v", i, err)
				}
				if tx2.PinnedCount() != 0 {
					t.Fatalf("PinnedCount after FreeToast = %d", tx2.PinnedCount())
				}
			}
			if err := tx2.Commit(ctx); err != nil {
				t.Fatalf("Commit 2: %v", err)
			}
			rtx2, err := p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead 2: %v", err)
			}
			if _, err := p.VerifyFreeList(ctx, rtx2); err != nil {
				_ = rtx2.Close()
				t.Fatalf("VerifyFreeList: %v", err)
			}
			_ = rtx2.Close()
		})
	}
}

func TestTOASTPreAllocationAndParameterGuards(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := WriteToast(ctx, tx, nil, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WriteToast empty = %v, want ErrInvalidArgument", err)
	}
	if _, err := WriteToast(ctx, nil, []byte("x"), 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WriteToast nil rw = %v, want ErrInvalidArgument", err)
	}
	if _, err := WriteToast(ctx, tx, []byte("hello"), 4); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("WriteToast = %v, want ErrValueTooLarge", err)
	}
	_, err = WriteToast(ctx, tx, []byte("hello"), MaxAllowedValueBytes+1)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("WriteToast > MaxAllowed = %v, want ErrInvalidArgument", err)
	}
	_ = tx.Rollback()

	// Pre-allocation guard on tiny DB: 300 MiB pointer must fail BEFORE allocating!
	tinyReader := &mockPageReader{
		usableSize: 8192,
		totalPages: 100000,
		sb:         page.SuperblockMeta{SchemaRootPageID: 1},
		readFn: func(context.Context, page.ID) (pager.PageView, error) {
			t.Fatal("ReadPage should not be called when pre-allocation check rejects")
			return pager.PageView{}, nil
		},
	}
	oversizePtr := ToastPointer{
		FirstPageID:  2,
		TotalByteLen: 300 * 1024 * 1024,
		ChunkCount:   40000,
		PlainCRC32C:  123,
	}
	if _, err := ReadToast(ctx, tinyReader, oversizePtr, 0); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("ReadToast 300MiB = %v, want ErrValueTooLarge", err)
	}
	if _, err := VerifyToast(ctx, tinyReader, oversizePtr, 0); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("VerifyToast 300MiB = %v, want ErrValueTooLarge", err)
	}
	if _, err := ReadToast(ctx, tinyReader, ToastPointer{
		FirstPageID:  2,
		TotalByteLen: 100,
		ChunkCount:   1,
	}, 50); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("ReadToast > custom max = %v, want ErrValueTooLarge", err)
	}

	// SchemaRootPageID, ChunkCount >= TotalPages, FirstPageID >= TotalPages, encrypted maxChunk mismatch.
	corruptCases := []struct {
		name string
		r    pager.PageReader
		ptr  ToastPointer
	}{
		{
			name: "first_is_schema_root",
			r:    tinyReader,
			ptr:  ToastPointer{FirstPageID: 1, TotalByteLen: 10, ChunkCount: 1},
		},
		{
			name: "first_oob",
			r:    tinyReader,
			ptr:  ToastPointer{FirstPageID: 100000, TotalByteLen: 10, ChunkCount: 1},
		},
		{
			name: "chunk_count_ge_total_pages",
			r:    tinyReader,
			ptr:  ToastPointer{FirstPageID: 2, TotalByteLen: 200000, ChunkCount: 100000},
		},
		{
			name: "encrypted_chunk_capacity_exceeded",
			r: &mockPageReader{
				usableSize: 7936,
				totalPages: 100,
				sb:         page.SuperblockMeta{SchemaRootPageID: 1},
			},
			ptr: ToastPointer{FirstPageID: 2, TotalByteLen: 8160, ChunkCount: 1},
		},
	}
	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadToast(ctx, tc.r, tc.ptr, 0); !errors.Is(err, ErrCorruptToast) {
				t.Fatalf("ReadToast(%s) = %v, want ErrCorruptToast", tc.name, err)
			}
			if _, err := VerifyToast(ctx, tc.r, tc.ptr, 0); !errors.Is(err, ErrCorruptToast) {
				t.Fatalf("VerifyToast(%s) = %v, want ErrCorruptToast", tc.name, err)
			}
		})
	}

	// Nil and invalid UsableSize checks, plus wrapToastPageError on ReadPage corruption.
	corruptReader := &mockPageReader{
		usableSize: 8192,
		totalPages: 10,
		readFn: func(context.Context, page.ID) (pager.PageView, error) {
			return pager.PageView{}, page.ErrCorruptPage
		},
	}
	if _, err := ReadToast(
		ctx,
		corruptReader,
		ToastPointer{FirstPageID: 2, TotalByteLen: 10, ChunkCount: 1},
		0,
	); !errors.Is(
		err,
		ErrCorruptToast,
	) {
		t.Fatalf("ReadToast page.ErrCorruptPage = %v, want ErrCorruptToast", err)
	}
	if _, err := ReadToast(ctx, nil, oversizePtr, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ReadToast nil = %v", err)
	}
	if err := FreeToast(ctx, nil, oversizePtr); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("FreeToast nil = %v", err)
	}
	if _, err := VerifyToast(ctx, nil, oversizePtr, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("VerifyToast nil = %v", err)
	}
	badUsable := &mockPageReader{usableSize: 7900, totalPages: 100}
	if _, err := ReadToast(
		ctx,
		badUsable,
		ToastPointer{FirstPageID: 2, TotalByteLen: 10, ChunkCount: 1},
		0,
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("ReadToast badUsable = %v", err)
	}
}

func TestTOASTHostileChainCorruptionAndCleanup(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))

	// Write two 3-chunk chains A and B.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	// Reserve page 1 as fake SchemaRootPageID.
	rootW, err := tx.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		t.Fatalf("AllocPage root: %v", err)
	}
	rootID := rootW.ID()
	rootW.Release()
	if err := tx.SetSchemaMeta(ctx, rootID, 1); err != nil {
		t.Fatalf("SetSchemaMeta: %v", err)
	}

	dataA := deterministicBytes(2*8160+500, 1)
	dataB := deterministicBytes(2*8160+500, 2)
	ptrA, err := WriteToast(ctx, tx, dataA, 0)
	if err != nil {
		t.Fatalf("WriteToast A: %v", err)
	}
	ptrB, err := WriteToast(ctx, tx, dataB, 0)
	if err != nil {
		t.Fatalf("WriteToast B: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	pagesA, err := VerifyToast(ctx, rtx, ptrA, 0)
	if err != nil {
		t.Fatalf("VerifyToast A: %v", err)
	}
	pagesB, err := VerifyToast(ctx, rtx, ptrB, 0)
	if err != nil {
		t.Fatalf("VerifyToast B: %v", err)
	}
	_ = rtx.Close()

	// Check head truncation, bad CRC pointer, and write-time mid-chain failure cleanup.
	truncPtr := ptrA
	truncPtr.FirstPageID = pagesA[1]
	truncPtr.ChunkCount = 2
	rtx, err = p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := ReadToast(ctx, rtx, truncPtr, 0); !errors.Is(err, ErrCorruptToast) {
		t.Fatalf("head truncation = %v, want ErrCorruptToast", err)
	}
	if rtx.PinnedCount() != 0 {
		t.Fatalf("pin leak after head truncation: %d", rtx.PinnedCount())
	}
	_ = rtx.Close()

	// Helper to run isolated corruption mutations inside a WriteTx using Savepoint/RollbackTo.
	mutateAndExpectCorrupt := func(name string, ptr ToastPointer, mutate func(tx *pager.WriteTx)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				t.Fatalf("BeginWrite: %v", err)
			}
			defer func() { _ = wtx.Rollback() }()
			mutate(wtx)
			if _, err := ReadToast(ctx, wtx, ptr, 0); !errors.Is(err, ErrCorruptToast) {
				t.Fatalf("ReadToast = %v, want ErrCorruptToast", err)
			}
			if _, err := VerifyToast(ctx, wtx, ptr, 0); !errors.Is(err, ErrCorruptToast) {
				t.Fatalf("VerifyToast = %v, want ErrCorruptToast", err)
			}
			// FreeToast verification pass must reject without freeing pages!
			beforeFree := p.Stats().FreePagesPending + p.Stats().FreePagesAvailable
			if err := FreeToast(ctx, wtx, ptr); !errors.Is(err, ErrCorruptToast) {
				t.Fatalf("FreeToast = %v, want ErrCorruptToast", err)
			}
			afterFree := p.Stats().FreePagesPending + p.Stats().FreePagesAvailable
			if beforeFree != afterFree {
				t.Fatalf("FreeToast modified freelist on corrupt chain")
			}
			if wtx.PinnedCount() != 0 {
				t.Fatalf("pin leak: %d", wtx.PinnedCount())
			}
		})
	}

	mutateAndExpectCorrupt("wrong_kind", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		_ = w.SetKind(page.KindTableLeaf)
		w.Release()
	})
	mutateAndExpectCorrupt("nonzero_flags", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		w.SetFlags(1)
		w.Release()
	})
	mutateAndExpectCorrupt("nonzero_reserved1", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint16(w.TypeHeader()[6:8], 1)
		w.Release()
	})
	mutateAndExpectCorrupt("nonzero_reserved2", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint32(w.TypeHeader()[12:16], 99)
		w.Release()
	})
	mutateAndExpectCorrupt("chunk_bytes_zero", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint16(w.TypeHeader()[4:6], 0)
		w.Release()
	})
	mutateAndExpectCorrupt("chunk_bytes_gt_max", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint16(w.TypeHeader()[4:6], uint16(wtx.UsableSize()-page.EnvelopeSize+1))
		w.Release()
	})
	mutateAndExpectCorrupt("cycle_p1_to_p0", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[1])
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(pagesA[0]))
		w.Release()
	})
	mutateAndExpectCorrupt("wrong_chain_seq", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[1])
		binary.LittleEndian.PutUint32(w.TypeHeader()[8:12], 2)
		w.Release()
	})
	mutateAndExpectCorrupt("premature_zero_next", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], 0)
		w.Release()
	})
	mutateAndExpectCorrupt("tail_nonzero_next", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[2])
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(pagesA[0]))
		w.Release()
	})
	mutateAndExpectCorrupt("next_is_schema_root", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(rootID))
		w.Release()
	})
	mutateAndExpectCorrupt("cross_chain_splice_same_seq", ptrA, func(wtx *pager.WriteTx) {
		w, _ := wtx.WritePage(ctx, pagesA[0])
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(pagesB[1]))
		w.Release()
	})

	// Verify WriteToast cleans up partial pages when AllocPage fails mid-chain.
	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite cleanup test: %v", err)
	}
	errInjected := errors.New("injected alloc failure")
	faultRW := &failAfterAllocRW{PageReadWriter: wtx, failAt: 3, err: errInjected}
	if _, err := WriteToast(ctx, faultRW, deterministicBytes(4*8160, 9), 0); !errors.Is(err, errInjected) {
		t.Fatalf("WriteToast fault = %v, want errInjected", err)
	}
	if wtx.PinnedCount() != 0 {
		t.Fatalf("PinnedCount after WriteToast failure = %d", wtx.PinnedCount())
	}
	if err := wtx.Commit(ctx); err != nil {
		t.Fatalf("Commit after cleaned WriteToast failure: %v", err)
	}
	rtxFL, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead freelist: %v", err)
	}
	if _, err := p.VerifyFreeList(ctx, rtxFL); err != nil {
		_ = rtxFL.Close()
		t.Fatalf("VerifyFreeList after cleanup: %v", err)
	}
	_ = rtxFL.Close()
}

func TestEncodeAndDecodeRowWithTOAST(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, true, 256, int64(pager.MinCacheFrames*page.PageSize))

	structSchema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "bio", Type: TypeText, Nullable: false},
	})
	schema := mustSchema(t, []ColumnSpec{
		{Name: "k", Type: TypeInt, Nullable: false},
		{Name: "small_txt", Type: TypeText, Nullable: false},
		{Name: "big_txt", Type: TypeText, Nullable: false},
		{Name: "big_blob", Type: TypeBlob, Nullable: false},
		{Name: "doc", Type: TypeJSON, Nullable: false},
		{Name: "nested", Type: TypeStruct, Nullable: false, StructSchema: structSchema},
	})

	bigJSON, err := JSONTextValue([]byte(`{"payload":"` + string(bytes.Repeat([]byte("j"), 2500)) + `"}`))
	if err != nil {
		t.Fatalf("JSONTextValue: %v", err)
	}
	vals := []Value{
		IntValue(42),
		TextValue("short"),
		TextValue(string(bytes.Repeat([]byte("a"), 20000))),
		BlobValue(deterministicBytes(12000, 7)),
		bigJSON,
		StructValue([]Value{IntValue(7), TextValue(string(bytes.Repeat([]byte("s"), 4000)))}),
	}

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	rowBytes, ptrs, err := EncodeRowWithTOASTTo(ctx, tx, schema, vals, 1900, nil)
	if err != nil {
		t.Fatalf("EncodeRowWithTOASTTo: %v", err)
	}
	if len(ptrs) == 0 {
		t.Fatalf("expected TOAST pointers to be allocated")
	}
	if len(rowBytes) > 1900 {
		t.Fatalf("len(rowBytes) = %d > 1900", len(rowBytes))
	}
	// small_txt must stay inline while big columns including TypeStruct > 20B are TOASTed.
	rawCell, err := ProjectColumn(rowBytes, schema, 1)
	if err != nil || rawCell.IsToast {
		t.Fatalf("small_txt cell = %+v, err=%v", rawCell, err)
	}
	structCell, err := ProjectColumn(rowBytes, schema, 5)
	if err != nil || !structCell.IsToast {
		t.Fatalf("nested struct cell = %+v, err=%v (expected outer-row TOAST)", structCell, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	got, err := DecodeRowWithTOAST(ctx, rtx, rowBytes, schema, 0)
	if err != nil {
		t.Fatalf("DecodeRowWithTOAST: %v", err)
	}
	if got[0].Int64() != 42 || got[1].Text() != "short" || got[2].Text() != vals[2].Text() ||
		!bytes.Equal(got[3].Bytes(), vals[3].Bytes()) || !bytes.Equal(got[4].Bytes(), vals[4].Bytes()) {
		t.Fatalf("DecodeRowWithTOAST value mismatch")
	}
	if got[5].StructFields()[0].Int64() != 7 || got[5].StructFields()[1].Text() != vals[5].StructFields()[1].Text() {
		t.Fatalf("DecodeRowWithTOAST struct mismatch")
	}
	if rtx.PinnedCount() != 0 {
		t.Fatalf("pin leak: %d", rtx.PinnedCount())
	}
	_ = rtx.Close()

	// Inline all-12-types row below maxInlineBytes allocates 0 pointers.
	allSchema := mustSchema(t, []ColumnSpec{
		{Name: "b", Type: TypeBool, Nullable: true},
		{Name: "i0", Type: TypeInt},
		{Name: "i1", Type: TypeInt},
		{Name: "i2", Type: TypeInt},
		{Name: "i4", Type: TypeInt},
		{Name: "i8", Type: TypeInt},
		{Name: "f", Type: TypeFloat},
		{Name: "t", Type: TypeText},
		{Name: "bl", Type: TypeBlob},
		{Name: "d", Type: TypeDate},
		{Name: "tm", Type: TypeTime},
		{Name: "ts", Type: TypeTimestamp},
		{Name: "u", Type: TypeUUID},
		{Name: "e", Type: TypeEnum},
		{Name: "j", Type: TypeJSON},
		{Name: "st", Type: TypeStruct, StructSchema: structSchema},
	})
	tmVal, _ := TimeValue(123456789)
	tsVal, _ := TimestampValue(1700000000, 42)
	smallJSON, _ := JSONTextValue([]byte(`{"ok":true}`))
	allVals := []Value{
		NullValue(),
		IntValue(0),
		IntValue(5),
		IntValue(500),
		IntValue(500000),
		IntValue(1 << 40),
		FloatValue(1.25),
		TextValue("hi"),
		BlobValue([]byte{1, 2}),
		DateValue(10),
		tmVal,
		tsVal,
		UUIDValue([16]byte{1}),
		EnumValue(3),
		smallJSON,
		StructValue([]Value{IntValue(1), TextValue("ok")}),
	}
	txAll, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite all: %v", err)
	}
	inlineRow, inlinePtrs, err := EncodeRowWithTOASTTo(ctx, txAll, allSchema, allVals, 1900, nil)
	if err != nil || len(inlinePtrs) != 0 || len(inlineRow) == 0 {
		t.Fatalf("inline all-types err=%v ptrs=%d", err, len(inlinePtrs))
	}
	if err := txAll.Commit(ctx); err != nil {
		t.Fatalf("Commit all: %v", err)
	}

	// 2048-column row exceeding 65535 inline bytes must TOAST so uint16 EndOffsets hold.
	p2048 := openTestPager(t, false, 0, pager.DefaultCacheSizeBytes)
	cols2048 := make([]ColumnSpec, MaxColumns)
	vals2048 := make([]Value, MaxColumns)
	big2048Text := TextValue(string(bytes.Repeat([]byte{'x'}, 4000)))
	small2048Text := TextValue("0123456789")
	for i := range cols2048 {
		cols2048[i] = ColumnSpec{Name: "c", Type: TypeText, Nullable: false}
		if i < 20 {
			vals2048[i] = big2048Text
		} else {
			vals2048[i] = small2048Text
		}
	}
	schema2048 := mustSchema(t, cols2048)
	tx2, err := p2048.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 2048: %v", err)
	}
	row2048, ptrs2048, err := EncodeRowWithTOASTTo(ctx, tx2, schema2048, vals2048, MaxStructBytes, nil)
	if err != nil {
		t.Fatalf("EncodeRowWithTOASTTo 2048: %v", err)
	}
	if len(ptrs2048) == 0 || len(row2048) == 0 {
		t.Fatalf("expected 2048-col row to TOAST cleanly")
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit 2048: %v", err)
	}

	// Verify DetoastValue rejects corrupt UTF-8 / corrupt JSONB inside TOAST chains.
	txBad, err := p2048.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite bad detoast: %v", err)
	}
	badUTF8Ptr, err := WriteToast(ctx, txBad, []byte{0xff, 0xfe}, 0)
	if err != nil {
		t.Fatalf("WriteToast badUTF8: %v", err)
	}
	badJSONPtr, err := WriteToast(ctx, txBad, []byte{0x7f}, 0)
	if err != nil {
		t.Fatalf("WriteToast badJSON: %v", err)
	}
	if err := txBad.Commit(ctx); err != nil {
		t.Fatalf("Commit bad detoast: %v", err)
	}
	rtxBad, err := p2048.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead bad detoast: %v", err)
	}
	badUTF8Val, _ := ToastValue(TypeText, badUTF8Ptr)
	if _, err := DetoastValue(ctx, rtxBad, ColumnSpec{Type: TypeText}, badUTF8Val, 0); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("DetoastValue bad UTF8 = %v, want ErrInvalidUTF8", err)
	}
	badJSONVal, _ := ToastValue(TypeJSON, badJSONPtr)
	if _, err := DetoastValue(
		ctx,
		rtxBad,
		ColumnSpec{Type: TypeJSON},
		badJSONVal,
		0,
	); !errors.Is(
		err,
		ErrInvalidJSONB,
	) {
		t.Fatalf("DetoastValue bad JSONB = %v, want ErrInvalidJSONB", err)
	}
	_ = rtxBad.Close()

	// Failure mid-EncodeRowWithTOASTTo must free already allocated pointers and leave pre-existing ToastValue intact.
	prePtr := ptrs[0]
	preToastVal, err := ToastValue(TypeText, prePtr)
	if err != nil {
		t.Fatalf("ToastValue: %v", err)
	}
	tx3, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite 3: %v", err)
	}
	errMid := errors.New("mid-row alloc fail")
	faultRW := &failAfterAllocRW{PageReadWriter: tx3, failAt: 3, err: errMid}
	_, _, err = EncodeRowWithTOASTTo(ctx, faultRW, schema, []Value{
		IntValue(99),
		TextValue("ok"),
		preToastVal, // pre-existing must NOT be freed on failure
		BlobValue(deterministicBytes(18000, 3)),
		bigJSON,
		StructValue([]Value{IntValue(1), TextValue(string(bytes.Repeat([]byte("z"), 10000)))}),
	}, 1900, nil)
	if !errors.Is(err, errMid) {
		t.Fatalf("expected errMid, got %v", err)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatalf("Commit 3: %v", err)
	}
	rtx3, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead 3: %v", err)
	}
	if _, err := VerifyToast(ctx, rtx3, prePtr, 0); err != nil {
		_ = rtx3.Close()
		t.Fatalf("pre-existing ToastPointer was damaged on failure: %v", err)
	}
	if _, err := p.VerifyFreeList(ctx, rtx3); err != nil {
		_ = rtx3.Close()
		t.Fatalf("VerifyFreeList: %v", err)
	}
	_ = rtx3.Close()
}

func TestTOASTSWMRRace(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
	schema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "body", Type: TypeText, Nullable: false},
	})

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	wantText := string(bytes.Repeat([]byte("race-"), 5000))
	rowBytes, ptrs, err := EncodeRowWithTOASTTo(ctx, tx, schema, []Value{
		IntValue(1),
		TextValue(wantText),
	}, 1900, nil)
	if err != nil {
		t.Fatalf("EncodeRowWithTOASTTo: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 4 {
		wg.Go(func() {
			for range 5 {
				rtx, err := p.BeginRead()
				if err != nil {
					errs <- err
					return
				}
				vals, err := DecodeRowWithTOAST(ctx, rtx, rowBytes, schema, 0)
				if err == nil && vals[1].Text() != wantText {
					err = errors.New("text mismatch")
				}
				if err == nil {
					_, err = VerifyToast(ctx, rtx, ptrs[0], 0)
				}
				_ = rtx.Close()
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 3 {
			wtx, err := p.BeginWrite(ctx)
			if err != nil {
				errs <- err
				return
			}
			tmpPtr, err := WriteToast(ctx, wtx, deterministicBytes(20000, byte(i)), 0)
			if err != nil {
				_ = wtx.Rollback()
				errs <- err
				return
			}
			if err := FreeToast(ctx, wtx, tmpPtr); err != nil {
				_ = wtx.Rollback()
				errs <- err
				return
			}
			if err := wtx.Commit(ctx); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("SWMR race error: %v", err)
	}
}

func TestEncodeRowWithTOASTLimitToAndDetoastErrors(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, false, 0, int64(pager.MinCacheFrames*page.PageSize))
	structSchema := mustSchema(t, []ColumnSpec{
		{Name: "x", Type: TypeInt, Nullable: false},
		{Name: "msg", Type: TypeText, Nullable: false},
	})
	schema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "body", Type: TypeText, Nullable: true},
		{Name: "st", Type: TypeStruct, Nullable: true, StructSchema: structSchema},
	})

	tx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Limit smaller than payload rejects with ErrValueTooLarge.
	bigText := string(bytes.Repeat([]byte("a"), 2048))
	if _, _, err := EncodeRowWithTOASTLimitTo(
		ctx, tx, schema, []Value{IntValue(1), TextValue(bigText), NullValue()}, 1900, 1024, nil,
	); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("small maxValueBytes err = %v, want ErrValueTooLarge", err)
	}
	// Valid value under configured limit succeeds and round-trips.
	rowBytes, _, err := EncodeRowWithTOASTLimitTo(
		ctx, tx, schema, []Value{IntValue(1), TextValue(bigText), NullValue()}, 1900, 4096, nil,
	)
	if err != nil {
		t.Fatalf("sufficient maxValueBytes err = %v", err)
	}
	roundTrip, err := DecodeRowWithTOAST(ctx, tx, rowBytes, schema, 4096)
	if err != nil || roundTrip[1].Text() != bigText {
		t.Fatalf("DecodeRowWithTOAST round-trip failed: err=%v len=%d", err, len(roundTrip[1].Text()))
	}
	// Corrupt TOASTed TypeStruct payload (wrong schema / inner FlagHasToast).
	badStructBytes, err := EncodeRow(nil, mustSchema(t, []ColumnSpec{
		{Name: "only_one", Type: TypeText, Nullable: false},
	}), []Value{TextValue("mismatch")})
	if err != nil {
		t.Fatal(err)
	}
	badPtr, err := WriteToast(ctx, tx, badStructBytes, 0)
	if err != nil {
		t.Fatal(err)
	}
	badTV, err := ToastValue(TypeStruct, badPtr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DetoastValue(ctx, tx, schema.Column(2), badTV, 0); !errors.Is(err, ErrCorruptRecord) ||
		!errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("DetoastValue(schema mismatch struct) = %v, want ErrCorruptRecord+ErrSchemaMismatch", err)
	}
	// Invalid header / FlagHasToast inside TOASTed struct.
	badHdr := []byte{RowFormatVersion, FlagHasToast, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00}
	badHdrPtr, err := WriteToast(ctx, tx, badHdr, 0)
	if err != nil {
		t.Fatal(err)
	}
	badHdrTV, err := ToastValue(TypeStruct, badHdrPtr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DetoastValue(ctx, tx, schema.Column(2), badHdrTV, 0); !errors.Is(err, ErrCorruptRecord) ||
		!errors.Is(err, ErrToastInStruct) {
		t.Fatalf("DetoastValue(inner FlagHasToast) = %v, want ErrCorruptRecord+ErrToastInStruct", err)
	}
	// Null constraint, type mismatch, invalid spec, and inline Clone isolation.
	if _, err := DetoastValue(ctx, tx, schema.Column(0), NullValue(), 0); !errors.Is(err, ErrNullConstraint) {
		t.Fatalf("DetoastValue(null non-null) = %v, want ErrNullConstraint", err)
	}
	if _, err := DetoastValue(ctx, tx, schema.Column(0), TextValue("x"), 0); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("DetoastValue(type mismatch) = %v, want ErrTypeMismatch", err)
	}
	if _, err := DetoastValue(ctx, tx, ColumnSpec{Type: TypeStruct}, NullValue(), 0); !errors.Is(
		err, ErrSchemaMismatch,
	) {
		t.Fatalf("DetoastValue(invalid struct spec) = %v, want ErrSchemaMismatch", err)
	}
	inVal := BlobValue([]byte("hello"))
	cloned, err := DetoastValue(ctx, tx, ColumnSpec{Type: TypeBlob, Nullable: true}, inVal, 0)
	if err != nil {
		t.Fatal(err)
	}
	inVal.bytes[0] = 'X'
	if cloned.bytes[0] != 'h' {
		t.Fatalf("DetoastValue inline Clone did not isolate backing slice")
	}
}
