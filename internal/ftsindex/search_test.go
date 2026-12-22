package ftsindex

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestHostileDecodeBlockDirectoryInvertedOffsets(t *testing.T) {
	buf := make([]byte, segmentHeaderSize+16)
	hdr := segmentHeader{
		Tokenizer:      fts.TokenizerWords,
		SegmentID:      1,
		FieldCount:     1,
		DocCount:       1,
		TermCount:      1,
		DocMetaOffset:  segmentHeaderSize,
		DictOffset:     segmentHeaderSize,
		BlockDirOffset: segmentHeaderSize + 12,
		PostingsOffset: segmentHeaderSize + 4, // inverted: PostingsOffset < BlockDirOffset
		TotalByteLen:   uint64(len(buf)),
	}
	if _, err := decodeBlockDirectory(buf, hdr, 1); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeBlockDirectory inverted offsets: got %v, want ErrCorruptIndex", err)
	}
}

func TestSearchValidationAndEmpty(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := Search(canceled, rtx, manifestID, "alpha", SearchOptions{}); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("canceled Search: got %w, want context.Canceled", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Search(ctx, nil, manifestID, "alpha", SearchOptions{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil reader Search: got %v, want ErrInvalidArgument", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := Search(ctx, rtx, 0, "alpha", SearchOptions{}); !errors.Is(err, ErrInvalidArgument) {
			return fmt.Errorf("manifestID=0: got %w, want ErrInvalidArgument", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{Mode: "badmode"},
		); !errors.Is(
			err,
			fts.ErrInvalidMode,
		) {
			return fmt.Errorf("bad mode: got %w, want fts.ErrInvalidMode", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{Weights: []float64{-1, 1}},
		); !errors.Is(
			err,
			fts.ErrInvalidWeights,
		) {
			return fmt.Errorf("negative weight: got %w, want fts.ErrInvalidWeights", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{Weights: []float64{1}},
		); !errors.Is(
			err,
			fts.ErrInvalidWeights,
		) {
			return fmt.Errorf("wrong weight len: got %w, want fts.ErrInvalidWeights", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{ColumnNames: []string{"only_one"}},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			return fmt.Errorf("wrong ColumnNames len: got %w, want ErrInvalidArgument", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{ColumnNames: []string{"title", ""}},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			return fmt.Errorf("empty ColumnName: got %w, want ErrInvalidArgument", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"alpha",
			SearchOptions{ColumnNames: []string{"title", "Title"}},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			return fmt.Errorf("duplicate ColumnName: got %w, want ErrInvalidArgument", err)
		}
		if _, err := Search(ctx, rtx, manifestID, "unknown:alpha", SearchOptions{
			Mode:        fts.ModeStrict,
			ColumnNames: []string{"title", "body"},
		}); !errors.Is(err, fts.ErrInvalidQuery) {
			return fmt.Errorf("strict unknown column: got %w, want fts.ErrInvalidQuery", err)
		}
		if _, err := Search(
			ctx,
			rtx,
			manifestID,
			"   ",
			SearchOptions{Mode: fts.ModeStrict},
		); !errors.Is(
			err,
			fts.ErrInvalidQuery,
		) {
			return fmt.Errorf("strict empty query: got %w, want fts.ErrInvalidQuery", err)
		}
		hits, err := Search(ctx, rtx, manifestID, " ?!?! ", SearchOptions{})
		if err != nil || len(hits) != 0 {
			return fmt.Errorf("forgiving punctuation query on empty index: got (%v, %w)", hits, err)
		}
		hits, err = Search(ctx, rtx, manifestID, "alpha", SearchOptions{})
		if err != nil || len(hits) != 0 {
			return fmt.Errorf("valid query on empty index: got (%v, %w)", hits, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchASTColumnScopingPhrasesPrefixAndTies(t *testing.T) {
	p := openMemPager(t, true, 28, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		if err != nil {
			return err
		}
		// Segment 1: baseline docs including MinInt64 and MaxInt64.
		if err := FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: math.MinInt64, Fields: []string{"block max", "wand search engine"}},
			{
				RowKey: 1,
				Fields: []string{"block", "max wand"},
			}, // "block max" spans across fields, NOT inside one field!
			{RowKey: 2, Fields: []string{"alpha beta", "to be or not to be"}},
			{RowKey: 3, Fields: []string{"shadowed title", "block max deprecated"}},
			{RowKey: 4, Fields: []string{"equal score", "common token"}},
			{RowKey: 5, Fields: []string{"equal score", "common token"}},
			{RowKey: math.MaxInt64, Fields: []string{"wanderer", "block max recovery"}},
		}, nil); err != nil {
			return err
		}
		// Segment 2: update RowKey 3 (removes "deprecated") and tombstone RowKey 1? No, keep RowKey 1 to test cross-field non-phrase.
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 3, Fields: []string{"updated title", "block max clean"}},
		}, []int64{3})
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	opts := SearchOptions{
		Mode:        fts.ModeStrict,
		ColumnNames: []string{"title", "body"},
		Weights:     []float64{2.5, 1.0},
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		// 1. Exact phrase must match consecutive tokens within the SAME field only.
		hits, err := Search(ctx, rtx, manifestID, `"block max"`, opts)
		if err != nil {
			return fmt.Errorf("phrase search: %w", err)
		}
		gotKeys := hitKeys(hits)
		wantKeys := []int64{math.MinInt64, 3, math.MaxInt64}
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, wantKeys) {
			return fmt.Errorf("phrase keys = %v, want %v (RowKey 1 cross-field must not match)", gotKeys, wantKeys)
		}

		// 2. Column-scoped phrase.
		hits, err = Search(ctx, rtx, manifestID, `title:"block max"`, opts)
		if err != nil {
			return fmt.Errorf("col phrase search: %w", err)
		}
		if !slices.Equal(hitKeys(hits), []int64{math.MinInt64}) {
			return fmt.Errorf("title:\"block max\" keys = %v, want [MinInt64]", hitKeys(hits))
		}

		// 3. Repeated-word phrase "to be or not to be".
		hits, err = Search(ctx, rtx, manifestID, `"to be or not to be"`, opts)
		if err != nil {
			return fmt.Errorf("repeated phrase: %w", err)
		}
		if !slices.Equal(hitKeys(hits), []int64{2}) {
			return fmt.Errorf("repeated phrase keys = %v, want [2]", hitKeys(hits))
		}

		// 4. Prefix + column scope + negation.
		hits, err = Search(ctx, rtx, manifestID, `title:wand* AND recovery`, opts)
		if err != nil {
			return fmt.Errorf("col prefix AND: %w", err)
		}
		if !slices.Equal(hitKeys(hits), []int64{math.MaxInt64}) {
			return fmt.Errorf("title:wand* AND recovery keys = %v, want [MaxInt64]", hitKeys(hits))
		}

		// 5. Negated phrase & negated OrNode.
		hits, err = Search(ctx, rtx, manifestID, `"block max" -title:"block max"`, opts)
		if err != nil {
			return fmt.Errorf("negated col phrase: %w", err)
		}
		gotKeys = hitKeys(hits)
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, []int64{3, math.MaxInt64}) {
			return fmt.Errorf("negated col phrase keys = %v, want [3 MaxInt64]", gotKeys)
		}

		// 6. Tie-breaking (Score DESC, RowKey ASC) and TopK=1 on identical docs 4 and 5.
		tieHits, err := Search(ctx, rtx, manifestID, `common`, SearchOptions{
			Mode:        fts.ModeStrict,
			ColumnNames: []string{"title", "body"},
			TopK:        1,
		})
		if err != nil {
			return fmt.Errorf("tie TopK=1: %w", err)
		}
		if len(tieHits) != 1 || tieHits[0].RowKey != 4 {
			return fmt.Errorf("tie TopK=1 got %+v, want RowKey=4 (smaller RowKey wins tie)", tieHits)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchBMWSkippingProof(t *testing.T) {
	p := openMemPager(t, true, 256, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Build 700 docs across 2 segments (> 5 blocks of 128 postings for "alpha" and "beta").
	// Docs 1..3 have very high TF in title + short length -> high score in block 0.
	// Docs 4..700 have TF=1 in long body -> low BlockMaxScore in blocks 1..5 so BMW MUST skip blocks!
	longPad := strings.Repeat("filler ", 40)
	seg1 := make([]Document, 400)
	for i := range seg1 {
		rk := int64(i + 1)
		if rk <= 3 {
			seg1[i] = Document{
				RowKey: rk,
				Fields: []string{"alpha alpha alpha alpha beta beta", "alpha beta"},
			}
		} else {
			seg1[i] = Document{
				RowKey: rk,
				Fields: []string{"other", "alpha beta " + longPad},
			}
		}
	}
	seg2 := make([]Document, 300)
	for i := range seg2 {
		rk := int64(401 + i)
		seg2[i] = Document{
			RowKey: rk,
			Fields: []string{"other", "alpha beta " + longPad},
		}
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := FlushSegment(ctx, rw, manifestID, seg1, nil); err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, seg2, nil)
	}); err != nil {
		t.Fatalf("FlushSegment: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		// Disjunctive TopK=3 MUST skip blocks via Block-Max WAND and match TopK=0 exactly.
		allHits, _, err := searchWithStats(ctx, rtx, manifestID, "alpha beta", SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        0,
		})
		if err != nil {
			return fmt.Errorf("TopK=0: %w", err)
		}
		topHits, st, err := searchWithStats(ctx, rtx, manifestID, "alpha beta", SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        3,
		})
		if err != nil {
			return fmt.Errorf("TopK=3: %w", err)
		}
		if !slices.Equal(topHits, allHits[:3]) {
			return fmt.Errorf("TopK=3 mismatch: got %+v, want %+v", topHits, allHits[:3])
		}
		if st.blocksSkipped == 0 {
			return fmt.Errorf("expected BMW to skip blocks on TopK=3 disjunction, got %+v", st)
		}

		// Conjunctive TopK=3 MUST also skip blocks and match TopK=0.
		allAnd, _, err := searchWithStats(ctx, rtx, manifestID, "alpha AND beta", SearchOptions{
			Mode:        fts.ModeStrict,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        0,
		})
		if err != nil {
			return fmt.Errorf("AND TopK=0: %w", err)
		}
		topAnd, stAnd, err := searchWithStats(ctx, rtx, manifestID, "alpha AND beta", SearchOptions{
			Mode:        fts.ModeStrict,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        3,
		})
		if err != nil {
			return fmt.Errorf("AND TopK=3: %w", err)
		}
		if !slices.Equal(topAnd, allAnd[:3]) {
			return fmt.Errorf("AND TopK=3 mismatch: got %+v, want %+v", topAnd, allAnd[:3])
		}
		if stAnd.blocksSkipped == 0 {
			return fmt.Errorf("expected BMW to skip blocks on TopK=3 conjunction, got %+v", stAnd)
		}

		// Column-scoped title:alpha MUST skip blocks where FieldBounds[0].MaxTF == 0 without decoding them.
		// Seg2 has TermFieldBounds[0].MaxTF == 0 so it is pruned at the dictionary; seg1 skips 3 of 4 blocks.
		colHits, stCol, err := searchWithStats(ctx, rtx, manifestID, "title:alpha", SearchOptions{
			Mode:        fts.ModeStrict,
			ColumnNames: []string{"title", "body"},
			TopK:        3,
		})
		if err != nil {
			return fmt.Errorf("title:alpha: %w", err)
		}
		if len(colHits) != 3 || stCol.blocksSkipped < 3 || stCol.blocksDecoded > 1 {
			return fmt.Errorf("expected column-scoped block skips, got hits=%d stats=%+v", len(colHits), stCol)
		}

		// Late-block winner: doc 650 (in seg2 block 1) has high TF in title while blocks 1..3 of seg1 and block 0 of seg2 have low TF.
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify BMW skips intermediate low-scoring blocks WITHOUT pruning a high-scoring winner in a later block!
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return FlushSegment(ctx, rw, manifestID, []Document{
			{
				RowKey: 650,
				Fields: []string{"alpha alpha alpha alpha alpha alpha beta beta beta beta", "alpha beta"},
			},
		}, []int64{650})
	}); err != nil {
		t.Fatalf("late winner update: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		allHits, _, err := searchWithStats(ctx, rtx, manifestID, "alpha beta", SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        0,
		})
		if err != nil {
			return err
		}
		topHits, st, err := searchWithStats(ctx, rtx, manifestID, "alpha beta", SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			Weights:     []float64{3.0, 1.0},
			TopK:        3,
		})
		if err != nil {
			return err
		}
		if len(topHits) != 3 || topHits[0].RowKey != 650 {
			return fmt.Errorf("expected late winner RowKey=650 at rank 0, got %+v", topHits)
		}
		if !slices.Equal(topHits, allHits[:3]) {
			return fmt.Errorf("late winner TopK=3 mismatch: got %+v, want %+v", topHits, allHits[:3])
		}
		if st.blocksSkipped == 0 {
			return fmt.Errorf("expected BMW to skip intermediate blocks even with late winner, got %+v", st)
		}

		// Nested (alpha OR other) AND (beta OR filler) with TopK=3 must evaluate uninitialized OR sub-cursors accurately.
		nestedAll, _, err := searchWithStats(
			ctx,
			rtx,
			manifestID,
			"(alpha OR other) AND (beta OR filler)",
			SearchOptions{
				Mode:        fts.ModeStrict,
				ColumnNames: []string{"title", "body"},
				Weights:     []float64{3.0, 1.0},
				TopK:        0,
			},
		)
		if err != nil {
			return err
		}
		nestedTop, _, err := searchWithStats(
			ctx,
			rtx,
			manifestID,
			"(alpha OR other) AND (beta OR filler)",
			SearchOptions{
				Mode:        fts.ModeStrict,
				ColumnNames: []string{"title", "body"},
				Weights:     []float64{3.0, 1.0},
				TopK:        3,
			},
		)
		if err != nil {
			return err
		}
		if !slices.Equal(nestedTop, nestedAll[:3]) {
			return fmt.Errorf("nested OR-in-AND TopK=3 mismatch: got %+v, want %+v", nestedTop, nestedAll[:3])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchBruteForceOracleRandomized(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261213, 77))
	vocab := []string{"alpha", "beta", "gamma", "delta", "wand", "wander", "wands", "block", "max", "recovery"}
	colNames := []string{"title", "body", "tags"}

	for _, tok := range []fts.TokenizerKind{fts.TokenizerWords, fts.TokenizerTrigram} {
		t.Run(string(tok), func(t *testing.T) {
			p := openMemPager(t, tok == fts.TokenizerTrigram, 28, pager.MinCacheFrames)
			ctx := t.Context()

			var manifestID page.ID
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				var err error
				manifestID, err = Create(ctx, rw, Config{Tokenizer: tok, FieldCount: len(colNames)})
				return err
			}); err != nil {
				t.Fatalf("Create: %v", err)
			}

			groundTruth := make(map[int64][]string)
			randFields := func() []string {
				fields := make([]string, len(colNames))
				for f := range fields {
					nWords := rng.IntN(7)
					words := make([]string, nWords)
					for w := range words {
						words[w] = vocab[rng.IntN(len(vocab))]
					}
					fields[f] = strings.Join(words, " ")
				}
				return fields
			}

			// Multi-segment inserts, updates, deletes/tombstones, and periodic compaction.
			for step := range 10 {
				var docs []Document
				var tombs []int64
				for rk := range groundTruth {
					if rng.IntN(10) == 0 {
						tombs = append(tombs, rk)
						delete(groundTruth, rk)
					}
					if len(tombs) >= 5 {
						break
					}
				}
				batchSize := 25 + rng.IntN(30)
				for range batchSize {
					rk := int64(rng.IntN(140) - 20)
					if tok == fts.TokenizerWords && step == 0 && rng.IntN(10) == 0 {
						rk = math.MinInt64 + int64(rng.IntN(2))
					}
					fields := randFields()
					docs = append(docs, Document{RowKey: rk, Fields: fields})
					groundTruth[rk] = fields
				}
				if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
					if err := FlushSegment(ctx, rw, manifestID, docs, tombs); err != nil {
						return err
					}
					if step%4 == 3 {
						_, err := MaybeCompact(ctx, rw, manifestID)
						return err
					}
					return nil
				}); err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
			}

			queries := []struct {
				q    string
				mode fts.QueryMode
				w    []float64
			}{
				{"alpha beta gamma", fts.ModeForgiving, nil},
				{"alpha AND beta -gamma", fts.ModeStrict, []float64{2.0, 1.0, 0.5}},
				{"(alpha OR delta) AND (beta OR wand) -max", fts.ModeStrict, []float64{1.0, 0.0, 2.0}},
				{`title:alpha OR body:"block max"`, fts.ModeStrict, []float64{3.0, 1.5, 1.0}},
				{`"block max" OR wand*`, fts.ModeStrict, nil},
				{`tags:wand* -title:gamma`, fts.ModeStrict, nil},
				{`(alpha AND beta) OR (gamma AND -delta)`, fts.ModeStrict, []float64{0.0, 0.0, 0.0}},
			}

			if err := p.View(ctx, func(rtx *pager.ReadTx) error {
				for _, qc := range queries {
					for _, topK := range []int{0, 1, 3, 10} {
						opts := SearchOptions{
							Mode:        qc.mode,
							ColumnNames: colNames,
							Weights:     qc.w,
							TopK:        topK,
						}
						got, err := Search(ctx, rtx, manifestID, qc.q, opts)
						if err != nil {
							return fmt.Errorf("Search(%q, topK=%d): %w", qc.q, topK, err)
						}
						want, err := bruteForceOracleSearch(ctx, rtx, manifestID, groundTruth, qc.q, opts)
						if err != nil {
							return fmt.Errorf("oracle(%q, topK=%d): %w", qc.q, topK, err)
						}
						if !slices.Equal(got, want) {
							return fmt.Errorf("mismatch q=%q topK=%d:\ngot  =%+v\nwant =%+v", qc.q, topK, got, want)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIntersectTrigrams(t *testing.T) {
	p := openMemPager(t, true, 28, pager.MinCacheFrames)
	ctx := t.Context()

	var wordsID, triID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		wordsID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		triID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerTrigram, FieldCount: 2})
		if err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, triID, []Document{
			{RowKey: math.MinInt64, Fields: []string{"Postgres engine", "fast vector"}},
			{RowKey: 10, Fields: []string{"sqlite storage", "old record"}},
			{RowKey: 20, Fields: []string{"ghala database", "trigram search"}},
			{RowKey: 30, Fields: []string{"delete me", "postgresql"}},
			{RowKey: math.MaxInt64, Fields: []string{"hybrid", "postgresql v1"}},
		}, nil); err != nil {
			return err
		}
		// Segment 2 updates RowKey 10 (no longer contains "sqlite") and tombstones RowKey 30.
		return FlushSegment(ctx, rw, triID, []Document{
			{RowKey: 10, Fields: []string{"postgresql updated", "new record"}},
		}, []int64{30})
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := IntersectTrigrams(
			canceled,
			rtx,
			triID,
			[]string{"pos"},
			TrigramOptions{},
		); !errors.Is(
			err,
			context.Canceled,
		) {
			return fmt.Errorf("canceled: got %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := IntersectTrigrams(
		ctx,
		nil,
		triID,
		[]string{"pos"},
		TrigramOptions{},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("nil reader: got %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := IntersectTrigrams(
			ctx,
			rtx,
			0,
			[]string{"pos"},
			TrigramOptions{},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			return fmt.Errorf("manifestID=0: got %w", err)
		}
		if _, err := IntersectTrigrams(
			ctx,
			rtx,
			wordsID,
			[]string{"pos"},
			TrigramOptions{},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			return fmt.Errorf("words tokenizer: got %w, want ErrInvalidArgument", err)
		}
		if _, err := IntersectTrigrams(
			ctx,
			rtx,
			triID,
			[]string{"\xff\xfe\xfd"},
			TrigramOptions{},
		); !errors.Is(
			err,
			ErrInvalidUTF8,
		) {
			return fmt.Errorf("invalid UTF-8: got %w, want ErrInvalidUTF8", err)
		}

		// Empty trigrams returns (nil, nil).
		emptyRes, stEmpty, err := intersectTrigramsWithStats(ctx, rtx, triID, nil, TrigramOptions{})
		if err != nil || emptyRes != nil || stEmpty.blocksDecoded != 0 {
			return fmt.Errorf("empty trigrams = (%v, %+v, %w)", emptyRes, stEmpty, err)
		}

		// Missing mandatory trigram fast-returns (nil, nil) with 0 blocks decoded.
		missRes, stMiss, err := intersectTrigramsWithStats(ctx, rtx, triID, []string{"pos", "zzz"}, TrigramOptions{})
		if err != nil || missRes != nil || stMiss.blocksDecoded != 0 {
			return fmt.Errorf("missing trigram = (%v, %+v, %w)", missRes, stMiss, err)
		}

		// Extract mandatory trigrams for "PostgreSQL" and intersect.
		tris, accel, err := fts.ExtractMandatoryTrigrams("PostgreSQL", false)
		if err != nil || !accel {
			return fmt.Errorf("ExtractMandatoryTrigrams: accel=%v err=%w", accel, err)
		}
		keys, err := IntersectTrigrams(ctx, rtx, triID, tris, TrigramOptions{})
		if err != nil {
			return fmt.Errorf("IntersectTrigrams(PostgreSQL): %w", err)
		}
		if !slices.Equal(keys, []int64{10, math.MaxInt64}) {
			return fmt.Errorf("PostgreSQL keys = %v, want [10 MaxInt64]", keys)
		}

		// Limit=1 returns the smallest RowKey.
		limKeys, err := IntersectTrigrams(ctx, rtx, triID, tris, TrigramOptions{Limit: 1})
		if err != nil {
			return fmt.Errorf("IntersectTrigrams limit=1: %w", err)
		}
		if !slices.Equal(limKeys, []int64{10}) {
			return fmt.Errorf("PostgreSQL limit=1 keys = %v, want [10]", limKeys)
		}

		// Updated RowKey 10 must no longer match "sqlite".
		sqlTris, _, _ := fts.ExtractMandatoryTrigrams("sqlite", false)
		sqlKeys, err := IntersectTrigrams(ctx, rtx, triID, sqlTris, TrigramOptions{})
		if err != nil || len(sqlKeys) != 0 {
			return fmt.Errorf("stale sqlite keys = %v, want empty (%w)", sqlKeys, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchAndIntersectConcurrentReadTxRace(t *testing.T) {
	p := openMemPager(t, true, 28, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerTrigram, FieldCount: 2})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"baseline", "ghala search"}},
			{RowKey: 2, Fields: []string{"second", "ghala storage"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 8)
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := p.View(ctx, func(rtx *pager.ReadTx) error {
					hits, err := Search(ctx, rtx, manifestID, "ghala", SearchOptions{
						ColumnNames: []string{"title", "body"},
						TopK:        5,
					})
					if err != nil {
						return err
					}
					if len(hits) < 2 {
						return fmt.Errorf("expected >= 2 hits, got %d", len(hits))
					}
					keys, err := IntersectTrigrams(
						ctx,
						rtx,
						manifestID,
						[]string{"gha", "hal", "ala"},
						TrigramOptions{},
					)
					if err != nil {
						return err
					}
					if len(keys) < 2 {
						return fmt.Errorf("expected >= 2 trigram keys, got %d", len(keys))
					}
					return nil
				})
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}

	for step := range 6 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(10 + step), Fields: []string{"concurrent", fmt.Sprintf("ghala step %d", step)}},
			}, nil); err != nil {
				return err
			}
			_, err := MaybeCompact(ctx, rw, manifestID)
			return err
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("writer step %d: %v", step, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reader error: %v", err)
	}
}

func hitKeys(hits []SearchHit) []int64 {
	out := make([]int64, len(hits))
	for i, h := range hits {
		out[i] = h.RowKey
	}
	return out
}

// bruteForceOracleSearch evaluates the parsed FTS AST linearly over groundTruth documents
// without Block-Max WAND or block directory skipping, using corpus stats & segment DF sums.
func bruteForceOracleSearch(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	groundTruth map[int64][]string,
	query string,
	opts SearchOptions,
) ([]SearchHit, error) {
	payloadLen, err := validateReader(ctx, r, manifestID)
	if err != nil {
		return nil, err
	}
	m, _, err := loadManifest(ctx, r, manifestID, payloadLen)
	if err != nil {
		return nil, err
	}
	if uint64(len(groundTruth)) != m.LiveDocCount {
		return nil, fmt.Errorf("oracle live doc mismatch: truth=%d manifest=%d", len(groundTruth), m.LiveDocCount)
	}
	mode := opts.Mode
	if mode == "" {
		mode = fts.ModeForgiving
	}
	parsed, err := fts.ParseQuery(query, fts.ParseOptions{
		Mode:           mode,
		Tokenizer:      m.Tokenizer,
		AllowedColumns: opts.ColumnNames,
	})
	if err != nil {
		return nil, err
	}
	if parsed.IsEmpty() {
		return nil, nil
	}

	fieldStats := make([]fts.FieldStats, m.FieldCount)
	for f := range m.FieldCount {
		var avg float64
		if m.LiveDocCount > 0 {
			avg = float64(m.TotalFieldLens[f]) / float64(m.LiveDocCount)
		}
		fieldStats[f] = fts.FieldStats{AvgFieldLen: avg, DocCount: m.LiveDocCount}
	}
	scorer, err := fts.NewBM25FScorer(fieldStats, fts.BM25FConfig{})
	if err != nil {
		return nil, err
	}

	// Collect segment dictionary DFs and all sorted dictionary terms.
	termDF := make(map[string]uint64)
	allTermsSet := make(map[string]struct{})
	for _, seg := range m.Segments {
		segBuf, _, err := readChain(
			ctx,
			r,
			seg.HeadPageID,
			page.KindFTSSegment,
			seg.PageCount,
			seg.StreamByteLen,
			payloadLen,
		)
		if err != nil {
			return nil, err
		}
		hdr, err := decodeSegmentHeader(segBuf, true)
		if err != nil {
			return nil, err
		}
		dict, _, err := decodeDictionary(segBuf, hdr)
		if err != nil {
			return nil, err
		}
		for _, de := range dict {
			termDF[de.Term] += uint64(de.DocFreq)
			allTermsSet[de.Term] = struct{}{}
		}
	}
	allTerms := make([]string, 0, len(allTermsSet))
	for t := range allTermsSet {
		allTerms = append(allTerms, t)
	}
	slices.Sort(allTerms)

	colIdx := make(map[string]int, len(opts.ColumnNames))
	for i, name := range opts.ColumnNames {
		colIdx[strings.ToLower(name)] = i
	}

	var hits []SearchHit
	for rk, fields := range groundTruth {
		ftokens, err := fts.TokenizeDocument(m.Tokenizer, fields)
		if err != nil {
			return nil, err
		}
		flens := make([]uint32, m.FieldCount)
		for f, ft := range ftokens {
			flens[f] = ft.Length
		}
		matched, score := evalOracleNode(
			parsed.Root,
			ftokens,
			flens,
			scorer,
			termDF,
			allTerms,
			colIdx,
			opts.Weights,
			m.Tokenizer,
		)
		if matched {
			hits = append(hits, SearchHit{RowKey: rk, Score: score})
		}
	}
	slices.SortFunc(hits, func(a, b SearchHit) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return cmp.Compare(a.RowKey, b.RowKey)
	})
	if opts.TopK > 0 && len(hits) > opts.TopK {
		hits = hits[:opts.TopK]
	}
	return hits, nil
}

func evalOracleNode(
	node fts.QueryNode,
	ftokens []fts.FieldTokens,
	flens []uint32,
	scorer *fts.BM25FScorer,
	termDF map[string]uint64,
	allTerms []string,
	colIdx map[string]int,
	weights []float64,
	tok fts.TokenizerKind,
) (bool, float64) {
	switch n := node.(type) {
	case *fts.TermNode:
		fFilter := -1
		if n.Column != "" {
			fFilter = colIdx[strings.ToLower(n.Column)]
		}
		if n.Prefix {
			var total float64
			matched := false
			for _, term := range allTerms {
				if !strings.HasPrefix(term, n.Term) {
					continue
				}
				m, s := evalOracleExactTerm(term, fFilter, ftokens, flens, scorer, termDF[term], weights)
				if m {
					matched = true
					total += s
				}
			}
			return matched, total
		}
		return evalOracleExactTerm(n.Term, fFilter, ftokens, flens, scorer, termDF[n.Term], weights)
	case *fts.PhraseNode:
		fFilter := -1
		if n.Column != "" {
			fFilter = colIdx[strings.ToLower(n.Column)]
		}
		if tok == fts.TokenizerTrigram {
			var total float64
			for _, t := range n.Terms {
				m, s := evalOracleExactTerm(t, fFilter, ftokens, flens, scorer, termDF[t], weights)
				if !m {
					return false, 0
				}
				total += s
			}
			return true, total
		}
		matchedPhrase := false
		for f, ft := range ftokens {
			if fFilter >= 0 && f != fFilter {
				continue
			}
			if oracleFieldHasPhrase(ft, n.Terms) {
				matchedPhrase = true
				break
			}
		}
		if !matchedPhrase {
			return false, 0
		}
		var total float64
		for _, t := range n.Terms {
			_, s := evalOracleExactTerm(t, fFilter, ftokens, flens, scorer, termDF[t], weights)
			total += s
		}
		return true, total
	case *fts.NotNode:
		m, _ := evalOracleNode(n.Child, ftokens, flens, scorer, termDF, allTerms, colIdx, weights, tok)
		return !m, 0
	case *fts.AndNode:
		var total float64
		for _, c := range n.Children {
			m, s := evalOracleNode(c, ftokens, flens, scorer, termDF, allTerms, colIdx, weights, tok)
			if !m {
				return false, 0
			}
			total += s
		}
		return true, total
	case *fts.OrNode:
		var total float64
		matched := false
		for _, c := range n.Children {
			m, s := evalOracleNode(c, ftokens, flens, scorer, termDF, allTerms, colIdx, weights, tok)
			if m {
				matched = true
				total += s
			}
		}
		return matched, total
	default:
		return false, 0
	}
}

func evalOracleExactTerm(
	term string,
	fFilter int,
	ftokens []fts.FieldTokens,
	flens []uint32,
	scorer *fts.BM25FScorer,
	df uint64,
	weights []float64,
) (bool, float64) {
	if df == 0 {
		return false, 0
	}
	tfs := make([]uint32, len(ftokens))
	matched := false
	for f, ft := range ftokens {
		if fFilter >= 0 && f != fFilter {
			continue
		}
		if tf := ft.Freqs[term]; tf > 0 {
			tfs[f] = tf
			matched = true
		}
	}
	if !matched {
		return false, 0
	}
	return true, scorer.ScoreTerm(df, tfs, flens, weights)
}

func oracleFieldHasPhrase(ft fts.FieldTokens, terms []string) bool {
	if len(terms) == 0 || len(ft.Tokens) < len(terms) {
		return false
	}
	for i := 0; i <= len(ft.Tokens)-len(terms); i++ {
		ok := true
		for j := range terms {
			if ft.Tokens[i+j].Term != terms[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

type mockDocPosting struct {
	rk    int64
	score float64
}

type mockBlock struct {
	maxRK int64
	ub    float64
}

type mockClauseCursor struct {
	docs      []mockDocPosting
	blocks    []mockBlock
	pos       int
	exhausted bool
}

func newMockClauseCursor(docs []mockDocPosting, blocks []mockBlock) *mockClauseCursor {
	return &mockClauseCursor{docs: docs, blocks: blocks, pos: -1}
}

func (m *mockClauseCursor) curDoc() (int64, bool) {
	if m.exhausted || m.pos < 0 || m.pos >= len(m.docs) {
		return 0, false
	}
	return m.docs[m.pos].rk, true
}

func (m *mockClauseCursor) skipTo(target int64) bool {
	if m.exhausted {
		return false
	}
	start := max(m.pos, 0)
	for i := start; i < len(m.docs); i++ {
		if m.docs[i].rk >= target {
			m.pos = i
			return true
		}
	}
	m.exhausted = true
	return false
}

func (m *mockClauseCursor) skipToEOF() {
	m.exhausted = true
	m.pos = len(m.docs)
}

func (m *mockClauseCursor) next() bool {
	if m.exhausted {
		return false
	}
	m.pos++
	if m.pos >= len(m.docs) {
		m.exhausted = true
		return false
	}
	return true
}

func (m *mockClauseCursor) score() float64 {
	return m.docs[m.pos].score
}

func (m *mockClauseCursor) maxScore() float64 {
	var ub float64
	for _, b := range m.blocks {
		if b.ub > ub {
			ub = b.ub
		}
	}
	return ub
}

func (m *mockClauseCursor) blockMaxAt(docID int64) (float64, int64) {
	if m.exhausted {
		return 0, math.MaxInt64
	}
	if m.pos >= 0 && m.pos < len(m.docs) && m.docs[m.pos].rk > docID {
		return 0, m.docs[m.pos].rk - 1
	}
	for _, b := range m.blocks {
		if b.maxRK >= docID {
			return b.ub, b.maxRK
		}
	}
	return 0, math.MaxInt64
}

func (m *mockClauseCursor) estDocs() uint64 { return uint64(len(m.docs)) }
func (m *mockClauseCursor) lastErr() error  { return nil }

func TestRunOrBMWSkewedFloatSummationOrder(t *testing.T) {
	const bigScore = float64(1 << 53) // 2^53: ULP is 2.0, half-ULP is 1.0
	const smallScore = 1.1            // rounds up by +2.0 when added onto 2^53, sums to 4.4 before +2^53

	// Clause 0 (AST idx=0, bigScore): matches doc 1 and doc 20.
	// Clauses 1..4 (AST idx=1..4, smallScore): match doc 1 (1..3 only -> total 2^53+6), doc 10, and doc 20 (all 4 -> total 2^53+8).
	// Clause 5 (AST idx=5): matches doc 10 in block 0 (ub=0.5), has empty-ub block [20..20] (ub=0), and block [21..21] (ub=bigScore+10)
	// so at pivotDoc=10, active order is [c1..c5(rk=10), c0(rk=20)], forcing coalescePruneZone to evaluate doc 20 in non-AST order!
	c0 := newMockClauseCursor(
		[]mockDocPosting{{1, bigScore}, {20, bigScore}},
		[]mockBlock{{20, bigScore}},
	)
	smallDocs := []mockDocPosting{{1, smallScore}, {10, smallScore}, {20, smallScore}}
	smallDocsNo1 := []mockDocPosting{{10, smallScore}, {20, smallScore}}
	smallBlocks := []mockBlock{{20, smallScore}}
	c5 := newMockClauseCursor(
		[]mockDocPosting{{10, 0.5}, {21, bigScore + 10}},
		[]mockBlock{{19, 0.5}, {20, 0.0}, {21, bigScore + 10}},
	)

	oc := newOrCursor([]clauseCursor{
		c0,
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocsNo1, smallBlocks),
		c5,
	})

	hits, err := runOrBMW(t.Context(), oc, 1, nil)
	if err != nil {
		t.Fatalf("runOrBMW: %v", err)
	}
	wantScore := bigScore + 10.0
	if len(hits) != 1 || hits[0].RowKey != 21 || hits[0].Score != wantScore {
		t.Fatalf("runOrBMW skewed float order got %+v, want [{RowKey:21 Score:%v}]", hits, wantScore)
	}

	// Also verify doc 20 beats doc 1 when c5 has no doc 21 (only ub=bigScore+10 in trailing block [21..21] that never actually matches):
	c5No21 := newMockClauseCursor(
		[]mockDocPosting{{10, 0.5}},
		[]mockBlock{{19, 0.5}, {20, 0.0}, {21, bigScore + 10}},
	)
	oc2 := newOrCursor([]clauseCursor{
		newMockClauseCursor([]mockDocPosting{{1, bigScore}, {20, bigScore}}, []mockBlock{{20, bigScore}}),
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocs, smallBlocks),
		newMockClauseCursor(smallDocsNo1, smallBlocks),
		c5No21,
	})
	hits2, err := runOrBMW(t.Context(), oc2, 1, nil)
	if err != nil {
		t.Fatalf("runOrBMW doc 20: %v", err)
	}
	if len(hits2) != 1 || hits2[0].RowKey != 20 || hits2[0].Score != bigScore+8.0 {
		t.Fatalf("runOrBMW skewed doc 20 got %+v, want [{RowKey:20 Score:%v}]", hits2, bigScore+8.0)
	}

	// Pivot selection float64 summation order: idx=0 has 2^53 at rk=1,20; idx=1..7 have 1.01 at rk=1,10,20;
	// idx=8 has 1.01 at rk=10,20. In AST order doc 1 scores 2^53+14 and doc 20 scores 2^53+16,
	// whereas summing idx=1..8 before idx=0 yields 2^53+8 < 2^53+14!
	const pSmall = 1.01
	pClauses := make([]clauseCursor, 9)
	pClauses[0] = newMockClauseCursor(
		[]mockDocPosting{{1, bigScore}, {20, bigScore}},
		[]mockBlock{{20, bigScore}},
	)
	for i := 1; i <= 7; i++ {
		pClauses[i] = newMockClauseCursor(
			[]mockDocPosting{{1, pSmall}, {10, pSmall}, {20, pSmall}},
			[]mockBlock{{20, pSmall}},
		)
	}
	pClauses[8] = newMockClauseCursor(
		[]mockDocPosting{{10, pSmall}, {20, pSmall}},
		[]mockBlock{{20, pSmall}},
	)
	hits3, err := runOrBMW(t.Context(), newOrCursor(pClauses), 1, nil)
	if err != nil {
		t.Fatalf("runOrBMW pivot order: %v", err)
	}
	if len(hits3) != 1 || hits3[0].RowKey != 20 || hits3[0].Score != bigScore+16.0 {
		t.Fatalf("runOrBMW pivot summation order got %+v, want [{RowKey:20 Score:%v}]", hits3, bigScore+16.0)
	}
}

func TestSearchCorruptNonMonotonicBlockMaxRowKey(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		pad := strings.Repeat("pad ", 20)
		docs := make([]Document, 140)
		for i := range docs {
			if i < 3 {
				docs[i] = Document{RowKey: int64(i + 1), Fields: []string{"mono rare rare rare"}}
			} else {
				docs[i] = Document{RowKey: int64(i + 1), Fields: []string{"mono " + pad}}
			}
		}
		return FlushSegment(ctx, rw, manifestID, docs, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var segHeadID page.ID
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		visited, _, err := Verify(ctx, rtx, manifestID)
		if err != nil {
			return err
		}
		segHeadID = visited[1]
		return nil
	}); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	// Corrupt block 1's MaxRowKey <= block 0's MaxRowKey ("mono" has 1 block-0 entry skipped by TopK=3?
	// Use a 2-term OR where "rare" fills TopK=3 and "mono" block 1 is skipped without decodeBlock!).
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := rw.Savepoint(ctx, "corrupt_block"); err != nil {
			return err
		}
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		pl := w.Payload()
		blockDirOff := int(binary.LittleEndian.Uint64(pl[56:64]))
		entrySize := blockDirFixedSize + fieldBlockBoundSize*1
		b0Max := binary.LittleEndian.Uint64(pl[blockDirOff : blockDirOff+8])
		binary.LittleEndian.PutUint64(pl[blockDirOff+entrySize:blockDirOff+entrySize+8], b0Max)
		w.Release()

		// Direct cursor construction must reject non-monotonic block MaxRowKey immediately before any decodeBlock.
		payloadLen := rw.UsableSize() - page.EnvelopeSize
		m, _, err := loadManifest(ctx, rw, manifestID, payloadLen)
		if err != nil {
			return err
		}
		segs, vis, err := loadSearchSegments(ctx, rw, m, payloadLen, &searchStats{})
		if err != nil {
			return err
		}
		if err := segs[0].loadDictionary(); err != nil {
			return err
		}
		de, found := segs[0].findTerm("mono")
		if !found {
			return errors.New("mono not found")
		}
		if _, _, err := newSegTermCursor(
			segs[0],
			vis,
			nil,
			nil,
			de,
			uint64(de.DocFreq),
			nil,
		); !errors.Is(
			err,
			ErrCorruptIndex,
		) {
			return fmt.Errorf("newSegTermCursor non-monotonic MaxRowKey: got %w, want ErrCorruptIndex", err)
		}

		if err := rw.RollbackTo(ctx, "corrupt_block"); err != nil {
			return err
		}
		return rw.ReleaseSavepoint("corrupt_block")
	}); err != nil {
		t.Fatal(err)
	}

	// Direct decodeBlock check: entries[0].RowKey <= blocks[b-1].MaxRowKey must return ErrCorruptIndex.
	_, termInputs, err := buildSegmentInputs(fts.TokenizerWords, 1, []Document{
		{RowKey: 1, Fields: []string{"mono"}},
		{RowKey: 2, Fields: []string{"mono"}},
	})
	if err != nil {
		t.Fatalf("buildSegmentInputs: %v", err)
	}
	block0Bytes := encodePostingBlock(nil, termInputs[0].Postings[:1], fts.TokenizerWords)
	block1Bytes := encodePostingBlock(
		nil,
		termInputs[0].Postings[:1],
		fts.TokenizerWords,
	) // RowKey=1 <= block 0 MaxRowKey=1!
	stream := make([]byte, segmentHeaderSize+len(block0Bytes)+len(block1Bytes))
	copy(stream[segmentHeaderSize:], block0Bytes)
	copy(stream[segmentHeaderSize+len(block0Bytes):], block1Bytes)
	ss := &searchSegment{
		hdr: segmentHeader{
			Tokenizer:      fts.TokenizerWords,
			FieldCount:     1,
			PostingsOffset: segmentHeaderSize,
			TotalByteLen:   uint64(len(stream)),
		},
		prefixBuf: stream,
		stats:     &searchStats{},
	}
	sc := &segTermCursor{
		seg: ss,
		de:  dictEntry{Term: "mono", DocFreq: BlockSize + 1},
		blocks: []blockDirEntry{
			{MaxRowKey: 1, PostingsRelOffset: 0, PostingsLen: uint32(len(block0Bytes))},
			{MaxRowKey: 1, PostingsRelOffset: uint64(len(block0Bytes)), PostingsLen: uint32(len(block1Bytes))},
		},
		decodedBlockIdx: -1,
	}
	if err := sc.decodeBlock(1); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeBlock overlapping RowKey <= prev block MaxRowKey: got %v, want ErrCorruptIndex", err)
	}
	// Separate test for entries[last].RowKey != be.MaxRowKey (block 0 isolates line 115 from line 118).
	scMismatch := &segTermCursor{
		seg: ss,
		de:  dictEntry{Term: "mono", DocFreq: 1},
		blocks: []blockDirEntry{
			{MaxRowKey: 99, PostingsRelOffset: 0, PostingsLen: uint32(len(block0Bytes))},
		},
		decodedBlockIdx: -1,
	}
	if err := scMismatch.decodeBlock(0); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeBlock MaxRowKey mismatch: got %v, want ErrCorruptIndex", err)
	}
}

func TestSearchAndIntersectFourSegmentLifecycle(t *testing.T) {
	p := openMemPager(t, true, 28, pager.MinCacheFrames)
	ctx := t.Context()

	var wordsID, triID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		wordsID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		if err != nil {
			return err
		}
		triID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerTrigram, FieldCount: 2})
		if err != nil {
			return err
		}
		// Segment 1: insert docs 1, 2, 3.
		s1 := []Document{
			{RowKey: 1, Fields: []string{"alpha baseline", "common text"}},
			{RowKey: 2, Fields: []string{"alpha original", "target token"}},
			{RowKey: 3, Fields: []string{"alpha third", "remove soon"}},
		}
		if err := FlushSegment(ctx, rw, wordsID, s1, nil); err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, triID, s1, nil); err != nil {
			return err
		}
		// Segment 2: update doc 2 (shadows Segment 1 doc 2).
		s2 := []Document{
			{RowKey: 2, Fields: []string{"alpha updated", "fresh content"}},
		}
		if err := FlushSegment(ctx, rw, wordsID, s2, []int64{2}); err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, triID, s2, []int64{2}); err != nil {
			return err
		}
		// Segment 3: tombstone docs 2 and 3.
		if err := FlushSegment(ctx, rw, wordsID, nil, []int64{2, 3}); err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, triID, nil, []int64{2, 3}); err != nil {
			return err
		}
		// Segment 4: re-insert doc 2 with distinct payload.
		s4 := []Document{
			{RowKey: 2, Fields: []string{"alpha reborn", "final payload"}},
		}
		if err := FlushSegment(ctx, rw, wordsID, s4, nil); err != nil {
			return err
		}
		return FlushSegment(ctx, rw, triID, s4, nil)
	}); err != nil {
		t.Fatalf("4-segment setup: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		// Words Search: live docs are {1, 2}; doc 3 is tombstoned; old text of doc 2 ("original", "updated") must not match.
		hits, err := Search(ctx, rtx, wordsID, "alpha", SearchOptions{Mode: fts.ModeStrict, TopK: 10})
		if err != nil {
			return err
		}
		got := hitKeys(hits)
		slices.Sort(got)
		if !slices.Equal(got, []int64{1, 2}) {
			return fmt.Errorf("4-seg Search(alpha) = %v, want [1 2]", got)
		}
		for _, stale := range []string{"original", "updated", "remove"} {
			staleHits, err := Search(ctx, rtx, wordsID, stale, SearchOptions{Mode: fts.ModeStrict})
			if err != nil || len(staleHits) != 0 {
				return fmt.Errorf("4-seg stale Search(%q) = (%v, %w), want empty", stale, staleHits, err)
			}
		}
		rebornHits, err := Search(ctx, rtx, wordsID, "reborn", SearchOptions{Mode: fts.ModeStrict})
		if err != nil || !slices.Equal(hitKeys(rebornHits), []int64{2}) {
			return fmt.Errorf("4-seg Search(reborn) = (%v, %w), want [2]", rebornHits, err)
		}

		// Trigram Search & IntersectTrigrams (with duplicate trigrams in input slice).
		triHits, err := Search(ctx, rtx, triID, "alpha", SearchOptions{Mode: fts.ModeStrict, TopK: 10})
		if err != nil {
			return err
		}
		gotTri := hitKeys(triHits)
		slices.Sort(gotTri)
		if !slices.Equal(gotTri, []int64{1, 2}) {
			return fmt.Errorf("4-seg trigram Search(alpha) = %v, want [1 2]", gotTri)
		}

		dupTris := []string{"alp", "lph", "pha", "alp", "lph"}
		triKeys, err := IntersectTrigrams(ctx, rtx, triID, dupTris, TrigramOptions{})
		if err != nil || !slices.Equal(triKeys, []int64{1, 2}) {
			return fmt.Errorf("4-seg IntersectTrigrams(dup alpha) = (%v, %w), want [1 2]", triKeys, err)
		}
		rebTris, _, _ := fts.ExtractMandatoryTrigrams("reborn", false)
		rebKeys, err := IntersectTrigrams(ctx, rtx, triID, append(rebTris, rebTris...), TrigramOptions{})
		if err != nil || !slices.Equal(rebKeys, []int64{2}) {
			return fmt.Errorf("4-seg IntersectTrigrams(reborn) = (%v, %w), want [2]", rebKeys, err)
		}
		staleTris, _, _ := fts.ExtractMandatoryTrigrams("updated", false)
		staleKeys, err := IntersectTrigrams(ctx, rtx, triID, staleTris, TrigramOptions{})
		if err != nil || len(staleKeys) != 0 {
			return fmt.Errorf("4-seg stale IntersectTrigrams(updated) = (%v, %w), want empty", staleKeys, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearch_AllowedFieldsRestriction(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()
	var mid page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		mid, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 3})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, mid, []Document{
			{RowKey: 1, Fields: []string{"jazz radio", "quiet", "other"}},
			{RowKey: 2, Fields: []string{"quiet", "jazz lounge", "other"}},
			{RowKey: 3, Fields: []string{"quiet", "other", "jazz only in third"}},
			{RowKey: 4, Fields: []string{"bebop jazz", "bebop", "bebop"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		hits, err := Search(ctx, rtx, mid, "jazz", SearchOptions{
			ColumnNames:   []string{"title", "summary", "body"},
			AllowedFields: []bool{true, true, false},
			Mode:          fts.ModeStrict,
		})
		if err != nil {
			return err
		}
		got := hitKeys(hits)
		slices.Sort(got)
		if !slices.Equal(got, []int64{1, 2, 4}) {
			return fmt.Errorf("AllowedFields [t,t,f] hits = %v, want [1 2 4]", got)
		}

		// Phrase query restricted to {title, summary} must not match field 2 ("body").
		phraseHits, err := Search(ctx, rtx, mid, `"jazz only"`, SearchOptions{
			ColumnNames:   []string{"title", "summary", "body"},
			AllowedFields: []bool{true, true, false},
			Mode:          fts.ModeStrict,
		})
		if err != nil {
			return err
		}
		if len(phraseHits) != 0 {
			return fmt.Errorf("phrase hits in disallowed field = %v, want empty", phraseHits)
		}

		// Invalid AllowedFields length -> ErrInvalidArgument.
		if _, err := Search(ctx, rtx, mid, "jazz", SearchOptions{
			AllowedFields: []bool{true},
		}); !errors.Is(err, ErrInvalidArgument) {
			return fmt.Errorf("bad AllowedFields len err = %w, want ErrInvalidArgument", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type failingPageReader struct {
	pager.PageReader
	failID page.ID
	err    error
}

func (f *failingPageReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	if id == f.failID {
		return pager.PageView{}, f.err
	}
	return f.PageReader.ReadPage(ctx, id)
}

func TestSearchPrefixExpansionCapNotNodeAndOrphanOwner(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	var mid page.ID
	var err error
	if err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		mid, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		var b strings.Builder
		for i := range 1025 {
			if i > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, "p%d", i)
		}
		return FlushSegment(ctx, rw, mid, []Document{{RowKey: 1, Fields: []string{b.String()}}}, nil)
	}); err != nil {
		t.Fatalf("setup prefix cap: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := Search(ctx, rtx, mid, "p*", SearchOptions{
			ColumnNames: []string{"body"},
			Mode:        fts.ModeStrict,
		}); !errors.Is(err, fts.ErrInvalidQuery) {
			return fmt.Errorf("prefix > 1024 err = %w, want fts.ErrInvalidQuery", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Defensive *fts.NotNode rejection in queryCompiler.compile.
	qc := &queryCompiler{}
	if _, _, err := qc.compile(&fts.NotNode{Child: &fts.TermNode{Term: "a"}}); !errors.Is(err, fts.ErrInvalidQuery) {
		t.Fatalf("compile(NotNode) = %v, want fts.ErrInvalidQuery", err)
	}
	if _, _, err := qc.compile(&fts.OrNode{Children: []fts.QueryNode{
		&fts.NotNode{Child: &fts.TermNode{Term: "a"}},
	}}); !errors.Is(err, fts.ErrInvalidQuery) {
		t.Fatalf("compile(OrNode[NotNode]) = %v, want fts.ErrInvalidQuery", err)
	}

	// visibilityResolver.isVisible must use comma-ok and NOT alias absent RowKeys to seg 0.
	vr := &visibilityResolver{owner: map[int64]int{1: 0}}
	if vr.isVisible(0, 999) {
		t.Fatalf("isVisible(0, 999) = true for absent RowKey, want false")
	}
}

func TestSearchFaultInjectionAndOpenSearchSegmentEmptyTerms(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	var mid page.ID
	var segHead page.ID
	var err error
	if err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		mid, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		docs := make([]Document, 160)
		for i := range docs {
			docs[i] = Document{RowKey: int64(i + 1), Fields: []string{"alpha beta"}}
		}
		if err := FlushSegment(ctx, rw, mid, docs, nil); err != nil {
			return err
		}
		pl, err := validateReader(ctx, rw, mid)
		if err != nil {
			return err
		}
		m, _, err := loadManifest(ctx, rw, mid, pl)
		if err != nil {
			return err
		}
		segHead = m.Segments[0].HeadPageID
		return nil
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	boom := errors.New("injected read failure")
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		fr := &failingPageReader{PageReader: rtx, failID: segHead, err: boom}
		if _, err := Search(ctx, fr, mid, "alpha", SearchOptions{
			ColumnNames: []string{"body"},
			TopK:        5,
		}); !errors.Is(err, boom) {
			return fmt.Errorf("Search injected error = %w, want %q", err, boom.Error())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Valid-header segment with DocCount>0, TermCount==0 and non-empty trailing dict/postings bytes.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		pl := rw.UsableSize() - page.EnvelopeSize
		docs := []docMetaEntry{{RowKey: 1, FieldLens: []uint32{5}}}
		base, err := encodeSegment(77, fts.TokenizerWords, 1, docs, nil, nil)
		if err != nil {
			return err
		}
		bad := append(append([]byte(nil), base...), 0xAA, 0xBB)
		binary.LittleEndian.PutUint64(bad[72:80], uint64(len(bad))) // TotalByteLen
		head, pc, err := writeNewChain(ctx, rw, page.KindFTSSegment, bad, pl)
		if err != nil {
			return err
		}
		meta := segmentMeta{
			SegmentID:     77,
			DocCount:      1,
			HeadPageID:    head,
			PageCount:     pc,
			StreamByteLen: uint64(len(bad)),
		}
		m := &manifest{FieldCount: 1, Tokenizer: fts.TokenizerWords, LiveDocCount: 1, Segments: []segmentMeta{meta}}
		_, err = openSearchSegment(ctx, rw, m, meta, 0, pl, &searchStats{})
		if !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("openSearchSegment trailing garbage err = %w, want ErrCorruptIndex", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIntersectTrigramsMultiBlockLeapfrog(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	var mid page.ID
	var err error
	if err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		mid, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerTrigram, FieldCount: 1})
		if err != nil {
			return err
		}
		docs := make([]Document, 0, 320)
		for i := range 320 {
			rk := int64(i + 1)
			switch {
			case i%10 == 0:
				docs = append(docs, Document{RowKey: rk, Fields: []string{"aaa bbb"}})
			case i%2 == 0:
				docs = append(docs, Document{RowKey: rk, Fields: []string{"aaa"}})
			default:
				docs = append(docs, Document{RowKey: rk, Fields: []string{"bbb"}})
			}
		}
		return FlushSegment(ctx, rw, mid, docs, nil)
	}); err != nil {
		t.Fatalf("setup leapfrog: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		got, err := IntersectTrigrams(ctx, rtx, mid, []string{"aaa", "bbb"}, TrigramOptions{})
		if err != nil {
			return err
		}
		var want []int64
		for i := range 320 {
			if i%10 == 0 {
				want = append(want, int64(i+1))
			}
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("leapfrog got len=%d want len=%d", len(got), len(want))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
