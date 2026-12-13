package ftsindex

import (
	"cmp"
	"container/heap"
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

// SearchOptions configures FTS query parsing, column mapping, field boosts, and Top-K retrieval.
type SearchOptions struct {
	Mode          fts.QueryMode
	ColumnNames   []string
	AllowedFields []bool
	Weights       []float64
	TopK          int
	Cache         *SegmentCache
}

// TrigramOptions configures trigram posting intersection and optional segment caching.
type TrigramOptions struct {
	Limit int
	Cache *SegmentCache
}

// SearchHit pairs a matching document RowKey with its BM25F relevance score.
type SearchHit struct {
	RowKey int64
	Score  float64
}

type searchStats struct {
	blocksDecoded int
	blocksSkipped int
}

// Search executes a full-text or trigram query across all active segments of manifestID,
// returning matching hits ordered by (Score DESC, RowKey ASC).
func Search(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	query string,
	opts SearchOptions,
) ([]SearchHit, error) {
	hits, _, err := searchWithStats(ctx, r, manifestID, query, opts)
	return hits, err
}

func searchWithStats(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	query string,
	opts SearchOptions,
) ([]SearchHit, searchStats, error) {
	var stats searchStats
	payloadLen, err := validateReader(ctx, r, manifestID)
	if err != nil {
		return nil, stats, err
	}
	m, err := loadManifestReadOnly(ctx, r, manifestID, payloadLen)
	if err != nil {
		return nil, stats, err
	}

	colMap, err := validateColumnNames(opts.ColumnNames, m.FieldCount)
	if err != nil {
		return nil, stats, err
	}
	allowedFields, err := validateAllowedFields(opts.AllowedFields, m.FieldCount)
	if err != nil {
		return nil, stats, err
	}
	if len(opts.Weights) > 0 {
		if err := fts.ValidateWeights(opts.Weights, m.FieldCount); err != nil {
			return nil, stats, err
		}
	}

	mode := opts.Mode
	if mode == "" {
		mode = fts.ModeForgiving
	}
	parsed, err := fts.ParseQueryWithOptions(query, fts.ParseOptions{
		Mode:           mode,
		Tokenizer:      m.Tokenizer,
		AllowedColumns: opts.ColumnNames,
	})
	if err != nil {
		return nil, stats, err
	}
	if parsed.IsEmpty() || m.LiveDocCount == 0 || len(m.Segments) == 0 {
		return nil, stats, nil
	}

	scorer, err := buildCorpusScorer(m)
	if err != nil {
		return nil, stats, err
	}

	cache := opts.Cache
	if _, isRW := r.(pager.PageReadWriter); isRW {
		cache = nil
	}
	segs, vis, err := loadSearchSegmentsCached(ctx, r, manifestID, m, payloadLen, cache, &stats)
	if err != nil {
		return nil, stats, err
	}

	compiler := &queryCompiler{
		segs:          segs,
		vis:           vis,
		scorer:        scorer,
		weights:       opts.Weights,
		colMap:        colMap,
		allowedFields: allowedFields,
		tokenizer:     m.Tokenizer,
		stats:         &stats,
	}
	if err := compiler.prepareDictionaries(parsed.Root); err != nil {
		return nil, stats, err
	}

	rootCursor, ok, err := compiler.compile(parsed.Root)
	if err != nil {
		return nil, stats, err
	}
	if !ok {
		return nil, stats, nil
	}

	hits, err := executeCursor(rootCursor, opts.TopK)
	if err != nil {
		return nil, stats, err
	}
	return hits, stats, nil
}

// IntersectTrigrams returns sorted ascending live RowKeys containing every mandatory trigram
// across all active segments of a trigram index, capped at limit when limit > 0.
// When trigrams is empty, it returns (nil, nil).
func IntersectTrigrams(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	trigrams []string,
	limit int,
) ([]int64, error) {
	return IntersectTrigramsWithOptions(ctx, r, manifestID, trigrams, TrigramOptions{Limit: limit})
}

// IntersectTrigramsWithOptions returns sorted ascending live RowKeys containing every mandatory
// trigram across all active segments of a trigram index.
func IntersectTrigramsWithOptions(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	trigrams []string,
	opts TrigramOptions,
) ([]int64, error) {
	keys, _, err := intersectTrigramsWithStatsOpts(ctx, r, manifestID, trigrams, opts)
	return keys, err
}

func intersectTrigramsWithStats(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	trigrams []string,
	limit int,
) ([]int64, searchStats, error) {
	return intersectTrigramsWithStatsOpts(ctx, r, manifestID, trigrams, TrigramOptions{Limit: limit})
}

func intersectTrigramsWithStatsOpts(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	trigrams []string,
	opts TrigramOptions,
) ([]int64, searchStats, error) {
	var stats searchStats
	payloadLen, err := validateReader(ctx, r, manifestID)
	if err != nil {
		return nil, stats, err
	}
	m, err := loadManifestReadOnly(ctx, r, manifestID, payloadLen)
	if err != nil {
		return nil, stats, err
	}
	if m.Tokenizer != fts.TokenizerTrigram {
		return nil, stats, fmt.Errorf(
			"%w: IntersectTrigrams requires %q tokenizer, got %q",
			ErrInvalidArgument,
			fts.TokenizerTrigram,
			m.Tokenizer,
		)
	}
	if len(trigrams) == 0 {
		return nil, stats, nil
	}

	uniqueTris := make([]string, 0, len(trigrams))
	seen := make(map[string]struct{}, len(trigrams))
	for _, tri := range trigrams {
		if !utf8.ValidString(tri) {
			return nil, stats, fmt.Errorf("%w: %w", ErrInvalidUTF8, fts.ErrInvalidUTF8)
		}
		if tri == "" {
			return nil, stats, nil
		}
		if _, dup := seen[tri]; dup {
			continue
		}
		seen[tri] = struct{}{}
		uniqueTris = append(uniqueTris, tri)
	}
	if m.LiveDocCount == 0 || len(m.Segments) == 0 {
		return nil, stats, nil
	}

	cache := opts.Cache
	if _, isRW := r.(pager.PageReadWriter); isRW {
		cache = nil
	}
	segs, vis, err := loadSearchSegmentsCached(ctx, r, manifestID, m, payloadLen, cache, &stats)
	if err != nil {
		return nil, stats, err
	}

	for _, s := range segs {
		if err := s.loadDictionary(); err != nil {
			return nil, stats, err
		}
	}

	cursors := make([]*multiSegTermCursor, 0, len(uniqueTris))
	for _, tri := range uniqueTris {
		tc, ok, err := buildTermCursor(segs, vis, nil, nil, tri, nil, false)
		if err != nil {
			return nil, stats, err
		}
		if !ok {
			return nil, stats, nil
		}
		cursors = append(cursors, tc)
	}

	slices.SortFunc(cursors, func(a, b *multiSegTermCursor) int {
		return cmp.Compare(a.estDocs(), b.estDocs())
	})

	if !cursors[0].next() {
		return nil, stats, cursors[0].err
	}

	initCap := int(min(cursors[0].estDocs(), 256))
	if opts.Limit > 0 && opts.Limit < initCap {
		initCap = opts.Limit
	}
	limit := opts.Limit
	out := make([]int64, 0, initCap)
	for {
		cand, ok := cursors[0].curDoc()
		if !ok {
			if cursors[0].err != nil {
				return nil, stats, cursors[0].err
			}
			break
		}
		aligned := true
		for i := 1; i < len(cursors); i++ {
			if !cursors[i].skipTo(cand) {
				if cursors[i].err != nil {
					return nil, stats, cursors[i].err
				}
				return out, stats, nil
			}
			d, _ := cursors[i].curDoc()
			if d > cand {
				if !cursors[0].skipTo(d) {
					if cursors[0].err != nil {
						return nil, stats, cursors[0].err
					}
					return out, stats, nil
				}
				aligned = false
				break
			}
		}
		if !aligned {
			continue
		}
		out = append(out, cand)
		if limit > 0 && len(out) >= limit {
			return out, stats, nil
		}
		if !cursors[0].next() {
			if cursors[0].err != nil {
				return nil, stats, cursors[0].err
			}
			break
		}
	}
	return out, stats, nil
}

func validateColumnNames(names []string, fieldCount int) (map[string]int, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if len(names) != fieldCount {
		return nil, fmt.Errorf("%w: ColumnNames len %d != FieldCount %d", ErrInvalidArgument, len(names), fieldCount)
	}
	colMap := make(map[string]int, len(names))
	for i, name := range names {
		if name == "" {
			return nil, fmt.Errorf("%w: empty column name at index %d", ErrInvalidArgument, i)
		}
		key := strings.ToLower(name)
		if _, dup := colMap[key]; dup {
			return nil, fmt.Errorf("%w: duplicate column name %q", ErrInvalidArgument, name)
		}
		colMap[key] = i
	}
	return colMap, nil
}

func validateAllowedFields(allowed []bool, fieldCount int) ([]bool, error) {
	if len(allowed) == 0 {
		return nil, nil
	}
	if len(allowed) != fieldCount {
		return nil, fmt.Errorf(
			"%w: AllowedFields len %d != FieldCount %d",
			ErrInvalidArgument,
			len(allowed),
			fieldCount,
		)
	}
	anyTrue := false
	allTrue := true
	for _, ok := range allowed {
		if ok {
			anyTrue = true
		} else {
			allTrue = false
		}
	}
	if !anyTrue {
		return nil, fmt.Errorf("%w: AllowedFields must permit at least one field", ErrInvalidArgument)
	}
	if allTrue {
		return nil, nil
	}
	return slices.Clone(allowed), nil
}

func hasAnyAllowedBound(bounds []fts.FieldBlockBound, allowed []bool) bool {
	if len(allowed) == 0 {
		return true
	}
	for f, ok := range allowed {
		if ok && f < len(bounds) && bounds[f].MaxTF > 0 {
			return true
		}
	}
	return false
}

func buildCorpusScorer(m *manifest) (*fts.BM25FScorer, error) {
	fieldStats := make([]fts.FieldStats, m.FieldCount)
	for f := range m.FieldCount {
		var avg float64
		if m.LiveDocCount > 0 {
			avg = float64(m.TotalFieldLens[f]) / float64(m.LiveDocCount)
		}
		fieldStats[f] = fts.FieldStats{
			AvgFieldLen: avg,
			DocCount:    m.LiveDocCount,
		}
	}
	return fts.NewBM25FScorer(fieldStats, fts.BM25FConfig{})
}

type visibilityResolver struct {
	singleSeg bool
	owner     map[int64]int
}

func (v *visibilityResolver) isVisible(segIdx int, rowKey int64) bool {
	if v.singleSeg {
		return true
	}
	return v.owner[rowKey] == segIdx
}

type searchSegment struct {
	ctx        context.Context
	r          pager.PageReader
	m          *manifest
	seg        segmentMeta
	segIdx     int
	payloadLen int
	totalPages uint32
	schemaRoot page.ID
	stats      *searchStats
	cs         *cachedSegment

	hdr          segmentHeader
	docs         []docMetaEntry
	tombs        []int64
	dict         []dictEntry
	totalBlocks  uint32
	blocks       []blockDirEntry
	dictLoaded   bool
	blocksLoaded bool

	pageIDs        []page.ID
	pageEndOffs    []uint64
	nextPageID     page.ID
	seenPages      map[page.ID]struct{}
	prefixBuf      []byte
	cachedPageSeq  int
	cachedPageData []byte
	postingScratch []byte
}

func loadSearchSegments(
	ctx context.Context,
	r pager.PageReader,
	m *manifest,
	payloadLen int,
	stats *searchStats,
) ([]*searchSegment, *visibilityResolver, error) {
	return loadSearchSegmentsCached(ctx, r, 0, m, payloadLen, nil, stats)
}

func loadSearchSegmentsCached(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	m *manifest,
	payloadLen int,
	cache *SegmentCache,
	stats *searchStats,
) ([]*searchSegment, *visibilityResolver, error) {
	segs := make([]*searchSegment, len(m.Segments))
	totalPages := r.TotalPages()
	sb := r.Superblock()
	schemaRoot := sb.SchemaRootPageID

	var segKeys []segmentCacheKey
	if cache != nil && manifestID != 0 {
		segKeys = make([]segmentCacheKey, len(m.Segments))
	}

	for i, segMeta := range m.Segments {
		if segKeys != nil {
			sk := segmentCacheKey{
				schemaEpoch:    sb.SchemaEpoch,
				manifestID:     manifestID,
				segmentID:      segMeta.SegmentID,
				headPageID:     segMeta.HeadPageID,
				pageCount:      segMeta.PageCount,
				streamByteLen:  segMeta.StreamByteLen,
				docCount:       segMeta.DocCount,
				tombstoneCount: segMeta.TombstoneCount,
				fieldCount:     m.FieldCount,
				tokenizer:      m.Tokenizer,
			}
			segKeys[i] = sk
			if cs, hit := cache.getSegment(sk); hit {
				segs[i] = wrapCachedSegment(ctx, r, m, segMeta, i, payloadLen, totalPages, schemaRoot, stats, cs)
				continue
			}

			ss, err := openSearchSegment(ctx, r, m, segMeta, i, payloadLen, stats)
			if err != nil {
				return nil, nil, err
			}
			if err := ss.ensureBlocks(); err != nil {
				return nil, nil, err
			}
			seen := ss.seenPages
			if ss.nextPageID == 0 {
				seen = nil
			}
			cs := &cachedSegment{
				hdr:         ss.hdr,
				seg:         segMeta,
				payloadLen:  payloadLen,
				docs:        ss.docs,
				tombs:       ss.tombs,
				dict:        ss.dict,
				totalBlocks: ss.totalBlocks,
				blocks:      ss.blocks,
				pageIDs:     ss.pageIDs,
				pageEndOffs: ss.pageEndOffs,
				nextPageID:  ss.nextPageID,
				seenPages:   seen,
			}
			cs.estBytes = estimateCachedSegmentBytes(cs)
			cache.putSegment(sk, cs)
			segs[i] = wrapCachedSegment(ctx, r, m, segMeta, i, payloadLen, totalPages, schemaRoot, stats, cs)
			continue
		}

		ss, err := openSearchSegment(ctx, r, m, segMeta, i, payloadLen, stats)
		if err != nil {
			return nil, nil, err
		}
		segs[i] = ss
	}

	if len(segs) <= 1 {
		return segs, &visibilityResolver{singleSeg: true}, nil
	}
	var vKey visCacheKey
	if segKeys != nil {
		vKey = computeVisCacheKey(sb.SchemaEpoch, manifestID, m, segKeys)
		if vis, hit := cache.getVisibility(vKey, segKeys); hit {
			return segs, vis, nil
		}
	}

	vis := buildVisibilityResolver(segs)
	if segKeys != nil {
		cache.putVisibility(vKey, segKeys, vis)
	}
	return segs, vis, nil
}

func wrapCachedSegment(
	ctx context.Context,
	r pager.PageReader,
	m *manifest,
	segMeta segmentMeta,
	segIdx int,
	payloadLen int,
	totalPages uint32,
	schemaRoot page.ID,
	stats *searchStats,
	cs *cachedSegment,
) *searchSegment {
	return &searchSegment{
		ctx:           ctx,
		r:             r,
		m:             m,
		seg:           segMeta,
		segIdx:        segIdx,
		payloadLen:    payloadLen,
		totalPages:    totalPages,
		schemaRoot:    schemaRoot,
		stats:         stats,
		cs:            cs,
		hdr:           cs.hdr,
		docs:          cs.docs,
		tombs:         cs.tombs,
		dict:          cs.dict,
		totalBlocks:   cs.totalBlocks,
		blocks:        cs.blocks,
		dictLoaded:    true,
		blocksLoaded:  true,
		cachedPageSeq: -1,
	}
}

func buildVisibilityResolver(segs []*searchSegment) *visibilityResolver {
	vis := &visibilityResolver{singleSeg: len(segs) <= 1}
	if vis.singleSeg {
		return vis
	}
	totalEntries := 0
	for _, s := range segs {
		totalEntries += len(s.docs) + len(s.tombs)
	}
	owner := make(map[int64]int, totalEntries)
	for i := range slices.Backward(segs) {
		for _, d := range segs[i].docs {
			if _, seen := owner[d.RowKey]; !seen {
				owner[d.RowKey] = i
			}
		}
		for _, rk := range segs[i].tombs {
			if _, seen := owner[rk]; !seen {
				owner[rk] = -1
			}
		}
	}
	vis.owner = owner
	return vis
}

func openSearchSegment(
	ctx context.Context,
	r pager.PageReader,
	m *manifest,
	seg segmentMeta,
	segIdx int,
	payloadLen int,
	stats *searchStats,
) (*searchSegment, error) {
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(seg.HeadPageID, totalPages, schemaRoot) {
		return nil, ErrCorruptIndex
	}

	ss := &searchSegment{
		ctx:           ctx,
		r:             r,
		m:             m,
		seg:           seg,
		segIdx:        segIdx,
		payloadLen:    payloadLen,
		totalPages:    totalPages,
		schemaRoot:    schemaRoot,
		stats:         stats,
		nextPageID:    seg.HeadPageID,
		seenPages:     make(map[page.ID]struct{}, 4),
		cachedPageSeq: -1,
	}

	if err := ss.ensurePrefix(segmentHeaderSize); err != nil {
		return nil, err
	}
	hdr, err := decodeSegmentHeader(ss.prefixBuf, false)
	if err != nil {
		return nil, err
	}
	if hdr.SegmentID != seg.SegmentID ||
		hdr.Tokenizer != m.Tokenizer ||
		hdr.FieldCount != m.FieldCount ||
		hdr.DocCount != seg.DocCount ||
		hdr.TombstoneCount != seg.TombstoneCount ||
		hdr.TotalByteLen != seg.StreamByteLen ||
		hdr.PostingsOffset > seg.StreamByteLen ||
		hdr.DictOffset > uint64(math.MaxInt) ||
		hdr.PostingsOffset > uint64(math.MaxInt) {
		return nil, ErrCorruptIndex
	}
	ss.hdr = hdr

	if hdr.DocCount > 0 || hdr.TombstoneCount > 0 {
		if err := ss.ensurePrefix(hdr.DictOffset); err != nil {
			return nil, err
		}
		docs, tombs, err := decodeDocMetaAndTombstones(ss.prefixBuf, hdr)
		if err != nil {
			return nil, err
		}
		ss.docs = docs
		ss.tombs = tombs
	}
	return ss, nil
}

func (s *searchSegment) readNextChainPage(keepInPrefix bool) error {
	if s.nextPageID == 0 {
		return ErrCorruptIndex
	}
	seq := uint32(len(s.pageIDs))
	if seq >= s.seg.PageCount || seq >= s.totalPages {
		return ErrCorruptIndex
	}
	currID := s.nextPageID
	if _, dup := s.seenPages[currID]; dup {
		return ErrCorruptIndex
	}
	s.seenPages[currID] = struct{}{}

	v, err := s.r.ReadPage(s.ctx, currID)
	if err != nil {
		return wrapPageErr(err)
	}
	ch, err := readChainPageHeader(v, currID, page.KindFTSSegment, seq, s.payloadLen, s.totalPages, s.schemaRoot)
	if err != nil {
		v.Release()
		return err
	}
	if (seq == s.seg.PageCount-1) != (ch.nextID == 0) {
		v.Release()
		return ErrCorruptIndex
	}
	prevEnd := s.lastEndOff()
	newEnd := prevEnd + uint64(ch.chunkLen)
	if newEnd > s.seg.StreamByteLen || (ch.nextID == 0 && newEnd != s.seg.StreamByteLen) {
		v.Release()
		return ErrCorruptIndex
	}

	chunk := v.Payload()[:ch.chunkLen]
	if keepInPrefix {
		s.prefixBuf = append(s.prefixBuf, chunk...)
	} else {
		if cap(s.cachedPageData) < ch.chunkLen {
			s.cachedPageData = make([]byte, ch.chunkLen)
		}
		s.cachedPageData = s.cachedPageData[:ch.chunkLen]
		copy(s.cachedPageData, chunk)
		s.cachedPageSeq = int(seq)
	}
	v.Release()

	s.pageIDs = append(s.pageIDs, currID)
	s.pageEndOffs = append(s.pageEndOffs, newEnd)
	s.nextPageID = ch.nextID
	return nil
}

func (s *searchSegment) lastEndOff() uint64 {
	if len(s.pageEndOffs) == 0 {
		return 0
	}
	return s.pageEndOffs[len(s.pageEndOffs)-1]
}

func (s *searchSegment) ensurePrefix(targetBytes uint64) error {
	if targetBytes > s.seg.StreamByteLen {
		return ErrCorruptIndex
	}
	for uint64(len(s.prefixBuf)) < targetBytes {
		if err := s.readNextChainPage(true); err != nil {
			return err
		}
	}
	return nil
}

func (s *searchSegment) loadDictionary() error {
	if s.dictLoaded {
		return nil
	}
	s.dictLoaded = true
	if s.hdr.TermCount == 0 {
		return nil
	}
	if err := s.ensurePrefix(s.hdr.BlockDirOffset); err != nil {
		return err
	}
	dict, totalBlocks, err := decodeDictionary(s.prefixBuf, s.hdr)
	if err != nil {
		return err
	}
	s.dict = dict
	s.totalBlocks = totalBlocks
	return nil
}

func (s *searchSegment) ensureBlocks() error {
	if s.blocksLoaded {
		return nil
	}
	if err := s.loadDictionary(); err != nil {
		return err
	}
	s.blocksLoaded = true
	if s.totalBlocks == 0 {
		return nil
	}
	if err := s.ensurePrefix(s.hdr.PostingsOffset); err != nil {
		return err
	}
	blocks, err := decodeBlockDirectoryPrefix(s.prefixBuf, s.hdr, s.totalBlocks)
	if err != nil {
		return err
	}
	s.blocks = blocks
	return nil
}

func (s *searchSegment) findTerm(term string) (dictEntry, bool) {
	if len(s.dict) == 0 {
		return dictEntry{}, false
	}
	idx, found := slices.BinarySearchFunc(s.dict, term, func(de dictEntry, target string) int {
		return strings.Compare(de.Term, target)
	})
	if !found {
		return dictEntry{}, false
	}
	return s.dict[idx], true
}

func (s *searchSegment) collectPrefixTerms(prefix string, allowedFields []bool, out map[string]struct{}) {
	if len(s.dict) == 0 {
		return
	}
	start, _ := slices.BinarySearchFunc(s.dict, prefix, func(de dictEntry, target string) int {
		return strings.Compare(de.Term, target)
	})
	for i := start; i < len(s.dict); i++ {
		de := s.dict[i]
		if !strings.HasPrefix(de.Term, prefix) {
			break
		}
		if !hasAnyAllowedBound(de.TermFieldBounds, allowedFields) {
			continue
		}
		out[de.Term] = struct{}{}
	}
}

func (s *searchSegment) docFieldLens(rowKey int64) ([]uint32, bool) {
	idx, found := slices.BinarySearchFunc(s.docs, rowKey, func(d docMetaEntry, target int64) int {
		return cmp.Compare(d.RowKey, target)
	})
	if !found {
		return nil, false
	}
	return s.docs[idx].FieldLens, true
}

func (s *searchSegment) readPageBytes(pageSeq int) ([]byte, error) {
	if s.cs == nil {
		pageStart := uint64(0)
		if pageSeq > 0 {
			pageStart = s.pageEndOffs[pageSeq-1]
		}
		pageEnd := s.pageEndOffs[pageSeq]
		if pageEnd <= uint64(len(s.prefixBuf)) {
			return s.prefixBuf[pageStart:pageEnd], nil
		}
		if pageSeq == s.cachedPageSeq {
			return s.cachedPageData, nil
		}
		return s.loadPageIntoScratch(s.pageIDs[pageSeq], pageSeq, pageEnd-pageStart)
	}
	if pageSeq == s.cachedPageSeq {
		return s.cachedPageData, nil
	}
	pageID, pageStart, pageEnd, ok := s.cs.pageAt(pageSeq)
	if !ok {
		return nil, ErrCorruptIndex
	}
	return s.loadPageIntoScratch(pageID, pageSeq, pageEnd-pageStart)
}

func (s *searchSegment) loadPageIntoScratch(pageID page.ID, pageSeq int, wantLen uint64) ([]byte, error) {
	v, err := s.r.ReadPage(s.ctx, pageID)
	if err != nil {
		return nil, wrapPageErr(err)
	}
	ch, err := readChainPageHeader(
		v,
		pageID,
		page.KindFTSSegment,
		uint32(pageSeq),
		s.payloadLen,
		s.totalPages,
		s.schemaRoot,
	)
	if err != nil {
		v.Release()
		return nil, err
	}
	if uint64(ch.chunkLen) != wantLen {
		v.Release()
		return nil, ErrCorruptIndex
	}
	if cap(s.cachedPageData) < ch.chunkLen {
		s.cachedPageData = make([]byte, ch.chunkLen)
	}
	s.cachedPageData = s.cachedPageData[:ch.chunkLen]
	copy(s.cachedPageData, v.Payload()[:ch.chunkLen])
	v.Release()
	s.cachedPageSeq = pageSeq
	return s.cachedPageData, nil
}

func (s *searchSegment) readPostingSlice(absStart, absEnd uint64) ([]byte, error) {
	if absStart < s.hdr.PostingsOffset || absEnd < absStart || absEnd > s.hdr.TotalByteLen {
		return nil, ErrCorruptIndex
	}
	if s.cs != nil {
		if err := s.cs.ensurePagesUpTo(s.ctx, s.r, absEnd, s.totalPages, s.schemaRoot); err != nil {
			return nil, err
		}
		p, _, pageStart, pageEnd, ok := s.cs.locatePage(absStart)
		if !ok {
			return nil, ErrCorruptIndex
		}
		if absEnd <= pageEnd {
			pageBytes, err := s.readPageBytes(p)
			if err != nil {
				return nil, err
			}
			return pageBytes[absStart-pageStart : absEnd-pageStart], nil
		}
		need := int(absEnd - absStart)
		s.postingScratch = slices.Grow(s.postingScratch[:0], need)[:0]
		for len(s.postingScratch) < need {
			_, curStart, curEnd, ok := s.cs.pageAt(p)
			if !ok {
				return nil, ErrCorruptIndex
			}
			pageBytes, err := s.readPageBytes(p)
			if err != nil {
				return nil, err
			}
			lo := max(absStart, curStart) - curStart
			hi := min(absEnd, curEnd) - curStart
			s.postingScratch = append(s.postingScratch, pageBytes[lo:hi]...)
			p++
		}
		return s.postingScratch, nil
	}

	if absEnd <= uint64(len(s.prefixBuf)) {
		return s.prefixBuf[absStart:absEnd], nil
	}
	for s.lastEndOff() < absEnd {
		if err := s.readNextChainPage(false); err != nil {
			return nil, err
		}
	}

	p := sort.Search(len(s.pageEndOffs), func(i int) bool {
		return s.pageEndOffs[i] > absStart
	})
	if p >= len(s.pageEndOffs) {
		return nil, ErrCorruptIndex
	}
	pageStart := uint64(0)
	if p > 0 {
		pageStart = s.pageEndOffs[p-1]
	}
	pageEnd := s.pageEndOffs[p]
	if absEnd <= pageEnd {
		pageBytes, err := s.readPageBytes(p)
		if err != nil {
			return nil, err
		}
		return pageBytes[absStart-pageStart : absEnd-pageStart], nil
	}

	need := int(absEnd - absStart)
	s.postingScratch = slices.Grow(s.postingScratch[:0], need)[:0]
	for uint64(len(s.postingScratch)) < uint64(need) {
		if p >= len(s.pageEndOffs) {
			return nil, ErrCorruptIndex
		}
		pageBytes, err := s.readPageBytes(p)
		if err != nil {
			return nil, err
		}
		curStart := uint64(0)
		if p > 0 {
			curStart = s.pageEndOffs[p-1]
		}
		curEnd := s.pageEndOffs[p]
		lo := max(absStart, curStart) - curStart
		hi := min(absEnd, curEnd) - curStart
		s.postingScratch = append(s.postingScratch, pageBytes[lo:hi]...)
		p++
	}
	return s.postingScratch, nil
}

type segTermCursor struct {
	seg           *searchSegment
	vis           *visibilityResolver
	de            dictEntry
	blocks        []blockDirEntry
	blockScores   []float64
	allowedFields []bool
	needPositions bool

	blockIdx        int
	decodedBlockIdx int
	entries         []postingEntry
	decodeScratch   postingDecodeScratch
	entryIdx        int
	curRK           int64
	exhausted       bool
	err             error
}

func newSegTermCursor(
	seg *searchSegment,
	vis *visibilityResolver,
	scorer *fts.BM25FScorer,
	weights []float64,
	de dictEntry,
	df uint64,
	allowedFields []bool,
) (*segTermCursor, float64, error) {
	if err := seg.ensureBlocks(); err != nil {
		return nil, 0, err
	}
	if uint64(de.BlockStartIdx)+uint64(de.BlockCount) > uint64(len(seg.blocks)) {
		return nil, 0, ErrCorruptIndex
	}
	blocks := seg.blocks[de.BlockStartIdx : de.BlockStartIdx+de.BlockCount]
	for b := 1; b < len(blocks); b++ {
		if blocks[b].MaxRowKey <= blocks[b-1].MaxRowKey {
			return nil, 0, ErrCorruptIndex
		}
	}
	var blockScores []float64
	var termMax float64

	if scorer != nil {
		blockScores = make([]float64, len(blocks))
		var scopedBounds []fts.FieldBlockBound
		if len(allowedFields) > 0 {
			scopedBounds = make([]fts.FieldBlockBound, seg.hdr.FieldCount)
		}
		for b, be := range blocks {
			var ub float64
			if len(allowedFields) > 0 {
				if hasAnyAllowedBound(be.FieldBounds, allowedFields) {
					for f := range scopedBounds {
						if allowedFields[f] && be.FieldBounds[f].MaxTF > 0 {
							scopedBounds[f] = be.FieldBounds[f]
						} else {
							scopedBounds[f] = fts.FieldBlockBound{}
						}
					}
					ub = scorer.BlockMaxScore(df, scopedBounds, weights)
				}
			} else {
				ub = scorer.BlockMaxScore(df, be.FieldBounds, weights)
			}
			blockScores[b] = ub
			if ub > termMax {
				termMax = ub
			}
		}
	}

	return &segTermCursor{
		seg:             seg,
		vis:             vis,
		de:              de,
		blocks:          blocks,
		blockScores:     blockScores,
		allowedFields:   allowedFields,
		decodedBlockIdx: -1,
	}, termMax, nil
}

func (sc *segTermCursor) decodeBlock(b int) error {
	be := sc.blocks[b]
	docCount := min(BlockSize, int(sc.de.DocFreq)-b*BlockSize)
	absStart := sc.seg.hdr.PostingsOffset + be.PostingsRelOffset
	absEnd := absStart + uint64(be.PostingsLen)
	blockBytes, err := sc.seg.readPostingSlice(absStart, absEnd)
	if err != nil {
		return err
	}
	entries, err := decodePostingBlockInto(
		blockBytes,
		docCount,
		sc.seg.hdr.Tokenizer,
		sc.seg.hdr.FieldCount,
		sc.needPositions,
		&sc.decodeScratch,
	)
	if err != nil {
		return err
	}
	if entries[len(entries)-1].RowKey != be.MaxRowKey {
		return ErrCorruptIndex
	}
	if b > 0 && entries[0].RowKey <= sc.blocks[b-1].MaxRowKey {
		return ErrCorruptIndex
	}
	sc.seg.stats.blocksDecoded++
	sc.decodedBlockIdx = b
	sc.entries = entries
	sc.entryIdx = 0
	return nil
}

func (sc *segTermCursor) entryMatches(p postingEntry) bool {
	if !sc.vis.isVisible(sc.seg.segIdx, p.RowKey) {
		return false
	}
	if len(sc.allowedFields) == 0 {
		return true
	}
	for _, pf := range p.Fields {
		if pf.FieldIdx >= 0 && pf.FieldIdx < len(sc.allowedFields) && sc.allowedFields[pf.FieldIdx] {
			return true
		}
	}
	return false
}

func (sc *segTermCursor) skipTo(target int64) bool {
	if sc.exhausted || sc.err != nil {
		return false
	}
	if sc.decodedBlockIdx == sc.blockIdx {
		if sc.curRK >= target {
			return true
		}
		if sc.blocks[sc.blockIdx].MaxRowKey >= target {
			start := sc.entryIdx + 1
			if start < len(sc.entries) {
				idx, _ := slices.BinarySearchFunc(sc.entries[start:], target, func(e postingEntry, k int64) int {
					return cmp.Compare(e.RowKey, k)
				})
				for i := start + idx; i < len(sc.entries); i++ {
					if sc.entryMatches(sc.entries[i]) {
						sc.entryIdx = i
						sc.curRK = sc.entries[i].RowKey
						return true
					}
				}
			}
		}
		sc.blockIdx++
	}

	for sc.blockIdx < len(sc.blocks) {
		rem := sc.blocks[sc.blockIdx:]
		rel := sort.Search(len(rem), func(i int) bool {
			return rem[i].MaxRowKey >= target
		})
		if rel > 0 {
			sc.seg.stats.blocksSkipped += rel
			sc.blockIdx += rel
		}
		if sc.blockIdx >= len(sc.blocks) {
			break
		}
		if !hasAnyAllowedBound(sc.blocks[sc.blockIdx].FieldBounds, sc.allowedFields) {
			sc.seg.stats.blocksSkipped++
			sc.blockIdx++
			continue
		}
		if err := sc.decodeBlock(sc.blockIdx); err != nil {
			sc.err = err
			sc.exhausted = true
			return false
		}
		idx, _ := slices.BinarySearchFunc(sc.entries, target, func(e postingEntry, k int64) int {
			return cmp.Compare(e.RowKey, k)
		})
		for i := idx; i < len(sc.entries); i++ {
			if sc.entryMatches(sc.entries[i]) {
				sc.entryIdx = i
				sc.curRK = sc.entries[i].RowKey
				return true
			}
		}
		sc.blockIdx++
	}

	sc.exhausted = true
	return false
}

func (sc *segTermCursor) next() bool {
	if sc.exhausted || sc.err != nil {
		return false
	}
	if sc.decodedBlockIdx != sc.blockIdx {
		return sc.skipTo(math.MinInt64)
	}
	for i := sc.entryIdx + 1; i < len(sc.entries); i++ {
		if sc.entryMatches(sc.entries[i]) {
			sc.entryIdx = i
			sc.curRK = sc.entries[i].RowKey
			return true
		}
	}
	sc.blockIdx++
	for sc.blockIdx < len(sc.blocks) {
		if !hasAnyAllowedBound(sc.blocks[sc.blockIdx].FieldBounds, sc.allowedFields) {
			sc.seg.stats.blocksSkipped++
			sc.blockIdx++
			continue
		}
		if err := sc.decodeBlock(sc.blockIdx); err != nil {
			sc.err = err
			sc.exhausted = true
			return false
		}
		for i := range sc.entries {
			if sc.entryMatches(sc.entries[i]) {
				sc.entryIdx = i
				sc.curRK = sc.entries[i].RowKey
				return true
			}
		}
		sc.blockIdx++
	}
	sc.exhausted = true
	return false
}

func (sc *segTermCursor) skipToEOF() {
	if sc.exhausted {
		return
	}
	nextUndecoded := sc.blockIdx
	if sc.decodedBlockIdx == sc.blockIdx {
		nextUndecoded++
	}
	if nextUndecoded < len(sc.blocks) {
		sc.seg.stats.blocksSkipped += len(sc.blocks) - nextUndecoded
	}
	sc.blockIdx = len(sc.blocks)
	sc.exhausted = true
}

func (sc *segTermCursor) blockMaxAt(docID int64) (ub float64, zoneEnd int64) {
	if sc.exhausted {
		return 0, math.MaxInt64
	}
	if sc.decodedBlockIdx == sc.blockIdx && sc.curRK > docID {
		return 0, sc.curRK - 1
	}
	rem := sc.blocks[sc.blockIdx:]
	rel := sort.Search(len(rem), func(i int) bool {
		return rem[i].MaxRowKey >= docID
	})
	if rel >= len(rem) {
		return 0, math.MaxInt64
	}
	b := sc.blockIdx + rel
	if b < len(sc.blockScores) {
		ub = sc.blockScores[b]
	}
	return ub, sc.blocks[b].MaxRowKey
}

type multiSegTermCursor struct {
	segCursors    []*segTermCursor
	scorer        *fts.BM25FScorer
	weights       []float64
	df            uint64
	allowedFields []bool
	fieldCount    int
	termUB        float64
	estDocCount   uint64

	initialized bool
	curIdx      int
	curRK       int64
	exhausted   bool
	err         error
	tfScratch   []uint32
}

func buildTermCursor(
	segs []*searchSegment,
	vis *visibilityResolver,
	scorer *fts.BM25FScorer,
	weights []float64,
	term string,
	allowedFields []bool,
	needPositions bool,
) (*multiSegTermCursor, bool, error) {
	type segMatch struct {
		seg *searchSegment
		de  dictEntry
	}
	var smallMatches [8]segMatch
	matches := smallMatches[:0]
	var df uint64
	var fieldCount int

	for _, seg := range segs {
		if seg.hdr.TermCount == 0 {
			continue
		}
		de, found := seg.findTerm(term)
		if !found {
			continue
		}
		df += uint64(de.DocFreq)
		fieldCount = seg.hdr.FieldCount
		if !hasAnyAllowedBound(de.TermFieldBounds, allowedFields) {
			continue
		}
		matches = append(matches, segMatch{seg: seg, de: de})
	}
	if len(matches) == 0 {
		return nil, false, nil
	}

	segCursors := make([]*segTermCursor, 0, len(matches))
	var termUB float64
	var estDocs uint64
	for _, m := range matches {
		sc, ub, err := newSegTermCursor(m.seg, vis, scorer, weights, m.de, df, allowedFields)
		if err != nil {
			return nil, false, err
		}
		sc.needPositions = needPositions
		segCursors = append(segCursors, sc)
		if ub > termUB {
			termUB = ub
		}
		estDocs += uint64(m.de.DocFreq)
	}

	return &multiSegTermCursor{
		segCursors:    segCursors,
		scorer:        scorer,
		weights:       weights,
		df:            df,
		allowedFields: allowedFields,
		fieldCount:    fieldCount,
		termUB:        termUB,
		estDocCount:   estDocs,
		curIdx:        -1,
		tfScratch:     make([]uint32, fieldCount),
	}, true, nil
}

func (tc *multiSegTermCursor) estDocs() uint64 {
	return tc.estDocCount
}

func (tc *multiSegTermCursor) maxScore() float64 {
	return tc.termUB
}

func (tc *multiSegTermCursor) curDoc() (int64, bool) {
	if tc.exhausted || !tc.initialized || tc.curIdx < 0 {
		return 0, false
	}
	return tc.curRK, true
}

func (tc *multiSegTermCursor) refreshMin() {
	bestIdx := -1
	var bestRK int64
	for i, sc := range tc.segCursors {
		if sc.err != nil {
			tc.err = sc.err
			tc.exhausted = true
			return
		}
		if sc.exhausted {
			continue
		}
		if bestIdx == -1 || sc.curRK < bestRK {
			bestIdx = i
			bestRK = sc.curRK
		}
	}
	if bestIdx == -1 {
		tc.exhausted = true
		tc.curIdx = -1
		return
	}
	tc.curIdx = bestIdx
	tc.curRK = bestRK
}

func (tc *multiSegTermCursor) skipTo(target int64) bool {
	if tc.exhausted || tc.err != nil {
		return false
	}
	if tc.initialized && tc.curIdx >= 0 && tc.curRK >= target {
		return true
	}
	tc.initialized = true
	for _, sc := range tc.segCursors {
		if !sc.exhausted {
			sc.skipTo(target)
		}
	}
	tc.refreshMin()
	return !tc.exhausted
}

func (tc *multiSegTermCursor) next() bool {
	if tc.exhausted || tc.err != nil {
		return false
	}
	if !tc.initialized {
		return tc.skipTo(math.MinInt64)
	}
	if tc.curIdx >= 0 {
		tc.segCursors[tc.curIdx].next()
	}
	tc.refreshMin()
	return !tc.exhausted
}

func (tc *multiSegTermCursor) currentPosting() postingEntry {
	sc := tc.segCursors[tc.curIdx]
	return sc.entries[sc.entryIdx]
}

func (tc *multiSegTermCursor) score() float64 {
	if tc.scorer == nil || tc.exhausted || tc.curIdx < 0 {
		return 0
	}
	sc := tc.segCursors[tc.curIdx]
	entry := sc.entries[sc.entryIdx]
	flens, ok := sc.seg.docFieldLens(entry.RowKey)
	if !ok {
		tc.err = ErrCorruptIndex
		return 0
	}
	clear(tc.tfScratch)
	for _, pf := range entry.Fields {
		if len(tc.allowedFields) > 0 &&
			(pf.FieldIdx < 0 || pf.FieldIdx >= len(tc.allowedFields) || !tc.allowedFields[pf.FieldIdx]) {
			continue
		}
		tc.tfScratch[pf.FieldIdx] = pf.TF
	}
	return tc.scorer.ScoreTerm(tc.df, tc.tfScratch, flens, tc.weights)
}

func (tc *multiSegTermCursor) blockMaxAt(docID int64) (ub float64, zoneEnd int64) {
	if tc.exhausted {
		return 0, math.MaxInt64
	}
	zoneEnd = math.MaxInt64
	for _, sc := range tc.segCursors {
		if sc.exhausted {
			continue
		}
		subUB, subEnd := sc.blockMaxAt(docID)
		if subUB > ub {
			ub = subUB
		}
		if subEnd < zoneEnd {
			zoneEnd = subEnd
		}
	}
	return ub, zoneEnd
}

type clauseCursor interface {
	curDoc() (int64, bool)
	skipTo(target int64) bool
	skipToEOF()
	next() bool
	score() float64
	maxScore() float64
	blockMaxAt(docID int64) (ub float64, zoneEnd int64)
	estDocs() uint64
	lastErr() error
}

func (tc *multiSegTermCursor) lastErr() error { return tc.err }

func (tc *multiSegTermCursor) skipToEOF() {
	if tc.exhausted {
		return
	}
	for _, sc := range tc.segCursors {
		sc.skipToEOF()
	}
	tc.exhausted = true
	tc.curIdx = -1
}

type phraseCursor struct {
	unique          []*multiSegTermCursor
	evalOrder       []*multiSegTermCursor
	slotToUniq      []int
	allowedFields   []bool
	termUB          float64
	curRK           int64
	initialized     bool
	exhausted       bool
	err             error
	posListsScratch [][]uint32
}

func (pc *phraseCursor) estDocs() uint64   { return pc.evalOrder[0].estDocs() }
func (pc *phraseCursor) maxScore() float64 { return pc.termUB }
func (pc *phraseCursor) lastErr() error    { return pc.err }

func (pc *phraseCursor) skipToEOF() {
	if pc.exhausted {
		return
	}
	for _, u := range pc.unique {
		u.skipToEOF()
	}
	pc.exhausted = true
}

func (pc *phraseCursor) curDoc() (int64, bool) {
	if pc.exhausted || !pc.initialized {
		return 0, false
	}
	return pc.curRK, true
}

func (pc *phraseCursor) skipTo(target int64) bool {
	if pc.exhausted || pc.err != nil {
		return false
	}
	if pc.initialized && pc.curRK >= target {
		return true
	}
	pc.initialized = true
	if !pc.evalOrder[0].skipTo(target) {
		pc.err = pc.evalOrder[0].err
		pc.exhausted = true
		return false
	}
	return pc.alignFromFirst()
}

func (pc *phraseCursor) next() bool {
	if pc.exhausted || pc.err != nil {
		return false
	}
	if !pc.initialized {
		return pc.skipTo(math.MinInt64)
	}
	if !pc.evalOrder[0].next() {
		pc.err = pc.evalOrder[0].err
		pc.exhausted = true
		return false
	}
	return pc.alignFromFirst()
}

func (pc *phraseCursor) alignFromFirst() bool {
	for {
		cand, ok := pc.evalOrder[0].curDoc()
		if !ok {
			pc.err = pc.evalOrder[0].err
			pc.exhausted = true
			return false
		}
		aligned := true
		for i := 1; i < len(pc.evalOrder); i++ {
			c := pc.evalOrder[i]
			if !c.skipTo(cand) {
				pc.err = c.err
				pc.exhausted = true
				return false
			}
			d, _ := c.curDoc()
			if d > cand {
				if !pc.evalOrder[0].skipTo(d) {
					pc.err = pc.evalOrder[0].err
					pc.exhausted = true
					return false
				}
				aligned = false
				break
			}
		}
		if !aligned {
			continue
		}
		if pc.matchesPositions() {
			pc.curRK = cand
			return true
		}
		if !pc.evalOrder[0].next() {
			pc.err = pc.evalOrder[0].err
			pc.exhausted = true
			return false
		}
	}
}

func (pc *phraseCursor) matchesPositions() bool {
	firstEntry := pc.unique[pc.slotToUniq[0]].currentPosting()
	for _, pf0 := range firstEntry.Fields {
		if len(pc.allowedFields) > 0 &&
			(pf0.FieldIdx < 0 || pf0.FieldIdx >= len(pc.allowedFields) || !pc.allowedFields[pf0.FieldIdx]) {
			continue
		}
		field := pf0.FieldIdx
		if cap(pc.posListsScratch) < len(pc.slotToUniq) {
			pc.posListsScratch = make([][]uint32, len(pc.slotToUniq))
		}
		posLists := pc.posListsScratch[:len(pc.slotToUniq)]
		posLists[0] = pf0.Positions
		hasFieldAll := true
		for slot := 1; slot < len(pc.slotToUniq); slot++ {
			ent := pc.unique[pc.slotToUniq[slot]].currentPosting()
			var found []uint32
			for _, pf := range ent.Fields {
				if pf.FieldIdx == field {
					found = pf.Positions
					break
				}
			}
			if len(found) == 0 {
				hasFieldAll = false
				break
			}
			posLists[slot] = found
		}
		if !hasFieldAll {
			continue
		}
		if hasConsecutivePositions(posLists) {
			return true
		}
	}
	return false
}

func hasConsecutivePositions(posLists [][]uint32) bool {
	if len(posLists) == 0 {
		return false
	}
	for _, startPos := range posLists[0] {
		ok := true
		for offset := 1; offset < len(posLists); offset++ {
			want := startPos + uint32(offset)
			if want < startPos {
				ok = false
				break
			}
			if _, found := slices.BinarySearch(posLists[offset], want); !found {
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

func (pc *phraseCursor) score() float64 {
	var total float64
	for _, uIdx := range pc.slotToUniq {
		total += pc.unique[uIdx].score()
		if pc.unique[uIdx].err != nil {
			pc.err = pc.unique[uIdx].err
			return 0
		}
	}
	return total
}

func (pc *phraseCursor) blockMaxAt(docID int64) (ub float64, zoneEnd int64) {
	if pc.exhausted {
		return 0, math.MaxInt64
	}
	zoneEnd = math.MaxInt64
	for _, uIdx := range pc.slotToUniq {
		c := pc.unique[uIdx]
		if cd, ok := c.curDoc(); ok && cd > docID {
			return 0, cd - 1
		}
		subUB, subEnd := c.blockMaxAt(docID)
		ub += subUB
		if subEnd < zoneEnd {
			zoneEnd = subEnd
		}
	}
	if len(pc.slotToUniq) > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return ub, zoneEnd
}

type andCursor struct {
	scoreOrder  []clauseCursor // original AST order for bit-identical float64 summation
	evalOrder   []clauseCursor // rarest-first order for leapfrog alignment
	neg         []clauseCursor
	termUB      float64
	curRK       int64
	initialized bool
	exhausted   bool
	err         error
}

func (ac *andCursor) estDocs() uint64   { return ac.evalOrder[0].estDocs() }
func (ac *andCursor) maxScore() float64 { return ac.termUB }
func (ac *andCursor) lastErr() error    { return ac.err }

func (ac *andCursor) skipToEOF() {
	if ac.exhausted {
		return
	}
	for _, c := range ac.evalOrder {
		c.skipToEOF()
	}
	ac.exhausted = true
}

func (ac *andCursor) curDoc() (int64, bool) {
	if ac.exhausted || !ac.initialized {
		return 0, false
	}
	return ac.curRK, true
}

func (ac *andCursor) skipTo(target int64) bool {
	if ac.exhausted || ac.err != nil {
		return false
	}
	if ac.initialized && ac.curRK >= target {
		return true
	}
	ac.initialized = true
	if !ac.evalOrder[0].skipTo(target) {
		ac.err = ac.evalOrder[0].lastErr()
		ac.exhausted = true
		return false
	}
	return ac.alignFromFirst()
}

func (ac *andCursor) next() bool {
	if ac.exhausted || ac.err != nil {
		return false
	}
	if !ac.initialized {
		return ac.skipTo(math.MinInt64)
	}
	if !ac.evalOrder[0].next() {
		ac.err = ac.evalOrder[0].lastErr()
		ac.exhausted = true
		return false
	}
	return ac.alignFromFirst()
}

func (ac *andCursor) alignFromFirst() bool {
	for {
		cand, ok := ac.evalOrder[0].curDoc()
		if !ok {
			ac.err = ac.evalOrder[0].lastErr()
			ac.exhausted = true
			return false
		}
		aligned := true
		for i := 1; i < len(ac.evalOrder); i++ {
			c := ac.evalOrder[i]
			if !c.skipTo(cand) {
				ac.err = c.lastErr()
				ac.exhausted = true
				return false
			}
			d, _ := c.curDoc()
			if d > cand {
				if !ac.evalOrder[0].skipTo(d) {
					ac.err = ac.evalOrder[0].lastErr()
					ac.exhausted = true
					return false
				}
				aligned = false
				break
			}
		}
		if !aligned {
			continue
		}
		if ac.isNegated(cand) {
			if ac.err != nil {
				ac.exhausted = true
				return false
			}
			if !ac.evalOrder[0].next() {
				ac.err = ac.evalOrder[0].lastErr()
				ac.exhausted = true
				return false
			}
			continue
		}
		ac.curRK = cand
		return true
	}
}

func (ac *andCursor) isNegated(docID int64) bool {
	for _, nc := range ac.neg {
		if !nc.skipTo(docID) {
			if nc.lastErr() != nil {
				ac.err = nc.lastErr()
				return true
			}
			continue
		}
		if d, ok := nc.curDoc(); ok && d == docID {
			return true
		}
	}
	return false
}

func (ac *andCursor) score() float64 {
	var total float64
	for _, c := range ac.scoreOrder {
		total += c.score()
		if c.lastErr() != nil {
			ac.err = c.lastErr()
			return 0
		}
	}
	return total
}

func (ac *andCursor) blockMaxAt(docID int64) (ub float64, zoneEnd int64) {
	if ac.exhausted {
		return 0, math.MaxInt64
	}
	zoneEnd = math.MaxInt64
	for _, c := range ac.scoreOrder {
		if cd, ok := c.curDoc(); ok && cd > docID {
			return 0, cd - 1
		}
		subUB, subEnd := c.blockMaxAt(docID)
		ub += subUB
		if subEnd < zoneEnd {
			zoneEnd = subEnd
		}
	}
	if len(ac.scoreOrder) > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return ub, zoneEnd
}

type orCursor struct {
	clauses          []clauseCursor
	active           []clauseCursor
	slotScores       []float64
	slotMatched      []bool
	slotBounds       []float64
	slotBoundMatched []bool
	termUB           float64
	estDocCount      uint64
	curRK            int64
	curScore         float64
	initialized      bool
	exhausted        bool
	err              error
}

func newOrCursor(clauses []clauseCursor) *orCursor {
	var ub float64
	var est uint64
	for _, c := range clauses {
		ub += c.maxScore()
		est += c.estDocs()
	}
	if len(clauses) > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return &orCursor{
		clauses:          clauses,
		slotScores:       make([]float64, len(clauses)),
		slotMatched:      make([]bool, len(clauses)),
		slotBounds:       make([]float64, len(clauses)),
		slotBoundMatched: make([]bool, len(clauses)),
		termUB:           ub,
		estDocCount:      est,
	}
}

func (oc *orCursor) estDocs() uint64   { return oc.estDocCount }
func (oc *orCursor) maxScore() float64 { return oc.termUB }
func (oc *orCursor) lastErr() error    { return oc.err }

func (oc *orCursor) skipToEOF() {
	if oc.exhausted {
		return
	}
	for _, c := range oc.clauses {
		c.skipToEOF()
	}
	oc.exhausted = true
}

func (oc *orCursor) curDoc() (int64, bool) {
	if oc.exhausted || !oc.initialized {
		return 0, false
	}
	return oc.curRK, true
}

func (oc *orCursor) skipTo(target int64) bool {
	if oc.exhausted || oc.err != nil {
		return false
	}
	if oc.initialized && oc.curRK >= target {
		return true
	}
	oc.initialized = true
	oc.active = oc.active[:0]
	for _, c := range oc.clauses {
		if c.skipTo(target) {
			oc.active = append(oc.active, c)
		} else if c.lastErr() != nil {
			oc.err = c.lastErr()
			oc.exhausted = true
			return false
		}
	}
	return oc.computeMin()
}

func (oc *orCursor) next() bool {
	if oc.exhausted || oc.err != nil {
		return false
	}
	if !oc.initialized {
		return oc.skipTo(math.MinInt64)
	}
	kept := oc.active[:0]
	for _, c := range oc.active {
		if d, ok := c.curDoc(); ok && d == oc.curRK {
			if !c.next() {
				if c.lastErr() != nil {
					oc.err = c.lastErr()
					oc.exhausted = true
					return false
				}
				continue
			}
		}
		kept = append(kept, c)
	}
	oc.active = kept
	return oc.computeMin()
}

func (oc *orCursor) computeMin() bool {
	if len(oc.active) == 0 {
		oc.exhausted = true
		return false
	}
	minRK, _ := oc.active[0].curDoc()
	for _, c := range oc.active[1:] {
		if d, _ := c.curDoc(); d < minRK {
			minRK = d
		}
	}
	oc.curRK = minRK
	var total float64
	for _, c := range oc.clauses {
		if d, ok := c.curDoc(); ok && d == minRK {
			total += c.score()
			if c.lastErr() != nil {
				oc.err = c.lastErr()
				oc.exhausted = true
				return false
			}
		}
	}
	oc.curScore = total
	return true
}

func (oc *orCursor) score() float64 {
	return oc.curScore
}

func (oc *orCursor) blockMaxAt(docID int64) (ub float64, zoneEnd int64) {
	if oc.exhausted {
		return 0, math.MaxInt64
	}
	zoneEnd = math.MaxInt64
	count := 0
	for _, c := range oc.clauses {
		if cd, ok := c.curDoc(); ok && cd > docID {
			if cd-1 < zoneEnd {
				zoneEnd = cd - 1
			}
			continue
		}
		subUB, subEnd := c.blockMaxAt(docID)
		if subUB > 0 {
			count++
		}
		ub += subUB
		if subEnd < zoneEnd {
			zoneEnd = subEnd
		}
	}
	if count > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return ub, zoneEnd
}

type queryCompiler struct {
	segs          []*searchSegment
	vis           *visibilityResolver
	scorer        *fts.BM25FScorer
	weights       []float64
	colMap        map[string]int
	allowedFields []bool
	tokenizer     fts.TokenizerKind
	stats         *searchStats
}

func (qc *queryCompiler) prepareDictionaries(node fts.QueryNode) error {
	if node == nil {
		return nil
	}
	for _, s := range qc.segs {
		if s.hdr.TermCount > 0 {
			if err := s.loadDictionary(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (qc *queryCompiler) resolveAllowedMask(col string) ([]bool, error) {
	if col == "" {
		return qc.allowedFields, nil
	}
	if qc.colMap == nil {
		return nil, fmt.Errorf("%w: column qualifier %q without ColumnNames", ErrInvalidArgument, col)
	}
	fIdx, ok := qc.colMap[strings.ToLower(col)]
	if !ok {
		return nil, fmt.Errorf("%w: unknown column %q", fts.ErrInvalidQuery, col)
	}
	if len(qc.allowedFields) > 0 && !qc.allowedFields[fIdx] {
		return nil, fmt.Errorf("%w: column %q is outside search column scope", fts.ErrInvalidQuery, col)
	}
	mask := make([]bool, len(qc.colMap))
	mask[fIdx] = true
	return mask, nil
}

func (qc *queryCompiler) compile(node fts.QueryNode) (clauseCursor, bool, error) {
	switch n := node.(type) {
	case *fts.TermNode:
		return qc.compileTerm(n)
	case *fts.PhraseNode:
		return qc.compilePhrase(n)
	case *fts.AndNode:
		return qc.compileAnd(n)
	case *fts.OrNode:
		return qc.compileOr(n)
	case *fts.NotNode:
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (qc *queryCompiler) compileTerm(n *fts.TermNode) (clauseCursor, bool, error) {
	mask, err := qc.resolveAllowedMask(n.Column)
	if err != nil {
		return nil, false, err
	}
	if !n.Prefix {
		tc, ok, err := buildTermCursor(qc.segs, qc.vis, qc.scorer, qc.weights, n.Term, mask, false)
		return tc, ok, err
	}

	termSet := make(map[string]struct{})
	for _, s := range qc.segs {
		s.collectPrefixTerms(n.Term, mask, termSet)
	}
	if len(termSet) == 0 {
		return nil, false, nil
	}
	terms := make([]string, 0, len(termSet))
	for t := range termSet {
		terms = append(terms, t)
	}
	slices.Sort(terms)

	clauses := make([]clauseCursor, 0, len(terms))
	for _, t := range terms {
		tc, ok, err := buildTermCursor(qc.segs, qc.vis, qc.scorer, qc.weights, t, mask, false)
		if err != nil {
			return nil, false, err
		}
		if ok {
			clauses = append(clauses, tc)
		}
	}
	if len(clauses) == 0 {
		return nil, false, nil
	}
	if len(clauses) == 1 {
		return clauses[0], true, nil
	}
	return newOrCursor(clauses), true, nil
}

func (qc *queryCompiler) compilePhrase(n *fts.PhraseNode) (clauseCursor, bool, error) {
	mask, err := qc.resolveAllowedMask(n.Column)
	if err != nil {
		return nil, false, err
	}
	if len(n.Terms) == 0 {
		return nil, false, nil
	}
	if qc.tokenizer == fts.TokenizerTrigram {
		children := make([]fts.QueryNode, len(n.Terms))
		for i, t := range n.Terms {
			children[i] = &fts.TermNode{Column: n.Column, Term: t}
		}
		return qc.compileAnd(&fts.AndNode{Children: children})
	}

	uniqIdxByTerm := make(map[string]int, len(n.Terms))
	unique := make([]*multiSegTermCursor, 0, len(n.Terms))
	slotToUniq := make([]int, len(n.Terms))
	var ub float64

	for i, t := range n.Terms {
		uIdx, seen := uniqIdxByTerm[t]
		if !seen {
			tc, ok, err := buildTermCursor(qc.segs, qc.vis, qc.scorer, qc.weights, t, mask, true)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				return nil, false, nil
			}
			uIdx = len(unique)
			uniqIdxByTerm[t] = uIdx
			unique = append(unique, tc)
		}
		slotToUniq[i] = uIdx
		ub += unique[uIdx].maxScore()
	}
	if len(n.Terms) > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}

	evalOrder := slices.Clone(unique)
	slices.SortFunc(evalOrder, func(a, b *multiSegTermCursor) int {
		return cmp.Compare(a.estDocs(), b.estDocs())
	})

	return &phraseCursor{
		unique:        unique,
		evalOrder:     evalOrder,
		slotToUniq:    slotToUniq,
		allowedFields: mask,
		termUB:        ub,
	}, true, nil
}

func (qc *queryCompiler) compileAnd(n *fts.AndNode) (clauseCursor, bool, error) {
	var pos []clauseCursor
	var neg []clauseCursor
	var ub float64

	for _, child := range n.Children {
		if nn, isNot := child.(*fts.NotNode); isNot {
			nc, ok, err := qc.compile(nn.Child)
			if err != nil {
				return nil, false, err
			}
			if ok {
				neg = append(neg, nc)
			}
			continue
		}
		pc, ok, err := qc.compile(child)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		pos = append(pos, pc)
		ub += pc.maxScore()
	}
	if len(pos) == 0 {
		return nil, false, nil
	}
	if len(pos) == 1 && len(neg) == 0 {
		return pos[0], true, nil
	}
	if len(pos) > 1 {
		ub = math.Nextafter(ub, math.Inf(1))
	}

	evalOrder := slices.Clone(pos)
	slices.SortFunc(evalOrder, func(a, b clauseCursor) int {
		return cmp.Compare(a.estDocs(), b.estDocs())
	})

	return &andCursor{
		scoreOrder: pos,
		evalOrder:  evalOrder,
		neg:        neg,
		termUB:     ub,
	}, true, nil
}

func (qc *queryCompiler) compileOr(n *fts.OrNode) (clauseCursor, bool, error) {
	clauses := make([]clauseCursor, 0, len(n.Children))
	for _, child := range n.Children {
		c, ok, err := qc.compile(child)
		if err != nil {
			return nil, false, err
		}
		if ok {
			clauses = append(clauses, c)
		}
	}
	if len(clauses) == 0 {
		return nil, false, nil
	}
	if len(clauses) == 1 {
		return clauses[0], true, nil
	}
	return newOrCursor(clauses), true, nil
}

func hitBetter(a, b SearchHit) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.RowKey < b.RowKey
}

type minHitHeap []SearchHit

func (h minHitHeap) Len() int           { return len(h) }
func (h minHitHeap) Less(i, j int) bool { return !hitBetter(h[i], h[j]) }
func (h minHitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minHitHeap) Push(x any)        { *h = append(*h, x.(SearchHit)) }
func (h *minHitHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func canPrune(ub float64, docStart int64, worst SearchHit) bool {
	return ub < worst.Score || (ub == worst.Score && docStart > worst.RowKey)
}

func coalescePruneZone(
	worst SearchHit,
	startDoc int64,
	initUB float64,
	initZoneEnd int64,
	eval func(docID int64) (ub float64, zoneEnd int64),
) (target int64, hasNext, pruned bool) {
	if !canPrune(initUB, startDoc, worst) {
		return 0, false, false
	}
	zoneEnd := initZoneEnd
	for {
		nextDoc, ok := nextRowKey(zoneEnd)
		if !ok {
			return 0, false, true
		}
		ub, ze := eval(nextDoc)
		if !canPrune(ub, nextDoc, worst) || ze <= zoneEnd {
			return nextDoc, true, true
		}
		zoneEnd = ze
	}
}

func nextRowKey(rk int64) (int64, bool) {
	if rk == math.MaxInt64 {
		return 0, false
	}
	return rk + 1, true
}

func sortHits(hits []SearchHit) {
	slices.SortFunc(hits, func(a, b SearchHit) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return cmp.Compare(a.RowKey, b.RowKey)
	})
}

func executeCursor(root clauseCursor, topK int) ([]SearchHit, error) {
	switch c := root.(type) {
	case *orCursor:
		if topK > 0 {
			return runOrBMW(c, topK)
		}
	case *andCursor:
		if topK > 0 {
			return runAndBMW(c, topK)
		}
	}
	return runGenericCursor(root, topK)
}

func runGenericCursor(c clauseCursor, topK int) ([]SearchHit, error) {
	if !c.skipTo(math.MinInt64) {
		return nil, c.lastErr()
	}

	var allHits []SearchHit
	var topHeap minHitHeap
	if topK > 0 {
		topHeap = make(minHitHeap, 0, min(topK, 1024))
	}

	for {
		docID, ok := c.curDoc()
		if !ok {
			break
		}
		if topK > 0 && len(topHeap) == topK {
			worst := topHeap[0]
			ub, zoneEnd := c.blockMaxAt(docID)
			if target, hasNext, pruned := coalescePruneZone(worst, docID, ub, zoneEnd, c.blockMaxAt); pruned {
				if !hasNext {
					c.skipToEOF()
					break
				}
				if !c.skipTo(target) {
					break
				}
				continue
			}
		}

		sc := c.score()
		if c.lastErr() != nil {
			return nil, c.lastErr()
		}
		hit := SearchHit{RowKey: docID, Score: sc}
		if topK <= 0 {
			allHits = append(allHits, hit)
		} else if len(topHeap) < topK {
			topHeap = append(topHeap, hit)
			if len(topHeap) == topK {
				heap.Init(&topHeap)
			}
		} else if hitBetter(hit, topHeap[0]) {
			topHeap[0] = hit
			heap.Fix(&topHeap, 0)
		}

		if !c.next() {
			break
		}
	}
	if c.lastErr() != nil {
		return nil, c.lastErr()
	}
	if topK <= 0 {
		sortHits(allHits)
		return allHits, nil
	}
	sortHits(topHeap)
	return topHeap, nil
}

func runAndBMW(ac *andCursor, topK int) ([]SearchHit, error) {
	if !ac.evalOrder[0].skipTo(math.MinInt64) {
		if ac.evalOrder[0].lastErr() != nil {
			return nil, ac.evalOrder[0].lastErr()
		}
		ac.skipToEOF()
		return nil, nil
	}

	topHeap := make(minHitHeap, 0, min(topK, 1024))
	for {
		cand, ok := ac.evalOrder[0].curDoc()
		if !ok {
			if ac.evalOrder[0].lastErr() != nil {
				return nil, ac.evalOrder[0].lastErr()
			}
			ac.skipToEOF()
			break
		}

		if len(topHeap) == topK {
			ub, zoneEnd := ac.blockMaxAt(cand)
			if target, hasNext, pruned := coalescePruneZone(topHeap[0], cand, ub, zoneEnd, ac.blockMaxAt); pruned {
				if !hasNext {
					ac.skipToEOF()
					break
				}
				if !ac.evalOrder[0].skipTo(target) {
					if ac.evalOrder[0].lastErr() != nil {
						return nil, ac.evalOrder[0].lastErr()
					}
					ac.skipToEOF()
					break
				}
				continue
			}
		}

		aligned := true
		for i := 1; i < len(ac.evalOrder); i++ {
			c := ac.evalOrder[i]
			if !c.skipTo(cand) {
				if c.lastErr() != nil {
					return nil, c.lastErr()
				}
				ac.skipToEOF()
				sortHits(topHeap)
				return topHeap, nil
			}
			d, _ := c.curDoc()
			if d > cand {
				if !ac.evalOrder[0].skipTo(d) {
					if ac.evalOrder[0].lastErr() != nil {
						return nil, ac.evalOrder[0].lastErr()
					}
					ac.skipToEOF()
					sortHits(topHeap)
					return topHeap, nil
				}
				aligned = false
				break
			}
		}
		if !aligned {
			continue
		}

		if ac.isNegated(cand) {
			if ac.err != nil {
				return nil, ac.err
			}
			if !ac.evalOrder[0].next() {
				if ac.evalOrder[0].lastErr() != nil {
					return nil, ac.evalOrder[0].lastErr()
				}
				ac.skipToEOF()
				break
			}
			continue
		}

		sc := ac.score()
		if ac.err != nil {
			return nil, ac.err
		}
		hit := SearchHit{RowKey: cand, Score: sc}
		if len(topHeap) < topK {
			topHeap = append(topHeap, hit)
			if len(topHeap) == topK {
				heap.Init(&topHeap)
			}
		} else if hitBetter(hit, topHeap[0]) {
			topHeap[0] = hit
			heap.Fix(&topHeap, 0)
		}

		if !ac.evalOrder[0].next() {
			if ac.evalOrder[0].lastErr() != nil {
				return nil, ac.evalOrder[0].lastErr()
			}
			ac.skipToEOF()
			break
		}
	}

	sortHits(topHeap)
	return topHeap, nil
}

type indexedClause struct {
	idx int
	c   clauseCursor
	rk  int64
}

func runOrBMW(oc *orCursor, topK int) ([]SearchHit, error) {
	active := make([]indexedClause, 0, len(oc.clauses))
	for i, c := range oc.clauses {
		if c.skipTo(math.MinInt64) {
			rk, _ := c.curDoc()
			active = append(active, indexedClause{idx: i, c: c, rk: rk})
		} else if c.lastErr() != nil {
			return nil, c.lastErr()
		}
	}
	if len(active) == 0 {
		return nil, nil
	}

	topHeap := make(minHitHeap, 0, min(topK, 1024))
	slotScores := oc.slotScores
	slotMatched := oc.slotMatched
	slotBounds := oc.slotBounds
	slotBoundMatched := oc.slotBoundMatched

	for len(active) > 0 {
		slices.SortFunc(active, func(a, b indexedClause) int {
			if a.rk != b.rk {
				return cmp.Compare(a.rk, b.rk)
			}
			return cmp.Compare(a.idx, b.idx)
		})

		if len(topHeap) < topK {
			docID := active[0].rk
			if err := scoreAndAdvanceAt(active, docID, slotScores, slotMatched, &topHeap, topK); err != nil {
				return nil, err
			}
			active = compactActive(active)
			continue
		}

		worst := topHeap[0]
		clear(slotBoundMatched)
		p := -1
		for i, ic := range active {
			slotBounds[ic.idx] = ic.c.maxScore()
			slotBoundMatched[ic.idx] = true
			if sumMatchedBoundsAST(slotBounds, slotBoundMatched) >= worst.Score {
				p = i
				break
			}
		}
		clear(slotBoundMatched)
		if p == -1 {
			for i := range active {
				active[i].c.skipToEOF()
			}
			break
		}

		pivotDoc := active[p].rk
		if active[0].rk < pivotDoc {
			for i := range p {
				if active[i].rk < pivotDoc {
					if active[i].c.skipTo(pivotDoc) {
						active[i].rk, _ = active[i].c.curDoc()
					} else {
						if active[i].c.lastErr() != nil {
							return nil, active[i].c.lastErr()
						}
						active[i].c = nil
					}
				}
			}
			active = compactActive(active)
			continue
		}

		evalAt := func(docID int64) (float64, int64) {
			ze := int64(math.MaxInt64)
			for _, ic := range active {
				if ic.rk <= docID {
					ub, subEnd := ic.c.blockMaxAt(docID)
					slotBounds[ic.idx] = ub
					slotBoundMatched[ic.idx] = true
					if subEnd < ze {
						ze = subEnd
					}
				} else if ic.rk-1 < ze {
					ze = ic.rk - 1
				}
			}
			bms := sumMatchedBoundsAST(slotBounds, slotBoundMatched)
			clear(slotBoundMatched)
			return bms, ze
		}

		blockMaxSum, zoneEnd := evalAt(pivotDoc)
		if target, hasNext, pruned := coalescePruneZone(worst, pivotDoc, blockMaxSum, zoneEnd, evalAt); pruned {
			for i := range active {
				if hasNext && active[i].rk >= target {
					continue
				}
				if !hasNext {
					active[i].c.skipToEOF()
					active[i].c = nil
					continue
				}
				if active[i].c.skipTo(target) {
					active[i].rk, _ = active[i].c.curDoc()
				} else {
					if active[i].c.lastErr() != nil {
						return nil, active[i].c.lastErr()
					}
					active[i].c = nil
				}
			}
			active = compactActive(active)
			continue
		}

		if err := scoreAndAdvanceAt(active, pivotDoc, slotScores, slotMatched, &topHeap, topK); err != nil {
			return nil, err
		}
		active = compactActive(active)
	}

	sortHits(topHeap)
	return topHeap, nil
}

func scoreAndAdvanceAt(
	active []indexedClause,
	docID int64,
	slotScores []float64,
	slotMatched []bool,
	topHeap *minHitHeap,
	topK int,
) error {
	for i := range active {
		if active[i].rk != docID {
			break
		}
		sc := active[i].c.score()
		if active[i].c.lastErr() != nil {
			return active[i].c.lastErr()
		}
		slotScores[active[i].idx] = sc
		slotMatched[active[i].idx] = true

		if active[i].c.next() {
			active[i].rk, _ = active[i].c.curDoc()
		} else {
			if active[i].c.lastErr() != nil {
				return active[i].c.lastErr()
			}
			active[i].c = nil
		}
	}

	var total float64
	for i, matched := range slotMatched {
		if matched {
			total += slotScores[i]
			slotMatched[i] = false
		}
	}

	hit := SearchHit{RowKey: docID, Score: total}
	if len(*topHeap) < topK {
		*topHeap = append(*topHeap, hit)
		if len(*topHeap) == topK {
			heap.Init(topHeap)
		}
	} else if hitBetter(hit, (*topHeap)[0]) {
		(*topHeap)[0] = hit
		heap.Fix(topHeap, 0)
	}
	return nil
}

func sumMatchedBoundsAST(bounds []float64, matched []bool) float64 {
	var total float64
	matches := 0
	for i, ok := range matched {
		if !ok {
			continue
		}
		total += bounds[i]
		matches++
		if matches > 1 {
			total = math.Nextafter(total, math.Inf(1))
		}
	}
	return total
}

func compactActive(active []indexedClause) []indexedClause {
	out := active[:0]
	for _, ic := range active {
		if ic.c != nil {
			out = append(out, ic)
		}
	}
	return out
}
