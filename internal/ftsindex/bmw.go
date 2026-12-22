package ftsindex

import (
	"cmp"
	"container/heap"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/fts"
)

type queryCompiler struct {
	ctx           context.Context
	segs          []*searchSegment
	vis           *visibilityResolver
	scorer        *fts.BM25FScorer
	weights       []float64
	colMap        map[string]int
	allowedFields []bool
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
		return nil, false, fmt.Errorf("%w: unsupported negation shape", fts.ErrInvalidQuery)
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

	if qc.ctx != nil {
		if err := qc.ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	termSet := make(map[string]struct{})
	for _, s := range qc.segs {
		if qc.ctx != nil {
			if err := qc.ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		if !s.collectPrefixTerms(n.Term, mask, termSet, MaxPrefixExpansions) {
			return nil, false, fmt.Errorf(
				"%w: prefix %q exceeds %d-term expansion limit",
				fts.ErrInvalidQuery,
				n.Term,
				MaxPrefixExpansions,
			)
		}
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
		if qc.ctx != nil {
			if err := qc.ctx.Err(); err != nil {
				return nil, false, err
			}
		}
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

func executeCursor(
	ctx context.Context,
	root clauseCursor,
	topK int,
	reserve func(int) error,
) ([]SearchHit, error) {
	switch c := root.(type) {
	case *orCursor:
		if topK > 0 {
			return runOrBMW(ctx, c, topK, reserve)
		}
	case *andCursor:
		if topK > 0 {
			return runAndBMW(ctx, c, topK, reserve)
		}
	}
	return runGenericCursor(ctx, root, topK, reserve)
}

func runGenericCursor(
	ctx context.Context,
	c clauseCursor,
	topK int,
	reserve func(int) error,
) ([]SearchHit, error) {
	if !c.skipTo(math.MinInt64) {
		return nil, c.lastErr()
	}

	var allHits []SearchHit
	var topHeap minHitHeap
	if topK > 0 {
		topHeap = make(minHitHeap, 0, min(topK, 1024))
	}

	for iter := 0; ; iter++ {
		if ctx != nil && iter&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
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
			if reserve != nil {
				if err := reserve(1); err != nil {
					return nil, err
				}
			}
			allHits = append(allHits, hit)
		} else {
			if reserve != nil && len(topHeap) < topK {
				if err := reserve(1); err != nil {
					return nil, err
				}
			}
			pushTopHit(&topHeap, topK, docID, sc)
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

func runAndBMW(ctx context.Context, ac *andCursor, topK int, reserve func(int) error) ([]SearchHit, error) {
	if !ac.evalOrder[0].skipTo(math.MinInt64) {
		if ac.evalOrder[0].lastErr() != nil {
			return nil, ac.evalOrder[0].lastErr()
		}
		ac.skipToEOF()
		return nil, nil
	}

	topHeap := make(minHitHeap, 0, min(topK, 1024))
	for iter := 0; ; iter++ {
		if ctx != nil && iter&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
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
		if reserve != nil && len(topHeap) < topK {
			if err := reserve(1); err != nil {
				return nil, err
			}
		}
		pushTopHit(&topHeap, topK, cand, sc)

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

func runOrBMW(ctx context.Context, oc *orCursor, topK int, reserve func(int) error) ([]SearchHit, error) {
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
	slotScores := make([]float64, len(oc.clauses))
	slotMatched := make([]bool, len(oc.clauses))
	slotBounds := make([]float64, len(oc.clauses))
	slotBoundMatched := make([]bool, len(oc.clauses))

	for iter := 0; len(active) > 0; iter++ {
		if ctx != nil && iter&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		slices.SortFunc(active, func(a, b indexedClause) int {
			if a.rk != b.rk {
				return cmp.Compare(a.rk, b.rk)
			}
			return cmp.Compare(a.idx, b.idx)
		})

		if len(topHeap) < topK {
			docID := active[0].rk
			if err := scoreAndAdvanceAt(active, docID, slotScores, slotMatched, &topHeap, topK, reserve); err != nil {
				return nil, err
			}
			active = compactActive(active)
			continue
		}

		worst := topHeap[0]
		var runningSum float64
		p := -1
		for i, ic := range active {
			runningSum += ic.c.maxScore()
			conservativeUB := runningSum
			if i > 0 && !math.IsInf(runningSum, 1) {
				ulp := math.Nextafter(runningSum, math.Inf(1)) - runningSum
				conservativeUB = runningSum + float64(4*i)*ulp
			}
			if conservativeUB >= worst.Score {
				p = i
				break
			}
		}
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

		if err := scoreAndAdvanceAt(active, pivotDoc, slotScores, slotMatched, &topHeap, topK, reserve); err != nil {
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
	reserve func(int) error,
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

	if reserve != nil && len(*topHeap) < topK {
		if err := reserve(1); err != nil {
			return err
		}
	}
	pushTopHit(topHeap, topK, docID, total)
	return nil
}

func pushTopHit(topHeap *minHitHeap, topK int, docID int64, score float64) {
	hit := SearchHit{RowKey: docID, Score: score}
	if len(*topHeap) < topK {
		*topHeap = append(*topHeap, hit)
		if len(*topHeap) == topK {
			heap.Init(topHeap)
		}
	} else if hitBetter(hit, (*topHeap)[0]) {
		(*topHeap)[0] = hit
		heap.Fix(topHeap, 0)
	}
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
