package ftsindex

import (
	"cmp"
	"math"
	"slices"
	"sort"

	"ghala.dev/internal/fts"
)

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
