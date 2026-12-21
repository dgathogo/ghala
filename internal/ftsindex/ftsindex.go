package ftsindex

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

// Create allocates and initializes a new KindFTSManifest root page (and continuation
// pages when FieldCount exceeds one page's capacity) inside an internal savepoint.
func Create(ctx context.Context, rw pager.PageReadWriter, cfg Config) (page.ID, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if rw == nil {
		return 0, fmt.Errorf("%w: nil PageReadWriter", ErrInvalidArgument)
	}
	payloadLen, err := validateUsableSize(rw.UsableSize())
	if err != nil {
		return 0, err
	}
	tok, err := fts.ParseTokenizerKind(string(cfg.Tokenizer))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if cfg.FieldCount < 1 || cfg.FieldCount > MaxFields {
		return 0, fmt.Errorf("%w: FieldCount %d out of [1, %d]", ErrInvalidArgument, cfg.FieldCount, MaxFields)
	}

	m := &manifest{
		Tokenizer:      tok,
		FieldCount:     cfg.FieldCount,
		LiveDocCount:   0,
		NextSegmentID:  1,
		TotalFieldLens: make([]uint64, cfg.FieldCount),
	}
	data, err := encodeManifest(m)
	if err != nil {
		return 0, err
	}

	var manifestID page.ID
	err = pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		id, _, writeErr := writeNewChain(ctx, rw, page.KindFTSManifest, data, payloadLen)
		if writeErr != nil {
			return writeErr
		}
		manifestID = id
		return nil
	})
	if err != nil {
		return 0, err
	}
	return manifestID, nil
}

// FlushSegment writes a new immutable KindFTSSegment from docs and tombstones and updates
// the manifest atomically under an internal savepoint.
func FlushSegment(
	ctx context.Context,
	rw pager.PageReadWriter,
	manifestID page.ID,
	docs []Document,
	tombstones []int64,
) error {
	payloadLen, err := validateReader(ctx, rw, manifestID)
	if err != nil {
		return err
	}
	m, contIDs, err := loadManifest(ctx, rw, manifestID, payloadLen)
	if err != nil {
		return err
	}
	if len(docs) == 0 && len(tombstones) == 0 {
		return nil
	}

	dedupDocs, err := deduplicateAndValidateDocs(docs, m.FieldCount)
	if err != nil {
		return err
	}
	dedupTombs := deduplicateTombstones(tombstones, dedupDocs)

	queryKeys := make([]int64, 0, len(dedupDocs)+len(dedupTombs))
	for _, d := range dedupDocs {
		queryKeys = append(queryKeys, d.RowKey)
	}
	queryKeys = append(queryKeys, dedupTombs...)

	shadowed, err := resolveLiveKeysInSegments(ctx, rw, m, m.Segments, queryKeys, payloadLen)
	if err != nil {
		return err
	}

	effectiveTombs := make([]int64, 0, len(dedupTombs))
	for _, rk := range dedupTombs {
		if _, wasLive := shadowed[rk]; wasLive {
			effectiveTombs = append(effectiveTombs, rk)
		}
	}
	if len(dedupDocs) == 0 && len(effectiveTombs) == 0 {
		return nil
	}

	docMetas, termInputs, err := buildSegmentInputs(m.Tokenizer, m.FieldCount, dedupDocs)
	if err != nil {
		return err
	}

	// Update LiveDocCount and TotalFieldLens accurately for shadowed & newly inserted docs.
	for _, oldLens := range shadowed {
		if m.LiveDocCount == 0 {
			return ErrCorruptIndex
		}
		m.LiveDocCount--
		for f := range m.FieldCount {
			if m.TotalFieldLens[f] < uint64(oldLens[f]) {
				return ErrCorruptIndex
			}
			m.TotalFieldLens[f] -= uint64(oldLens[f])
		}
	}
	for _, dm := range docMetas {
		m.LiveDocCount++
		for f := range m.FieldCount {
			m.TotalFieldLens[f] += uint64(dm.FieldLens[f])
		}
	}

	if m.NextSegmentID >= math.MaxUint64-1 {
		return ErrCorruptIndex
	}
	segID := m.NextSegmentID
	m.NextSegmentID++

	segBytes, err := encodeSegment(segID, m.Tokenizer, m.FieldCount, docMetas, effectiveTombs, termInputs)
	if err != nil {
		return err
	}

	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		headID, pageCount, err := writeNewChain(ctx, rw, page.KindFTSSegment, segBytes, payloadLen)
		if err != nil {
			return err
		}
		m.Segments = append(m.Segments, segmentMeta{
			SegmentID:      segID,
			Tier:           0,
			DocCount:       uint32(len(docMetas)),
			TombstoneCount: uint32(len(effectiveTombs)),
			HeadPageID:     headID,
			PageCount:      pageCount,
			StreamByteLen:  uint64(len(segBytes)),
		})
		mBytes, err := encodeManifest(m)
		if err != nil {
			return err
		}
		return rewriteManifestChain(ctx, rw, manifestID, contIDs, mBytes, payloadLen)
	})
}

// MaybeCompact runs dead-ratio or tiered compaction when triggered and returns true if compaction ran.
func MaybeCompact(ctx context.Context, rw pager.PageReadWriter, manifestID page.ID) (bool, error) {
	payloadLen, err := validateReader(ctx, rw, manifestID)
	if err != nil {
		return false, err
	}
	m, contIDs, err := loadManifest(ctx, rw, manifestID, payloadLen)
	if err != nil {
		return false, err
	}
	if len(m.Segments) == 0 {
		return false, nil
	}

	var totalDocs uint64
	var totalTombs uint64
	for _, s := range m.Segments {
		totalDocs += uint64(s.DocCount)
		totalTombs += uint64(s.TombstoneCount)
	}
	totalEntries := totalDocs + totalTombs
	if totalEntries > 0 && totalEntries >= m.LiveDocCount {
		deadEntries := totalEntries - m.LiveDocCount
		if deadEntries*100 >= totalEntries*CompactionDeadRatioPercent {
			targetTier := maxTier(m.Segments)
			if len(m.Segments) > 1 && targetTier < math.MaxUint8 {
				targetTier++
			}
			err := compactRange(ctx, rw, manifestID, m, contIDs, 0, len(m.Segments)-1, targetTier, payloadLen)
			if err != nil {
				return false, err
			}
			return true, nil
		}
	}

	lo, hi, targetTier, ok := findTierCompactionRange(m.Segments)
	if !ok {
		return false, nil
	}
	if err := compactRange(ctx, rw, manifestID, m, contIDs, lo, hi, targetTier, payloadLen); err != nil {
		return false, err
	}
	return true, nil
}

// Drop frees all manifest and segment pages belonging to the FTS index inside an internal savepoint.
func Drop(ctx context.Context, rw pager.PageReadWriter, manifestID page.ID) error {
	payloadLen, err := validateReader(ctx, rw, manifestID)
	if err != nil {
		return err
	}
	m, contIDs, err := loadManifest(ctx, rw, manifestID, payloadLen)
	if err != nil {
		return err
	}

	toFree := make([]page.ID, 0, 1+len(contIDs)+len(m.Segments))
	seen := make(map[page.ID]struct{}, 1+len(contIDs)+len(m.Segments))
	seen[manifestID] = struct{}{}
	for _, id := range contIDs {
		if _, dup := seen[id]; dup {
			return ErrCorruptIndex
		}
		seen[id] = struct{}{}
	}

	for _, s := range m.Segments {
		segIDs, err := walkChainIDs(ctx, rw, s.HeadPageID, page.KindFTSSegment, s.PageCount, payloadLen)
		if err != nil {
			return err
		}
		for _, id := range segIDs {
			if _, dup := seen[id]; dup {
				return ErrCorruptIndex
			}
			seen[id] = struct{}{}
			toFree = append(toFree, id)
		}
	}
	toFree = append(toFree, contIDs...)
	toFree = append(toFree, manifestID)

	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		for _, id := range toFree {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := rw.FreePage(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// CountPages returns the manifest plus segment page count from manifest metadata
// without reading or verifying individual segment pages.
func CountPages(ctx context.Context, r pager.PageReader, manifestID page.ID) (int, error) {
	payloadLen, err := validateReader(ctx, r, manifestID)
	if err != nil {
		return 0, err
	}
	m, contIDs, err := loadManifest(ctx, r, manifestID, payloadLen)
	if err != nil {
		return 0, err
	}

	totalPages := uint64(r.TotalPages())
	total := 1 + uint64(len(contIDs))
	if total >= totalPages || total > uint64(math.MaxInt) {
		return 0, ErrCorruptIndex
	}
	for _, seg := range m.Segments {
		segPages := uint64(seg.PageCount)
		if segPages > uint64(math.MaxInt)-total {
			return 0, ErrCorruptIndex
		}
		total += segPages
		if total >= totalPages {
			return 0, ErrCorruptIndex
		}
	}
	return int(total), nil
}

// Verify structurally validates the manifest, all segments, postings, exact block bounds,
// and corpus statistics, returning all visited page IDs and verification statistics.
func Verify(ctx context.Context, r pager.PageReader, manifestID page.ID) ([]page.ID, VerifyStats, error) {
	payloadLen, err := validateReader(ctx, r, manifestID)
	if err != nil {
		return nil, VerifyStats{}, err
	}
	mBuf, manifestPages, err := readChain(ctx, r, manifestID, page.KindFTSManifest, 0, 0, payloadLen)
	if err != nil {
		return nil, VerifyStats{}, err
	}
	m, err := decodeManifest(mBuf, r.TotalPages(), r.Superblock().SchemaRootPageID)
	if err != nil {
		return nil, VerifyStats{}, err
	}

	visited := make([]page.ID, 0, len(manifestPages)+len(m.Segments))
	seenPages := make(map[page.ID]struct{}, len(manifestPages)+len(m.Segments))
	for _, id := range manifestPages {
		if _, dup := seenPages[id]; dup {
			return nil, VerifyStats{}, ErrCorruptIndex
		}
		seenPages[id] = struct{}{}
		visited = append(visited, id)
	}

	stats := VerifyStats{
		Tokenizer:     m.Tokenizer,
		FieldCount:    m.FieldCount,
		LiveDocCount:  m.LiveDocCount,
		SegmentCount:  len(m.Segments),
		ManifestPages: len(manifestPages),
	}

	liveDocs := make(map[int64][]uint32)
	for _, seg := range m.Segments {
		segBuf, segPages, err := readChain(
			ctx,
			r,
			seg.HeadPageID,
			page.KindFTSSegment,
			seg.PageCount,
			seg.StreamByteLen,
			payloadLen,
		)
		if err != nil {
			return nil, VerifyStats{}, err
		}
		for _, id := range segPages {
			if _, dup := seenPages[id]; dup {
				return nil, VerifyStats{}, ErrCorruptIndex
			}
			seenPages[id] = struct{}{}
			visited = append(visited, id)
		}
		stats.SegmentPages += len(segPages)

		docs, tombs, termCount, blockCount, err := verifySegmentBytes(segBuf, m, seg)
		if err != nil {
			return nil, VerifyStats{}, err
		}
		stats.TotalDocEntries += int64(len(docs))
		stats.TotalTombstones += int64(len(tombs))
		stats.TotalTerms += int64(termCount)
		stats.TotalBlocks += int64(blockCount)

		for _, rk := range tombs {
			delete(liveDocs, rk)
		}
		for _, d := range docs {
			liveDocs[d.RowKey] = d.FieldLens
		}
	}

	if uint64(len(liveDocs)) != m.LiveDocCount {
		return nil, VerifyStats{}, ErrCorruptIndex
	}
	wantLens := make([]uint64, m.FieldCount)
	for _, fl := range liveDocs {
		for f := range m.FieldCount {
			wantLens[f] += uint64(fl[f])
		}
	}
	if !slices.Equal(wantLens, m.TotalFieldLens) {
		return nil, VerifyStats{}, ErrCorruptIndex
	}

	return visited, stats, nil
}

func loadManifest(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	payloadLen int,
) (*manifest, []page.ID, error) {
	mBuf, pages, err := readChain(ctx, r, manifestID, page.KindFTSManifest, 0, 0, payloadLen)
	if err != nil {
		return nil, nil, err
	}
	m, err := decodeManifest(mBuf, r.TotalPages(), r.Superblock().SchemaRootPageID)
	if err != nil {
		return nil, nil, err
	}
	return m, pages[1:], nil
}

func loadManifestReadOnly(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	payloadLen int,
) (*manifest, error) {
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(manifestID, totalPages, schemaRoot) {
		return nil, ErrCorruptIndex
	}
	v, err := r.ReadPage(ctx, manifestID)
	if err != nil {
		return nil, wrapPageErr(err)
	}
	ch, herr := readChainPageHeader(v, manifestID, page.KindFTSManifest, 0, payloadLen, totalPages, schemaRoot)
	if herr != nil {
		v.Release()
		return nil, herr
	}
	if ch.nextID == 0 {
		m, derr := decodeManifest(v.Payload()[:ch.chunkLen], totalPages, schemaRoot)
		v.Release()
		return m, derr
	}
	v.Release()
	m, _, err := loadManifest(ctx, r, manifestID, payloadLen)
	return m, err
}

func deduplicateAndValidateDocs(docs []Document, fieldCount int) ([]Document, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	for _, d := range docs {
		if len(d.Fields) != fieldCount {
			return nil, fmt.Errorf("%w: document field count %d != %d", ErrInvalidArgument, len(d.Fields), fieldCount)
		}
	}
	byKey := make(map[int64]Document, len(docs))
	for _, d := range docs {
		byKey[d.RowKey] = d
	}
	out := make([]Document, 0, len(byKey))
	for _, d := range byKey {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Document) int {
		return cmp.Compare(a.RowKey, b.RowKey)
	})
	return out, nil
}

func deduplicateTombstones(tombstones []int64, dedupDocs []Document) []int64 {
	if len(tombstones) == 0 {
		return nil
	}
	set := make(map[int64]struct{}, len(tombstones))
	for _, rk := range tombstones {
		if _, inDocs := slices.BinarySearchFunc(dedupDocs, rk, func(d Document, k int64) int {
			return cmp.Compare(d.RowKey, k)
		}); inDocs {
			continue
		}
		set[rk] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]int64, 0, len(set))
	for rk := range set {
		out = append(out, rk)
	}
	slices.Sort(out)
	return out
}

func validateSegmentHeaderAgainstMeta(hdr segmentHeader, m *manifest, meta segmentMeta) error {
	if hdr.SegmentID != meta.SegmentID ||
		hdr.Tokenizer != m.Tokenizer ||
		hdr.FieldCount != m.FieldCount ||
		hdr.DocCount != meta.DocCount ||
		hdr.TombstoneCount != meta.TombstoneCount ||
		hdr.TotalByteLen != meta.StreamByteLen ||
		hdr.TotalByteLen > uint64(math.MaxInt) ||
		hdr.DictOffset > hdr.TotalByteLen ||
		hdr.PostingsOffset > hdr.TotalByteLen {
		return ErrCorruptIndex
	}
	if hdr.TermCount == 0 && (hdr.BlockDirOffset != hdr.DictOffset ||
		hdr.PostingsOffset != hdr.BlockDirOffset ||
		hdr.TotalByteLen != hdr.PostingsOffset) {
		return ErrCorruptIndex
	}
	return nil
}

func resolveLiveKeysInSegments(
	ctx context.Context,
	r pager.PageReader,
	m *manifest,
	segments []segmentMeta,
	keys []int64,
	payloadLen int,
) (map[int64][]uint32, error) {
	live := make(map[int64][]uint32)
	if len(segments) == 0 || len(keys) == 0 {
		return live, nil
	}
	remaining := make(map[int64]struct{}, len(keys))
	for _, k := range keys {
		remaining[k] = struct{}{}
	}

	for i := len(segments) - 1; i >= 0 && len(remaining) > 0; i-- {
		seg := segments[i]
		hdrPrefix, err := readChainPrefix(ctx, r, seg.HeadPageID, page.KindFTSSegment, segmentHeaderSize, payloadLen)
		if err != nil {
			return nil, err
		}
		hdr, err := decodeSegmentHeader(hdrPrefix, false)
		if err != nil {
			return nil, err
		}
		if err := validateSegmentHeaderAgainstMeta(hdr, m, seg); err != nil {
			return nil, err
		}
		if hdr.DocCount == 0 && hdr.TombstoneCount == 0 {
			continue
		}

		needBytes := int(hdr.DictOffset)
		if len(hdrPrefix) < needBytes {
			hdrPrefix, err = readChainPrefix(ctx, r, seg.HeadPageID, page.KindFTSSegment, needBytes, payloadLen)
			if err != nil {
				return nil, err
			}
		}
		docs, tombs, err := decodeDocMetaAndTombstones(hdrPrefix, hdr)
		if err != nil {
			return nil, err
		}

		for rk := range remaining {
			if idx, found := slices.BinarySearchFunc(docs, rk, func(d docMetaEntry, k int64) int {
				return cmp.Compare(d.RowKey, k)
			}); found {
				live[rk] = docs[idx].FieldLens
				delete(remaining, rk)
				continue
			}
			if _, found := slices.BinarySearch(tombs, rk); found {
				delete(remaining, rk)
			}
		}
	}
	return live, nil
}

func buildSegmentInputs(
	tokenizer fts.TokenizerKind,
	fieldCount int,
	docs []Document,
) ([]docMetaEntry, []termBuildInput, error) {
	docMetas := make([]docMetaEntry, len(docs))
	termMap := make(map[string][]postingEntry)

	for i, doc := range docs {
		ftokens, err := fts.TokenizeDocument(tokenizer, doc.Fields)
		if err != nil {
			return nil, nil, err
		}
		flens := make([]uint32, fieldCount)
		docFields := make(map[string][]postingField)

		for f, ft := range ftokens {
			flens[f] = ft.Length
			if ft.Length == 0 {
				continue
			}
			if tokenizer == fts.TokenizerWords {
				posByTerm := make(map[string][]uint32, len(ft.Terms))
				for _, tok := range ft.Tokens {
					posByTerm[tok.Term] = append(posByTerm[tok.Term], tok.Position)
				}
				for _, tf := range ft.Terms {
					pos := posByTerm[tf.Term]
					docFields[tf.Term] = append(docFields[tf.Term], postingField{
						FieldIdx:  f,
						TF:        tf.Freq,
						Positions: pos,
					})
				}
			} else {
				for _, tf := range ft.Terms {
					docFields[tf.Term] = append(docFields[tf.Term], postingField{
						FieldIdx: f,
						TF:       tf.Freq,
					})
				}
			}
		}

		docMetas[i] = docMetaEntry{RowKey: doc.RowKey, FieldLens: flens}
		for term, pfields := range docFields {
			termMap[term] = append(termMap[term], postingEntry{
				RowKey: doc.RowKey,
				Fields: pfields,
			})
		}
	}

	terms := make([]string, 0, len(termMap))
	for term := range termMap {
		terms = append(terms, term)
	}
	slices.Sort(terms)

	inputs := make([]termBuildInput, len(terms))
	for i, term := range terms {
		inputs[i] = termBuildInput{Term: term, Postings: termMap[term]}
	}
	return docMetas, inputs, nil
}

func maxTier(segments []segmentMeta) uint8 {
	var m uint8
	for _, s := range segments {
		if s.Tier > m {
			m = s.Tier
		}
	}
	return m
}

func findTierCompactionRange(segments []segmentMeta) (lo, hi int, targetTier uint8, ok bool) {
	if len(segments) < CompactionTierThreshold {
		return 0, 0, 0, false
	}
	// Check tiers starting from lowest tier upwards for a contiguous run >= CompactionTierThreshold.
	for t := range 256 {
		tier := uint8(t)
		runStart := -1
		for i, s := range segments {
			if s.Tier == tier {
				if runStart == -1 {
					runStart = i
				}
			} else if runStart != -1 {
				if i-runStart >= CompactionTierThreshold {
					nextTier := tier
					if nextTier < math.MaxUint8 {
						nextTier++
					}
					return runStart, i - 1, nextTier, true
				}
				runStart = -1
			}
		}
		if runStart != -1 && len(segments)-runStart >= CompactionTierThreshold {
			nextTier := tier
			if nextTier < math.MaxUint8 {
				nextTier++
			}
			return runStart, len(segments) - 1, nextTier, true
		}
	}
	return 0, 0, 0, false
}

type decodedSegment struct {
	hdr    segmentHeader
	buf    []byte
	docs   []docMetaEntry
	tombs  []int64
	dict   []dictEntry
	blocks []blockDirEntry
}

// CopyCompacted reads a full-text index snapshot from src (at srcManifestID),
// resolves tombstones across all segments into at most one clean tier-0 segment,
// and writes the new manifest + segment into dst with zero dst.FreePage calls.
func CopyCompacted(
	ctx context.Context,
	src pager.PageReader,
	srcManifestID page.ID,
	dst pager.PageReadWriter,
) (page.ID, error) {
	srcPayloadLen, err := validateReader(ctx, src, srcManifestID)
	if err != nil {
		return 0, err
	}
	if dst == nil {
		return 0, fmt.Errorf("%w: nil destination PageReadWriter", ErrInvalidArgument)
	}
	dstPayloadLen, err := validateUsableSize(dst.UsableSize())
	if err != nil {
		return 0, err
	}
	m, _, err := loadManifest(ctx, src, srcManifestID, srcPayloadLen)
	if err != nil {
		return 0, err
	}

	newM := &manifest{
		Tokenizer:      m.Tokenizer,
		FieldCount:     m.FieldCount,
		NextSegmentID:  1,
		TotalFieldLens: make([]uint64, m.FieldCount),
	}
	var segBytes []byte
	var liveDocCount uint32
	if len(m.Segments) > 0 {
		comp, err := prepareCompactedRange(ctx, src, m, 0, len(m.Segments)-1, srcPayloadLen)
		if err != nil {
			return 0, err
		}
		if len(comp.liveDocs) > 0 {
			liveDocCount = uint32(len(comp.liveDocs))
			newM.LiveDocCount = uint64(len(comp.liveDocs))
			for _, d := range comp.liveDocs {
				for f := range m.FieldCount {
					newM.TotalFieldLens[f] += uint64(d.FieldLens[f])
				}
			}
			segBytes, err = encodeSegment(1, m.Tokenizer, m.FieldCount, comp.liveDocs, nil, comp.mergedTerms)
			if err != nil {
				return 0, err
			}
			newM.NextSegmentID = 2
		}
	}

	var newManifestID page.ID
	err = pager.WithInternalSavepoint(ctx, dst, internalSavepointPrefix, func() error {
		if len(segBytes) > 0 {
			headID, pageCount, err := writeNewChain(ctx, dst, page.KindFTSSegment, segBytes, dstPayloadLen)
			if err != nil {
				return err
			}
			newM.Segments = []segmentMeta{{
				SegmentID:      1,
				Tier:           0,
				DocCount:       liveDocCount,
				TombstoneCount: 0,
				HeadPageID:     headID,
				PageCount:      pageCount,
				StreamByteLen:  uint64(len(segBytes)),
			}}
		}
		mBytes, err := encodeManifest(newM)
		if err != nil {
			return err
		}
		id, _, err := writeNewChain(ctx, dst, page.KindFTSManifest, mBytes, dstPayloadLen)
		if err != nil {
			return err
		}
		newManifestID = id
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newManifestID, nil
}

type preparedCompaction struct {
	oldSegPageIDs []page.ID
	liveDocs      []docMetaEntry
	mergedTombs   []int64
	mergedTerms   []termBuildInput
}

func prepareCompactedRange(
	ctx context.Context,
	r pager.PageReader,
	m *manifest,
	lo int,
	hi int,
	payloadLen int,
) (preparedCompaction, error) {
	count := hi - lo + 1
	segs := make([]decodedSegment, count)
	oldSegPageIDs := make([]page.ID, 0, count)

	seenOld := make(map[page.ID]struct{})
	for i := range count {
		meta := m.Segments[lo+i]
		buf, pageIDs, err := readChain(
			ctx,
			r,
			meta.HeadPageID,
			page.KindFTSSegment,
			meta.PageCount,
			meta.StreamByteLen,
			payloadLen,
		)
		if err != nil {
			return preparedCompaction{}, err
		}
		for _, pid := range pageIDs {
			if _, dup := seenOld[pid]; dup {
				return preparedCompaction{}, ErrCorruptIndex
			}
			seenOld[pid] = struct{}{}
		}
		oldSegPageIDs = append(oldSegPageIDs, pageIDs...)

		hdr, err := decodeSegmentHeader(buf, true)
		if err != nil {
			return preparedCompaction{}, err
		}
		if err := validateSegmentHeaderAgainstMeta(hdr, m, meta); err != nil {
			return preparedCompaction{}, err
		}
		docs, tombs, err := decodeDocMetaAndTombstones(buf, hdr)
		if err != nil {
			return preparedCompaction{}, err
		}
		dict, totalBlocks, err := decodeDictionary(buf, hdr)
		if err != nil {
			return preparedCompaction{}, err
		}
		blocks, err := decodeBlockDirectory(buf, hdr, totalBlocks)
		if err != nil {
			return preparedCompaction{}, err
		}
		segs[i] = decodedSegment{
			hdr:    hdr,
			buf:    buf,
			docs:   docs,
			tombs:  tombs,
			dict:   dict,
			blocks: blocks,
		}
	}

	// Determine per-RowKey ownership within [lo..hi] (newest segment wins).
	owner := make(map[int64]int)
	var liveDocs []docMetaEntry
	var candTombs []int64

	for i := count - 1; i >= 0; i-- {
		for _, d := range segs[i].docs {
			if _, seen := owner[d.RowKey]; !seen {
				owner[d.RowKey] = i
				liveDocs = append(liveDocs, d)
			}
		}
		for _, rk := range segs[i].tombs {
			if _, seen := owner[rk]; !seen {
				owner[rk] = -1
				candTombs = append(candTombs, rk)
			}
		}
	}
	slices.SortFunc(liveDocs, func(a, b docMetaEntry) int {
		return cmp.Compare(a.RowKey, b.RowKey)
	})

	var mergedTombs []int64
	if lo > 0 && len(candTombs) > 0 {
		liveBelow, err := resolveLiveKeysInSegments(ctx, r, m, m.Segments[:lo], candTombs, payloadLen)
		if err != nil {
			return preparedCompaction{}, err
		}
		for rk := range liveBelow {
			mergedTombs = append(mergedTombs, rk)
		}
		slices.Sort(mergedTombs)
	}

	mergedTerms, err := mergeSegmentPostings(segs, owner, m.Tokenizer, m.FieldCount)
	if err != nil {
		return preparedCompaction{}, err
	}
	return preparedCompaction{
		oldSegPageIDs: oldSegPageIDs,
		liveDocs:      liveDocs,
		mergedTombs:   mergedTombs,
		mergedTerms:   mergedTerms,
	}, nil
}

func compactRange(
	ctx context.Context,
	rw pager.PageReadWriter,
	manifestID page.ID,
	m *manifest,
	contIDs []page.ID,
	lo int,
	hi int,
	targetTier uint8,
	payloadLen int,
) error {
	comp, err := prepareCompactedRange(ctx, rw, m, lo, hi, payloadLen)
	if err != nil {
		return err
	}
	count := hi - lo + 1
	liveDocs := comp.liveDocs
	mergedTombs := comp.mergedTombs
	oldSegPageIDs := comp.oldSegPageIDs
	oldSet := make(map[page.ID]struct{}, len(oldSegPageIDs))
	for _, pid := range oldSegPageIDs {
		oldSet[pid] = struct{}{}
	}
	if _, dup := oldSet[manifestID]; dup {
		return ErrCorruptIndex
	}
	for _, cid := range contIDs {
		if _, dup := oldSet[cid]; dup {
			return ErrCorruptIndex
		}
	}
	for i, seg := range m.Segments {
		if i >= lo && i <= hi {
			continue
		}
		survIDs, err := walkChainIDs(ctx, rw, seg.HeadPageID, page.KindFTSSegment, seg.PageCount, payloadLen)
		if err != nil {
			return err
		}
		for _, sid := range survIDs {
			if _, dup := oldSet[sid]; dup {
				return ErrCorruptIndex
			}
		}
	}

	mergedSegID := m.Segments[hi].SegmentID
	var segBytes []byte
	if len(liveDocs) > 0 || len(mergedTombs) > 0 {
		segBytes, err = encodeSegment(mergedSegID, m.Tokenizer, m.FieldCount, liveDocs, mergedTombs, comp.mergedTerms)
		if err != nil {
			return err
		}
	}

	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		var replacement []segmentMeta
		if len(segBytes) > 0 {
			headID, pageCount, err := writeNewChain(ctx, rw, page.KindFTSSegment, segBytes, payloadLen)
			if err != nil {
				return err
			}
			replacement = []segmentMeta{{
				SegmentID:      mergedSegID,
				Tier:           targetTier,
				DocCount:       uint32(len(liveDocs)),
				TombstoneCount: uint32(len(mergedTombs)),
				HeadPageID:     headID,
				PageCount:      pageCount,
				StreamByteLen:  uint64(len(segBytes)),
			}}
		}

		updatedSegs := make([]segmentMeta, 0, len(m.Segments)-count+len(replacement))
		updatedSegs = append(updatedSegs, m.Segments[:lo]...)
		updatedSegs = append(updatedSegs, replacement...)
		updatedSegs = append(updatedSegs, m.Segments[hi+1:]...)
		m.Segments = updatedSegs

		mBytes, err := encodeManifest(m)
		if err != nil {
			return err
		}
		if err := rewriteManifestChain(ctx, rw, manifestID, contIDs, mBytes, payloadLen); err != nil {
			return err
		}
		for _, id := range oldSegPageIDs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := rw.FreePage(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func mergeSegmentPostings(
	segs []decodedSegment,
	owner map[int64]int,
	tokenizer fts.TokenizerKind,
	fieldCount int,
) ([]termBuildInput, error) {
	termPostings := make(map[string][]postingEntry)
	for segIdx, seg := range segs {
		for _, de := range seg.dict {
			if uint64(de.BlockStartIdx)+uint64(de.BlockCount) > uint64(len(seg.blocks)) {
				return nil, ErrCorruptIndex
			}
			var collected []postingEntry
			var prevBlockMax int64
			for b := range int(de.BlockCount) {
				be := seg.blocks[int(de.BlockStartIdx)+b]
				blockDocCount := min(BlockSize, int(de.DocFreq)-b*BlockSize)
				start := int(seg.hdr.PostingsOffset + be.PostingsRelOffset)
				end := start + int(be.PostingsLen)
				if start < int(seg.hdr.PostingsOffset) || end < start || end > len(seg.buf) {
					return nil, ErrCorruptIndex
				}
				entries, err := decodePostingBlock(seg.buf[start:end], blockDocCount, tokenizer, fieldCount)
				if err != nil {
					return nil, err
				}
				if b > 0 && entries[0].RowKey <= prevBlockMax {
					return nil, ErrCorruptIndex
				}
				if entries[len(entries)-1].RowKey != be.MaxRowKey {
					return nil, ErrCorruptIndex
				}
				prevBlockMax = be.MaxRowKey
				for _, p := range entries {
					ownerSeg, ok := owner[p.RowKey]
					if !ok {
						return nil, ErrCorruptIndex
					}
					if ownerSeg == segIdx {
						collected = append(collected, p)
					}
				}
			}
			if len(collected) > 0 {
				termPostings[de.Term] = append(termPostings[de.Term], collected...)
			}
		}
	}

	terms := make([]string, 0, len(termPostings))
	for t := range termPostings {
		terms = append(terms, t)
	}
	slices.Sort(terms)

	out := make([]termBuildInput, len(terms))
	for i, t := range terms {
		ps := termPostings[t]
		slices.SortFunc(ps, func(a, b postingEntry) int {
			return cmp.Compare(a.RowKey, b.RowKey)
		})
		for j := 1; j < len(ps); j++ {
			if ps[j].RowKey == ps[j-1].RowKey {
				return nil, ErrCorruptIndex
			}
		}
		out[i] = termBuildInput{Term: t, Postings: ps}
	}
	return out, nil
}

func verifySegmentBytes(
	buf []byte,
	m *manifest,
	meta segmentMeta,
) ([]docMetaEntry, []int64, uint32, uint32, error) {
	hdr, err := decodeSegmentHeader(buf, true)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if err := validateSegmentHeaderAgainstMeta(hdr, m, meta); err != nil {
		return nil, nil, 0, 0, err
	}

	docs, tombs, err := decodeDocMetaAndTombstones(buf, hdr)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	docMap := make(map[int64][]uint32, len(docs))
	for _, d := range docs {
		docMap[d.RowKey] = d.FieldLens
	}

	dict, totalBlocks, err := decodeDictionary(buf, hdr)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	blocks, err := decodeBlockDirectory(buf, hdr, totalBlocks)
	if err != nil {
		return nil, nil, 0, 0, err
	}

	var runningPostingsRel uint64
	for _, de := range dict {
		if uint64(de.BlockStartIdx)+uint64(de.BlockCount) > uint64(len(blocks)) {
			return nil, nil, 0, 0, ErrCorruptIndex
		}
		termBlocks := blocks[de.BlockStartIdx : de.BlockStartIdx+de.BlockCount]
		var prevBlockMax int64
		for b, be := range termBlocks {
			if be.PostingsRelOffset != runningPostingsRel {
				return nil, nil, 0, 0, ErrCorruptIndex
			}
			runningPostingsRel += uint64(be.PostingsLen)

			blockDocCount := min(BlockSize, int(de.DocFreq)-b*BlockSize)
			start := int(hdr.PostingsOffset + be.PostingsRelOffset)
			end := start + int(be.PostingsLen)
			entries, err := decodePostingBlock(buf[start:end], blockDocCount, hdr.Tokenizer, hdr.FieldCount)
			if err != nil {
				return nil, nil, 0, 0, err
			}
			if b > 0 && entries[0].RowKey <= prevBlockMax {
				return nil, nil, 0, 0, ErrCorruptIndex
			}
			if entries[len(entries)-1].RowKey != be.MaxRowKey {
				return nil, nil, 0, 0, ErrCorruptIndex
			}
			prevBlockMax = be.MaxRowKey

			for _, p := range entries {
				fl, ok := docMap[p.RowKey]
				if !ok {
					return nil, nil, 0, 0, ErrCorruptIndex
				}
				for _, pf := range p.Fields {
					if hdr.Tokenizer == fts.TokenizerWords {
						lastPos := pf.Positions[len(pf.Positions)-1]
						if lastPos >= fl[pf.FieldIdx] {
							return nil, nil, 0, 0, ErrCorruptIndex
						}
					} else if pf.TF > fl[pf.FieldIdx] {
						return nil, nil, 0, 0, ErrCorruptIndex
					}
				}
			}

			wantBounds, err := computeBlockBounds(entries, docMap, hdr.FieldCount)
			if err != nil {
				return nil, nil, 0, 0, err
			}
			if !slices.Equal(wantBounds, be.FieldBounds) {
				return nil, nil, 0, 0, ErrCorruptIndex
			}
		}

		wantTermBounds := mergeTermBounds(termBlocks, hdr.FieldCount)
		if !slices.Equal(wantTermBounds, de.TermFieldBounds) {
			return nil, nil, 0, 0, ErrCorruptIndex
		}
	}

	if hdr.PostingsOffset+runningPostingsRel != hdr.TotalByteLen {
		return nil, nil, 0, 0, ErrCorruptIndex
	}
	return docs, tombs, hdr.TermCount, totalBlocks, nil
}
