package ftsindex

import (
	"cmp"
	"context"
	"fmt"
	"slices"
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
	// Reserve, if non-nil, is called before appending each retained hit.
	Reserve func(count int) error
}

// TrigramOptions configures trigram posting intersection and optional segment caching.
type TrigramOptions struct {
	Limit int
	Cache *SegmentCache
	// Reserve, if non-nil, is called before appending each matching RowKey.
	Reserve func(count int) error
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
	parsed, err := fts.ParseQuery(query, fts.ParseOptions{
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
		ctx:           ctx,
		segs:          segs,
		vis:           vis,
		scorer:        scorer,
		weights:       opts.Weights,
		colMap:        colMap,
		allowedFields: allowedFields,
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

	hits, err := executeCursor(ctx, rootCursor, opts.TopK, opts.Reserve)
	if err != nil {
		return nil, stats, err
	}
	return hits, stats, nil
}

// IntersectTrigrams returns sorted ascending live RowKeys containing every mandatory
// trigram across all active segments of a trigram index.
func IntersectTrigrams(
	ctx context.Context,
	r pager.PageReader,
	manifestID page.ID,
	trigrams []string,
	opts TrigramOptions,
) ([]int64, error) {
	keys, _, err := intersectTrigramsWithStats(ctx, r, manifestID, trigrams, opts)
	return keys, err
}

func intersectTrigramsWithStats(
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
			return nil, stats, ErrInvalidUTF8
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
		if opts.Reserve != nil {
			if rerr := opts.Reserve(1); rerr != nil {
				return nil, stats, rerr
			}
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
	ownerSeg, ok := v.owner[rowKey]
	return ok && ownerSeg == segIdx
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

	chain          segmentChainCursor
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
			chain := ss.chain
			if chain.nextPageID == 0 {
				chain.seenPages = nil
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
				chain:       chain,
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
		chain:         segmentChainCursor{nextPageID: seg.HeadPageID},
		cachedPageSeq: -1,
	}

	if err := ss.ensurePrefix(segmentHeaderSize); err != nil {
		return nil, err
	}
	hdr, err := decodeSegmentHeader(ss.prefixBuf, false)
	if err != nil {
		return nil, err
	}
	if err := validateSegmentHeaderAgainstMeta(hdr, m, seg); err != nil {
		return nil, err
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
	return s.chain.stepPage(
		s.ctx,
		s.r,
		s.seg,
		s.payloadLen,
		s.totalPages,
		s.schemaRoot,
		func(seq uint32, chunk []byte) {
			if keepInPrefix {
				s.prefixBuf = append(s.prefixBuf, chunk...)
				return
			}
			if cap(s.cachedPageData) < len(chunk) {
				s.cachedPageData = make([]byte, len(chunk))
			}
			s.cachedPageData = s.cachedPageData[:len(chunk)]
			copy(s.cachedPageData, chunk)
			s.cachedPageSeq = int(seq)
		},
	)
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

func (s *searchSegment) collectPrefixTerms(
	prefix string,
	allowedFields []bool,
	out map[string]struct{},
	limit int,
) bool {
	if len(s.dict) == 0 {
		return true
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
		if len(out) > limit {
			return false
		}
	}
	return true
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

func (s *searchSegment) segmentPageAt(seq int) (id page.ID, pageStart, pageEnd uint64, ok bool) {
	if s.cs != nil {
		return s.cs.pageAt(seq)
	}
	return s.chain.pageAt(seq)
}

func (s *searchSegment) readPageBytes(pageSeq int) ([]byte, error) {
	pageID, pageStart, pageEnd, ok := s.segmentPageAt(pageSeq)
	if !ok {
		return nil, ErrCorruptIndex
	}
	if s.cs == nil && pageEnd <= uint64(len(s.prefixBuf)) {
		return s.prefixBuf[pageStart:pageEnd], nil
	}
	if pageSeq == s.cachedPageSeq {
		return s.cachedPageData, nil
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
	var (
		p         int
		pageStart uint64
		pageEnd   uint64
		ok        bool
	)
	if s.cs != nil {
		if err := s.cs.ensurePagesUpTo(s.ctx, s.r, absEnd, s.totalPages, s.schemaRoot); err != nil {
			return nil, err
		}
		p, _, pageStart, pageEnd, ok = s.cs.locatePage(absStart)
	} else {
		if absEnd <= uint64(len(s.prefixBuf)) {
			return s.prefixBuf[absStart:absEnd], nil
		}
		for s.chain.lastEndOff() < absEnd {
			if err := s.readNextChainPage(false); err != nil {
				return nil, err
			}
		}
		p, _, pageStart, pageEnd, ok = s.chain.locatePage(absStart)
	}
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
		_, curStart, curEnd, ok := s.segmentPageAt(p)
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
