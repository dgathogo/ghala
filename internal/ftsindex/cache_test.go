package ftsindex

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func buildCachedFTSTestFixture(
	t *testing.T,
	p *pager.Pager,
	totalDocs int,
) (wordsID, triID page.ID) {
	t.Helper()
	ctx := t.Context()
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		wordsID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		if err != nil {
			return err
		}
		triID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerTrigram, FieldCount: 1})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	flushRange := func(start, end int, tombs []int64) {
		docs := make([]Document, 0, end-start)
		triDocs := make([]Document, 0, end-start)
		for i := start; i < end; i++ {
			rk := int64(i + 1)
			title := fmt.Sprintf("station %d jazz rock", rk)
			body := fmt.Sprintf("stream channel alpha beta gamma delta %d", rk%17)
			if i%5 == 0 {
				body += " quick brown fox"
			}
			docs = append(docs, Document{RowKey: rk, Fields: []string{title, body}})
			triDocs = append(triDocs, Document{RowKey: rk, Fields: []string{title + " " + body}})
		}
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := FlushSegment(ctx, rw, wordsID, docs, tombs); err != nil {
				return err
			}
			return FlushSegment(ctx, rw, triID, triDocs, tombs)
		}); err != nil {
			t.Fatalf("FlushSegment(%d..%d): %v", start, end, err)
		}
	}

	s1 := totalDocs / 3
	s2 := (2 * totalDocs) / 3
	flushRange(0, s1, nil)
	flushRange(s1, s2, []int64{1, 2})
	// Overwrite doc 3 + add tail segment + tombstone 4 so multi-segment visibility matters.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tailW := make([]Document, 0, totalDocs-s2+1)
		tailT := make([]Document, 0, totalDocs-s2+1)
		tailW = append(tailW, Document{RowKey: 3, Fields: []string{"reindexed jazz", "omega sentinel"}})
		tailT = append(tailT, Document{RowKey: 3, Fields: []string{"reindexed jazz omega sentinel"}})
		for i := s2; i < totalDocs; i++ {
			rk := int64(i + 1)
			title := fmt.Sprintf("station %d jazz", rk)
			body := fmt.Sprintf("channel quick brown fox %d", rk)
			tailW = append(tailW, Document{RowKey: rk, Fields: []string{title, body}})
			tailT = append(tailT, Document{RowKey: rk, Fields: []string{title + " " + body}})
		}
		if err := FlushSegment(ctx, rw, wordsID, tailW, []int64{4}); err != nil {
			return err
		}
		return FlushSegment(ctx, rw, triID, tailT, []int64{4})
	}); err != nil {
		t.Fatalf("FlushSegment tail: %v", err)
	}
	return wordsID, triID
}

func TestSegmentCache_HitParityAndZeroReDecodeAllocs(t *testing.T) {
	p := openMemPager(t, false, 0, 256)
	wordsID, triID := buildCachedFTSTestFixture(t, p, 300)
	cache := NewSegmentCache(16 << 20)
	ctx := t.Context()

	queries := []struct {
		q    string
		opts SearchOptions
	}{
		{
			q:    "jazz",
			opts: SearchOptions{ColumnNames: []string{"title", "body"}, TopK: 15},
		},
		{
			q:    "title:jazz AND body:quick",
			opts: SearchOptions{ColumnNames: []string{"title", "body"}, Mode: fts.ModeStrict, TopK: 20},
		},
		{
			q:    "alpha OR omega",
			opts: SearchOptions{ColumnNames: []string{"title", "body"}, Weights: []float64{2.0, 1.0}},
		},
		{
			q:    "alp*",
			opts: SearchOptions{ColumnNames: []string{"title", "body"}, AllowedFields: []bool{false, true}},
		},
		{
			q:    `"quick brown fox"`,
			opts: SearchOptions{ColumnNames: []string{"title", "body"}},
		},
		{
			q:    "jazz -omega",
			opts: SearchOptions{ColumnNames: []string{"title", "body"}, Mode: fts.ModeStrict},
		},
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		for _, tc := range queries {
			wantHits, wantSt, err := searchWithStats(ctx, rtx, wordsID, tc.q, tc.opts)
			if err != nil {
				return fmt.Errorf("uncached Search(%q): %w", tc.q, err)
			}

			optsCached := tc.opts
			optsCached.Cache = cache

			// Cold populate.
			coldHits, coldSt, err := searchWithStats(ctx, rtx, wordsID, tc.q, optsCached)
			if err != nil {
				return fmt.Errorf("cold cached Search(%q): %w", tc.q, err)
			}
			// Warm hit.
			warmHits, warmSt, err := searchWithStats(ctx, rtx, wordsID, tc.q, optsCached)
			if err != nil {
				return fmt.Errorf("warm cached Search(%q): %w", tc.q, err)
			}
			if !slices.Equal(coldHits, wantHits) || !slices.Equal(warmHits, wantHits) {
				return fmt.Errorf("Search(%q) hits mismatch", tc.q)
			}
			if coldSt != wantSt || warmSt != wantSt {
				return fmt.Errorf("Search(%q) stats mismatch: want %+v cold %+v warm %+v", tc.q, wantSt, coldSt, warmSt)
			}
		}

		// Trigram intersection parity.
		tris := []string{"cha", "han", "ann"}
		wantTri, err := IntersectTrigrams(ctx, rtx, triID, tris, 25)
		if err != nil {
			return fmt.Errorf("uncached IntersectTrigrams: %w", err)
		}
		gotTri, err := IntersectTrigramsWithOptions(ctx, rtx, triID, tris, TrigramOptions{
			Limit: 25,
			Cache: cache,
		})
		if err != nil {
			return fmt.Errorf("cached IntersectTrigrams: %w", err)
		}
		if !slices.Equal(gotTri, wantTri) {
			return fmt.Errorf("trigram mismatch: got %v, want %v", gotTri, wantTri)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	st := cache.Stats()
	if st.SegHits == 0 || st.VisHits == 0 {
		t.Fatalf("expected non-zero cache hits, got %+v", st)
	}

	// Allocation check on warm non-phrase search and trigram intersection.
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()

	uncachedSearchAllocs := testing.AllocsPerRun(5, func() {
		hits, serr := Search(ctx, rtx, wordsID, "alpha", SearchOptions{
			ColumnNames: []string{"title", "body"},
			TopK:        10,
		})
		if serr != nil || len(hits) == 0 {
			t.Fatalf("uncached Search failed: (%d, %v)", len(hits), serr)
		}
	})
	if _, err := Search(ctx, rtx, wordsID, "alpha", SearchOptions{
		ColumnNames: []string{"title", "body"},
		TopK:        10,
		Cache:       cache,
	}); err != nil {
		t.Fatal(err)
	}
	searchAllocs := testing.AllocsPerRun(25, func() {
		hits, serr := Search(ctx, rtx, wordsID, "alpha", SearchOptions{
			ColumnNames: []string{"title", "body"},
			TopK:        10,
			Cache:       cache,
		})
		if serr != nil || len(hits) == 0 {
			t.Fatalf("warm Search failed: (%d, %v)", len(hits), serr)
		}
	})
	if searchAllocs > 250 || searchAllocs >= uncachedSearchAllocs-30 {
		t.Fatalf("warm Search allocs = %.1f (uncached %.1f), want <= 250 and <= uncached-30",
			searchAllocs, uncachedSearchAllocs)
	}

	uncachedTriAllocs := testing.AllocsPerRun(5, func() {
		keys, terr := IntersectTrigrams(ctx, rtx, triID, []string{"cha", "han", "ann"}, 25)
		if terr != nil || len(keys) == 0 {
			t.Fatalf("uncached IntersectTrigrams failed: (%d, %v)", len(keys), terr)
		}
	})
	triAllocs := testing.AllocsPerRun(25, func() {
		keys, terr := IntersectTrigramsWithOptions(
			ctx,
			rtx,
			triID,
			[]string{"cha", "han", "ann"},
			TrigramOptions{Limit: 25, Cache: cache},
		)
		if terr != nil || len(keys) == 0 {
			t.Fatalf("warm IntersectTrigrams failed: (%d, %v)", len(keys), terr)
		}
	})
	if triAllocs > 200 || triAllocs >= uncachedTriAllocs-50 {
		t.Fatalf("warm IntersectTrigrams allocs = %.1f (uncached %.1f), want <= 200 and <= uncached-50",
			triAllocs, uncachedTriAllocs)
	}
}

func TestSegmentCache_WriteTxNeverCachesOrReads(t *testing.T) {
	p := openMemPager(t, false, 0, 128)
	wordsID, triID := buildCachedFTSTestFixture(t, p, 30)
	cache := NewSegmentCache(8 << 20)
	ctx := t.Context()

	// Warm cache on committed snapshot.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := Search(ctx, rtx, wordsID, "jazz", SearchOptions{Cache: cache}); err != nil {
			return err
		}
		_, err := IntersectTrigramsWithOptions(ctx, rtx, triID, []string{"jaz", "azz"}, TrigramOptions{Cache: cache})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	beforeStats := cache.Stats()

	wtx, err := p.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := FlushSegment(ctx, wtx, wordsID, []Document{
		{RowKey: 999, Fields: []string{"uncommittedtoken", "transient payload"}},
	}, nil); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	if err := FlushSegment(ctx, wtx, triID, []Document{
		{RowKey: 999, Fields: []string{"uncommittedtoken"}},
	}, nil); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}

	// WriteTx passing Cache must still see its uncommitted doc AND never touch cache stats.
	hits, err := Search(ctx, wtx, wordsID, "uncommittedtoken", SearchOptions{Cache: cache})
	if err != nil || len(hits) != 1 || hits[0].RowKey != 999 {
		_ = wtx.Rollback()
		t.Fatalf("WriteTx Search uncommitted = (%v, %v), want RowKey 999", hits, err)
	}
	tKeys, err := IntersectTrigramsWithOptions(
		ctx,
		wtx,
		triID,
		[]string{"unc", "nco", "com"},
		TrigramOptions{Cache: cache},
	)
	if err != nil || !slices.Equal(tKeys, []int64{999}) {
		_ = wtx.Rollback()
		t.Fatalf("WriteTx Trigram uncommitted = (%v, %v), want [999]", tKeys, err)
	}
	if afterStats := cache.Stats(); afterStats != beforeStats {
		_ = wtx.Rollback()
		t.Fatalf("WriteTx mutated cache stats: before=%+v after=%+v", beforeStats, afterStats)
	}

	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Subsequent ReadTx must never see rolled-back uncommitted data.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		h2, err := Search(ctx, rtx, wordsID, "uncommittedtoken", SearchOptions{Cache: cache})
		if err != nil || len(h2) != 0 {
			return fmt.Errorf("post-rollback Search = (%v, %w), want empty", h2, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentCache_DropInvalidateEpochEvictionAndCorruption(t *testing.T) {
	p := openMemPager(t, false, 0, 256)
	wordsID, triID := buildCachedFTSTestFixture(t, p, 90)
	ctx := t.Context()
	cache := NewSegmentCache(16 << 20)

	// Hold an older ReadTx snapshot before dropping & recreating indexes.
	oldRtx, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldRtx.Close() }()

	if _, err := Search(ctx, oldRtx, wordsID, "jazz", SearchOptions{Cache: cache}); err != nil {
		t.Fatal(err)
	}

	var newWordsID page.ID
	var newEpoch uint64
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := Drop(ctx, rw, wordsID); err != nil {
			return err
		}
		if err := Drop(ctx, rw, triID); err != nil {
			return err
		}
		var cerr error
		newWordsID, cerr = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if cerr != nil {
			return cerr
		}
		return FlushSegment(ctx, rw, newWordsID, []Document{
			{RowKey: 42, Fields: []string{"phoenix reborn"}},
		}, nil)
	}); err != nil {
		t.Fatal(err)
	}

	cache.InvalidateManifest(wordsID)
	cache.InvalidateManifest(triID)
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		newEpoch = rtx.Superblock().SchemaEpoch + 1
		cache.InvalidateBeforeEpoch(newEpoch)
		// Stale reader at old epoch cannot repopulate cache.
		before := cache.UsedBytes()
		if _, err := Search(ctx, oldRtx, wordsID, "jazz", SearchOptions{Cache: cache}); err != nil {
			return err
		}
		if cache.UsedBytes() != before {
			return fmt.Errorf("stale epoch reader repopulated cache: used %d -> %d", before, cache.UsedBytes())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Recreated index returning exact new content.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		hits, err := Search(ctx, rtx, newWordsID, "phoenix", SearchOptions{Cache: cache})
		if err != nil || len(hits) != 1 || hits[0].RowKey != 42 {
			return fmt.Errorf("recreated index hits = (%v, %w), want [42]", hits, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Small byte-budget LRU eviction & oversize segment skip.
	tiny := NewSegmentCache(1024)
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := Search(ctx, rtx, newWordsID, "phoenix", SearchOptions{Cache: tiny}); err != nil {
			return err
		}
		if tiny.UsedBytes() > 1024 {
			return fmt.Errorf("tiny cache UsedBytes = %d > 1024", tiny.UsedBytes())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	tinyZero := NewSegmentCache(32)
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		hits, err := Search(ctx, rtx, newWordsID, "phoenix", SearchOptions{Cache: tinyZero})
		if err != nil || len(hits) != 1 {
			return fmt.Errorf("oversize skip Search = (%v, %w)", hits, err)
		}
		if tinyZero.UsedBytes() != 0 {
			return fmt.Errorf("oversize segment cached: UsedBytes = %d, want 0", tinyZero.UsedBytes())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupted posting positions must still return ErrCorruptIndex even when decodePositions=false.
	var badBlock []byte
	badBlock = binary.AppendVarint(badBlock, 10) // RowKey = 10
	badBlock = binary.AppendUvarint(badBlock, 1) // activeFields = 1
	badBlock = binary.AppendUvarint(badBlock, 0) // fieldIdx = 0
	badBlock = binary.AppendUvarint(badBlock, 2) // tf = 2
	badBlock = binary.AppendUvarint(badBlock, 5) // pos[0] = 5
	badBlock = binary.AppendUvarint(badBlock, 0) // delta = 0 (invalid non-increasing!)
	var scratch postingDecodeScratch
	if _, err := decodePostingBlockInto(badBlock, 1, fts.TokenizerWords, 1, false, &scratch); !errors.Is(
		err,
		ErrCorruptIndex,
	) {
		t.Fatalf("decodePostingBlockInto(decodePositions=false) corrupt = %v, want ErrCorruptIndex", err)
	}

	// Concurrent ReadTx stress under -race sharing one SegmentCache.
	wordsID2, triID2 := buildCachedFTSTestFixture(t, p, 120)
	raceCache := NewSegmentCache(4 << 20)
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			rtx, rerr := p.BeginRead()
			if rerr != nil {
				t.Errorf("BeginRead g=%d: %v", gid, rerr)
				return
			}
			defer func() { _ = rtx.Close() }()
			for step := range 10 {
				q := "jazz"
				if (gid+step)%2 == 1 {
					q = `"quick brown fox"`
				}
				if _, serr := Search(ctx, rtx, wordsID2, q, SearchOptions{
					ColumnNames: []string{"title", "body"},
					Cache:       raceCache,
				}); serr != nil {
					t.Errorf("concurrent Search(%s): %v", q, serr)
					return
				}
				if _, terr := IntersectTrigramsWithOptions(
					ctx,
					rtx,
					triID2,
					[]string{"cha", "han", "ann"},
					TrigramOptions{Limit: 10, Cache: raceCache},
				); terr != nil {
					t.Errorf("concurrent Trigram: %v", terr)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
