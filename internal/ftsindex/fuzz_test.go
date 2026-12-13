package ftsindex

import (
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func sortedHitRowKeys(hits []SearchHit) []int64 {
	keys := make([]int64, len(hits))
	for i, h := range hits {
		keys[i] = h.RowKey
	}
	slices.Sort(keys)
	return keys
}

func FuzzFTSCodecDecode(f *testing.F) {
	m := &manifest{
		Tokenizer:      fts.TokenizerWords,
		FieldCount:     2,
		LiveDocCount:   1,
		NextSegmentID:  2,
		TotalFieldLens: []uint64{3, 2},
	}
	if encMan, err := encodeManifest(m); err == nil {
		f.Add(encMan, true, uint32(10))
	}
	if seg, err := encodeSegment(1, fts.TokenizerWords, 2, []docMetaEntry{
		{RowKey: 1, FieldLens: []uint32{2, 2}},
	}, nil, []termBuildInput{
		{
			Term: "hello",
			Postings: []postingEntry{
				{RowKey: 1, Fields: []postingField{{FieldIdx: 0, TF: 1, Positions: []uint32{0}}}},
			},
		},
	}); err == nil {
		f.Add(seg, true, uint32(10))
	}
	f.Add([]byte("hello OR \"fast engine\" AND -spam"), false, uint32(4))

	f.Fuzz(func(t *testing.T, raw []byte, strict bool, totalPages uint32) {
		mode := fts.ModeForgiving
		if strict {
			mode = fts.ModeStrict
		}
		q := strings.ToValidUTF8(string(raw), " ")
		if len(q) > 512 {
			q = q[:512]
		}
		_, _ = fts.ParseQueryWithOptions(q, fts.ParseOptions{
			Mode:           mode,
			Tokenizer:      fts.TokenizerWords,
			AllowedColumns: []string{"title", "body"},
		})
		_, _ = fts.ParseQueryWithOptions(q, fts.ParseOptions{
			Mode:      mode,
			Tokenizer: fts.TokenizerTrigram,
		})

		_, _ = decodeManifest(raw, totalPages, page.ID(2))
		hdr, err := decodeSegmentHeader(raw, strict)
		if err != nil {
			return
		}
		if uint64(len(raw)) >= hdr.TotalByteLen {
			_, _, _ = decodeDocMetaAndTombstones(raw, hdr)
			dict, totalBlocks, derr := decodeDictionary(raw, hdr)
			if derr == nil {
				blocks, berr := decodeBlockDirectory(raw, hdr, totalBlocks)
				if berr == nil {
					for _, de := range dict {
						for blkIdx := de.BlockStartIdx; blkIdx < de.BlockStartIdx+de.BlockCount && int(blkIdx) < len(blocks); blkIdx++ {
							blk := blocks[blkIdx]
							start := hdr.PostingsOffset + blk.PostingsRelOffset
							end := start + uint64(blk.PostingsLen)
							if end <= uint64(len(raw)) {
								rem := int(de.DocFreq) - int(blkIdx-de.BlockStartIdx)*BlockSize
								docCnt := min(BlockSize, max(rem, 1))
								_, _ = decodePostingBlock(raw[start:end], docCnt, hdr.Tokenizer, hdr.FieldCount)
							}
						}
					}
				}
			}
		}
	})
}

func FuzzFTSSearchInvariants(f *testing.F) {
	f.Add([]byte("alpha beta"), []byte("beta gamma"), []byte("alpha"), false)
	f.Add([]byte("ghala storage engine"), []byte("wal mvcc"), []byte("storage"), true)
	f.Add([]byte("apple"), []byte("banana"), []byte("banana delta"), false)

	f.Fuzz(func(t *testing.T, doc1, doc2, queryBytes []byte, useTrigram bool) {
		ctx := t.Context()
		tok := fts.TokenizerWords
		if useTrigram {
			tok = fts.TokenizerTrigram
		}

		s1Raw := string(doc1[:min(len(doc1), 256)])
		s1 := strings.ToValidUTF8(s1Raw, " ")
		s2Raw := string(doc2[:min(len(doc2), 256)])
		s2 := strings.ToValidUTF8(s2Raw, " ")
		qRaw := string(queryBytes[:min(len(queryBytes), 128)])
		q := strings.ToValidUTF8(qRaw, " ")

		p := openMemPager(t, false, 0, pager.MinCacheFrames)
		wtx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		manifestID, err := Create(ctx, wtx, Config{Tokenizer: tok, FieldCount: 2})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		docs := []Document{
			{RowKey: 10, Fields: []string{s1, s2}},
			{RowKey: 20, Fields: []string{s2, "common term"}},
		}
		if err := FlushSegment(ctx, wtx, manifestID, docs, nil); err != nil {
			t.Fatalf("FlushSegment: %v", err)
		}
		if err := FlushSegment(ctx, wtx, manifestID, []Document{
			{RowKey: 30, Fields: []string{"delta epsilon", s1}},
		}, []int64{20}); err != nil {
			t.Fatalf("FlushSegment tombstone: %v", err)
		}
		if err := wtx.Commit(ctx); err != nil {
			t.Fatalf("Commit: %v", err)
		}

		verifyPageAccounting(t, p, manifestID, true)

		rtx, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead: %v", err)
		}
		hits, err := Search(ctx, rtx, manifestID, q, SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			TopK:        10,
		})
		rtx.Close()
		if err != nil {
			t.Fatalf("Search forgiving: %v", err)
		}

		for i, h := range hits {
			if h.RowKey == 20 {
				t.Fatalf("deleted tombstone RowKey=20 returned in hits: %+v", hits)
			}
			if i > 0 {
				prev := hits[i-1]
				if h.Score > prev.Score || (h.Score == prev.Score && h.RowKey <= prev.RowKey) {
					t.Fatalf("hits not ordered (Score DESC, RowKey ASC): %+v", hits)
				}
			}
		}

		// Compact and assert matching RowKey set stays identical (BM25F ties/IDF may shift after tombstone purge).
		cwtx, err := p.BeginWrite(ctx)
		if err != nil {
			t.Fatalf("BeginWrite compact: %v", err)
		}
		if err := CompactAll(ctx, cwtx, manifestID); err != nil {
			t.Fatalf("CompactAll: %v", err)
		}
		if err := cwtx.Commit(ctx); err != nil {
			t.Fatalf("Commit compact: %v", err)
		}

		rtx2, err := p.BeginRead()
		if err != nil {
			t.Fatalf("BeginRead after compact: %v", err)
		}
		hits2, err := Search(ctx, rtx2, manifestID, q, SearchOptions{
			Mode:        fts.ModeForgiving,
			ColumnNames: []string{"title", "body"},
			TopK:        10,
		})
		rtx2.Close()
		if err != nil {
			t.Fatalf("Search after compact: %v", err)
		}
		keys1 := sortedHitRowKeys(hits)
		keys2 := sortedHitRowKeys(hits2)
		if !slices.Equal(keys1, keys2) {
			t.Fatalf("compact changed hit RowKey set: before=%v after=%v", keys1, keys2)
		}
	})
}
