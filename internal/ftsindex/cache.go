package ftsindex

import (
	"container/list"
	"context"
	"encoding/binary"
	"slices"
	"sync"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

// DefaultSegmentCacheBytes bounds an engine's immutable FTS segment cache.
const DefaultSegmentCacheBytes = 16 << 20

// SegmentCacheStats records FTS segment and visibility cache hit/miss counts.
type SegmentCacheStats struct {
	SegHits   uint64
	SegMisses uint64
	VisHits   uint64
	VisMisses uint64
}

type segmentCacheKey struct {
	schemaEpoch    uint64
	manifestID     page.ID
	segmentID      uint64
	headPageID     page.ID
	pageCount      uint32
	streamByteLen  uint64
	docCount       uint32
	tombstoneCount uint32
	fieldCount     int
	tokenizer      fts.TokenizerKind
}

type visCacheKey struct {
	schemaEpoch  uint64
	manifestID   page.ID
	segCount     int
	liveDocCount uint64
	segHash      uint64
}

type cachedSegment struct {
	hdr         segmentHeader
	seg         segmentMeta
	payloadLen  int
	docs        []docMetaEntry
	tombs       []int64
	dict        []dictEntry
	totalBlocks uint32
	blocks      []blockDirEntry
	estBytes    int64

	pagesMu sync.RWMutex
	chain   segmentChainCursor
}

type segmentChainCursor struct {
	pageIDs     []page.ID
	pageEndOffs []uint64
	nextPageID  page.ID
	seenPages   map[page.ID]struct{}
}

func (c *segmentChainCursor) lastEndOff() uint64 {
	if len(c.pageEndOffs) == 0 {
		return 0
	}
	return c.pageEndOffs[len(c.pageEndOffs)-1]
}

func (c *segmentChainCursor) locatePage(absStart uint64) (seq int, id page.ID, pageStart, pageEnd uint64, ok bool) {
	lo, hi := 0, len(c.pageEndOffs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if c.pageEndOffs[mid] > absStart {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo >= len(c.pageEndOffs) {
		return 0, 0, 0, 0, false
	}
	if lo > 0 {
		pageStart = c.pageEndOffs[lo-1]
	}
	return lo, c.pageIDs[lo], pageStart, c.pageEndOffs[lo], true
}

func (c *segmentChainCursor) pageAt(seq int) (id page.ID, pageStart, pageEnd uint64, ok bool) {
	if seq < 0 || seq >= len(c.pageEndOffs) {
		return 0, 0, 0, false
	}
	if seq > 0 {
		pageStart = c.pageEndOffs[seq-1]
	}
	return c.pageIDs[seq], pageStart, c.pageEndOffs[seq], true
}

func (c *segmentChainCursor) stepPage(
	ctx context.Context,
	r pager.PageReader,
	seg segmentMeta,
	payloadLen int,
	totalPages uint32,
	schemaRoot page.ID,
	onPayload func(seq uint32, chunk []byte),
) error {
	if c.nextPageID == 0 {
		return ErrCorruptIndex
	}
	seq := uint32(len(c.pageIDs))
	if seq >= seg.PageCount || seq >= totalPages {
		return ErrCorruptIndex
	}
	currID := c.nextPageID
	if _, dup := c.seenPages[currID]; dup {
		return ErrCorruptIndex
	}

	v, err := r.ReadPage(ctx, currID)
	if err != nil {
		return wrapPageErr(err)
	}
	ch, err := readChainPageHeader(v, currID, page.KindFTSSegment, seq, payloadLen, totalPages, schemaRoot)
	if err != nil {
		v.Release()
		return err
	}
	if (seq == seg.PageCount-1) != (ch.nextID == 0) {
		v.Release()
		return ErrCorruptIndex
	}
	newEnd := c.lastEndOff() + uint64(ch.chunkLen)
	if newEnd > seg.StreamByteLen || (ch.nextID == 0 && newEnd != seg.StreamByteLen) {
		v.Release()
		return ErrCorruptIndex
	}
	if onPayload != nil {
		onPayload(seq, v.Payload()[:ch.chunkLen])
	}
	v.Release()

	if c.seenPages == nil {
		c.seenPages = make(map[page.ID]struct{}, 4)
	}
	c.seenPages[currID] = struct{}{}
	c.pageIDs = append(c.pageIDs, currID)
	c.pageEndOffs = append(c.pageEndOffs, newEnd)
	c.nextPageID = ch.nextID
	if c.nextPageID == 0 {
		c.seenPages = nil
	}
	return nil
}

func (cs *cachedSegment) ensurePagesUpTo(
	ctx context.Context,
	r pager.PageReader,
	target uint64,
	totalPages uint32,
	schemaRoot page.ID,
) error {
	cs.pagesMu.RLock()
	lastEnd := cs.chain.lastEndOff()
	done := cs.chain.nextPageID == 0
	cs.pagesMu.RUnlock()

	if lastEnd >= target {
		return nil
	}
	if done {
		return ErrCorruptIndex
	}

	cs.pagesMu.Lock()
	defer cs.pagesMu.Unlock()

	for cs.chain.lastEndOff() < target {
		if err := cs.chain.stepPage(ctx, r, cs.seg, cs.payloadLen, totalPages, schemaRoot, nil); err != nil {
			return err
		}
	}
	return nil
}

func (cs *cachedSegment) locatePage(absStart uint64) (seq int, id page.ID, pageStart, pageEnd uint64, ok bool) {
	cs.pagesMu.RLock()
	defer cs.pagesMu.RUnlock()
	return cs.chain.locatePage(absStart)
}

func (cs *cachedSegment) pageAt(seq int) (id page.ID, pageStart, pageEnd uint64, ok bool) {
	cs.pagesMu.RLock()
	defer cs.pagesMu.RUnlock()
	return cs.chain.pageAt(seq)
}

type cacheEntryKind uint8

const (
	cacheEntrySegment cacheEntryKind = iota + 1
	cacheEntryVis
)

type lruCacheEntry struct {
	kind     cacheEntryKind
	epoch    uint64
	segKey   segmentCacheKey
	visKey   visCacheKey
	seg      *cachedSegment
	segKeys  []segmentCacheKey
	vis      *visibilityResolver
	estBytes int64
}

// SegmentCache is a bounded LRU cache of immutable committed FTS segments and
// visibility maps, scoped to a single engine/database instance.
type SegmentCache struct {
	maxBytes int64

	mu            sync.Mutex
	usedBytes     int64
	minValidEpoch uint64
	ll            list.List
	segs          map[segmentCacheKey]*list.Element
	vis           map[visCacheKey]*list.Element
	stats         SegmentCacheStats
}

// NewSegmentCache creates a bounded LRU cache capped at maxBytes.
// When maxBytes <= 0, caching is disabled.
func NewSegmentCache(maxBytes int64) *SegmentCache {
	c := &SegmentCache{maxBytes: max(maxBytes, 0)}
	if c.maxBytes > 0 {
		c.segs = make(map[segmentCacheKey]*list.Element, 32)
		c.vis = make(map[visCacheKey]*list.Element, 16)
	}
	return c
}

// Stats returns a snapshot of cache hit and miss counts.
func (c *SegmentCache) Stats() SegmentCacheStats {
	if c == nil {
		return SegmentCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// UsedBytes returns the current estimated memory footprint stored in c.
func (c *SegmentCache) UsedBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usedBytes
}

// InvalidateBeforeEpoch removes all cached entries from epochs strictly below
// minEpoch and rejects future cache lookups or insertions below minEpoch.
func (c *SegmentCache) InvalidateBeforeEpoch(minEpoch uint64) {
	if c == nil || c.maxBytes <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if minEpoch > c.minValidEpoch {
		c.minValidEpoch = minEpoch
	}
	for el := c.ll.Front(); el != nil; {
		next := el.Next()
		ent := el.Value.(*lruCacheEntry)
		if ent.epoch < c.minValidEpoch {
			c.removeElementLocked(el, ent)
		}
		el = next
	}
}

// Reset clears all cached entries and resets the minimum valid schema epoch.
func (c *SegmentCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	clear(c.segs)
	clear(c.vis)
	c.ll.Init()
	c.usedBytes = 0
	c.minValidEpoch = 0
}

func (c *SegmentCache) removeElementLocked(el *list.Element, ent *lruCacheEntry) {
	c.ll.Remove(el)
	c.usedBytes = max(c.usedBytes-ent.estBytes, 0)
	switch ent.kind {
	case cacheEntrySegment:
		delete(c.segs, ent.segKey)
	case cacheEntryVis:
		delete(c.vis, ent.visKey)
	}
}

func (c *SegmentCache) evictToFitLocked(incomingBytes int64) bool {
	if incomingBytes < 0 || incomingBytes > c.maxBytes {
		return false
	}
	for c.usedBytes+incomingBytes > c.maxBytes {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		ent := tail.Value.(*lruCacheEntry)
		c.removeElementLocked(tail, ent)
	}
	return true
}

func (c *SegmentCache) getSegment(key segmentCacheKey) (*cachedSegment, bool) {
	if c == nil || c.maxBytes <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if key.schemaEpoch < c.minValidEpoch {
		c.stats.SegMisses++
		return nil, false
	}
	if el, ok := c.segs[key]; ok {
		c.ll.MoveToFront(el)
		c.stats.SegHits++
		return el.Value.(*lruCacheEntry).seg, true
	}
	c.stats.SegMisses++
	return nil, false
}

func (c *SegmentCache) putSegment(key segmentCacheKey, cs *cachedSegment) {
	if c == nil || c.maxBytes <= 0 || cs == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if key.schemaEpoch < c.minValidEpoch {
		return
	}
	if existing, ok := c.segs[key]; ok {
		c.ll.MoveToFront(existing)
		return
	}
	if !c.evictToFitLocked(cs.estBytes) {
		return
	}
	ent := &lruCacheEntry{
		kind:     cacheEntrySegment,
		epoch:    key.schemaEpoch,
		segKey:   key,
		seg:      cs,
		estBytes: cs.estBytes,
	}
	c.segs[key] = c.ll.PushFront(ent)
	c.usedBytes += cs.estBytes
}

func (c *SegmentCache) getVisibility(key visCacheKey, segKeys []segmentCacheKey) (*visibilityResolver, bool) {
	if c == nil || c.maxBytes <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if key.schemaEpoch < c.minValidEpoch {
		c.stats.VisMisses++
		return nil, false
	}
	if el, ok := c.vis[key]; ok {
		ent := el.Value.(*lruCacheEntry)
		if slices.Equal(ent.segKeys, segKeys) {
			c.ll.MoveToFront(el)
			c.stats.VisHits++
			return ent.vis, true
		}
	}
	c.stats.VisMisses++
	return nil, false
}

func (c *SegmentCache) putVisibility(key visCacheKey, segKeys []segmentCacheKey, vis *visibilityResolver) {
	if c == nil || c.maxBytes <= 0 || vis == nil {
		return
	}
	estBytes := estimateVisibilityBytes(len(segKeys), len(vis.owner))
	c.mu.Lock()
	defer c.mu.Unlock()

	if key.schemaEpoch < c.minValidEpoch {
		return
	}
	if existing, ok := c.vis[key]; ok {
		old := existing.Value.(*lruCacheEntry)
		c.removeElementLocked(existing, old)
	}
	if !c.evictToFitLocked(estBytes) {
		return
	}
	ent := &lruCacheEntry{
		kind:     cacheEntryVis,
		epoch:    key.schemaEpoch,
		visKey:   key,
		segKeys:  slices.Clone(segKeys),
		vis:      vis,
		estBytes: estBytes,
	}
	c.vis[key] = c.ll.PushFront(ent)
	c.usedBytes += estBytes
}

func estimateCachedSegmentBytes(cs *cachedSegment) int64 {
	if cs == nil {
		return 0
	}
	fc := max(cs.hdr.FieldCount, 1)
	dictBytes := 0
	if cs.hdr.BlockDirOffset > cs.hdr.DictOffset {
		dictBytes = int(cs.hdr.BlockDirOffset - cs.hdr.DictOffset)
	}
	return 256 +
		int64(len(cs.docs))*24 +
		int64(len(cs.docs))*int64(fc)*4 +
		int64(len(cs.tombs))*8 +
		int64(len(cs.dict))*48 +
		int64(dictBytes) +
		int64(len(cs.blocks))*40 +
		int64(len(cs.blocks))*int64(fc)*8 +
		int64(cs.seg.PageCount)*16
}

func estimateVisibilityBytes(segCount, ownerEntries int) int64 {
	return 128 + int64(segCount)*80 + int64(ownerEntries)*32
}

func computeVisCacheKey(epoch uint64, manifestID page.ID, m *manifest, segKeys []segmentCacheKey) visCacheKey {
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	var b [8]byte
	h := uint64(fnvOffset64)
	mix64 := func(v uint64) {
		binary.LittleEndian.PutUint64(b[:], v)
		for _, c := range b {
			h ^= uint64(c)
			h *= fnvPrime64
		}
	}
	for _, sk := range segKeys {
		mix64(sk.segmentID)
		mix64(uint64(sk.headPageID))
		mix64(uint64(sk.pageCount))
		mix64(sk.streamByteLen)
		mix64(uint64(sk.docCount))
		mix64(uint64(sk.tombstoneCount))
	}
	return visCacheKey{
		schemaEpoch:  epoch,
		manifestID:   manifestID,
		segCount:     len(segKeys),
		liveDocCount: m.LiveDocCount,
		segHash:      h,
	}
}
