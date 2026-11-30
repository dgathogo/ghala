package index

import (
	"bytes"
	"sort"

	"github.com/dgathogo/zenithdb/internal/page"
)

// LookupAll returns the RowIDs of every entry whose key equals the target,
// including duplicates that span page boundaries.
func (t *Tree) LookupAll(key []byte) ([]page.RowID, error) {
	return t.lookupRange(key, key, true, true)
}

// KeyEntry pairs a leaf entry's key bytes with its RowID. The key aliases the
// tree's page buffer and is valid only until the tree is next modified.
type KeyEntry struct {
	Key   []byte
	RowID page.RowID
}

// LookupRange returns the RowIDs of every entry whose key lies between lo and
// hi, bounds inclusive per inclLo/inclHi, in key order. The start leaf is
// resolved through the interior (or a linear scan on single-leaf trees),
// stepping back over predecessor leaves whose last key can still contribute
// — runs and ranges may begin in earlier leaves than the descent target.
// Empty pages are holes left by deletes that emptied them mid-run; the walk
// steps over holes rather than treating them as the end of matching keys.
// The forward walk stops when a page's last key passes hi, or — when the
// start was descended — at the first page whose last key proves no later page
// can match. A nil bound is open on that side: (lo, +inf) and (-inf, hi]
// scans resolve through the tree like bounded ranges.
// exact marks the single-key degenerate range where the descent target is
// provably the last leaf that can match, allowing an early forward-stop.
func (t *Tree) lookupRange(lo, hi []byte, inclLo, inclHi bool) ([]page.RowID, error) {
	return t.lookupRangeInto(nil, lo, hi, inclLo, inclHi)
}

// lookupStartPage locates the first leaf page that can contain keys matching
// (lo, inclLo), stepping back over predecessor leaves when duplicates or split
// boundaries allow earlier pages to contribute.
func (t *Tree) lookupStartPage(lo []byte, inclLo bool) (start int, descended bool, err error) {
	if lo != nil && len(t.parents) > 0 {
		idx, err := t.descendLeaf(lo)
		if err != nil {
			return 0, false, err
		}
		start = idx
		descended = true
	}

	// Step back while the previous leaf can still contribute entries in
	// range. With descending, a page whose last key >= lo may hold matching
	// entries even when its last key is not the probe key itself; without a
	// descent (single-leaf-tree linear case) only exact equality justifies
	// stepping back, matching the legacy LookupAll behavior. An open lower
	// bound starts at the chain head.
	for start > 0 && lo != nil {
		prev := t.pages[start-1].bp
		if prev.Count() == 0 {
			start--
			continue
		}
		lastKey, _, err := prev.GetLeaf(prev.Count() - 1)
		if err != nil {
			return 0, false, err
		}
		contributes := bytes.Compare(lastKey, lo) >= 0 && (inclLo || bytes.Compare(lastKey, lo) > 0)
		if descended {
			if !contributes {
				break
			}
		} else if !bytes.Equal(lastKey, lo) {
			break
		}
		start--
	}
	return start, descended, nil
}

// lookupRangeInto is lookupRange appending to dst, so a caller that probes the
// same index repeatedly reuses one slice instead of allocating per probe.
func (t *Tree) lookupRangeInto(dst []page.RowID, lo, hi []byte, inclLo, inclHi bool) ([]page.RowID, error) {
	return t.rangeScanRowIDsInto(dst, lo, hi, inclLo, inclHi, -1, 0, 0, false)
}

func (t *Tree) rangeScanRowIDsInto(
	dst []page.RowID,
	lo, hi []byte,
	inclLo, inclHi bool,
	limit, prefixCols, totalCols int,
	withTies bool,
) ([]page.RowID, error) {
	exact := inclLo && inclHi && lo != nil && hi != nil && bytes.Equal(lo, hi)
	start, descended, err := t.lookupStartPage(lo, inclLo)
	if err != nil {
		return nil, err
	}

	out := dst[:0]
	if limit == 0 {
		return out, nil
	}
	if hi == nil && start < len(t.pages) && limit < 0 {
		need := (len(t.pages) - start) * int(t.pages[start].bp.Count())
		if cap(out) < need {
			out = make([]page.RowID, 0, need)
		}
	}
	var (
		hasBound bool
		boundBuf []byte
	)
	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue // a hole: matching keys may resume on later pages
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return nil, err
		}

		// Binary search for the first entry >= lo (respecting inclLo). An open
		// lower bound starts the scan at the page's first entry.
		lo0, hi0 := 0, int(p.Count())
		if lo != nil {
			for lo0 < hi0 {
				mid := int(uint(lo0+hi0) >> 1)
				k, _, err := p.GetLeaf(uint16(mid))
				if err != nil {
					return nil, err
				}
				cmp := bytes.Compare(k, lo)
				if cmp < 0 || (!inclLo && cmp == 0) {
					lo0 = mid + 1
				} else {
					hi0 = mid
				}
			}
		}
		for j := lo0; j < int(p.Count()); j++ {
			k, rid, err := p.GetLeaf(uint16(j))
			if err != nil {
				return nil, err
			}
			if hi != nil {
				cmp := bytes.Compare(k, hi)
				if cmp > 0 || (!inclHi && cmp == 0) {
					return out, nil
				}
			}
			if limit > 0 {
				if withTies {
					prefix := orderedKeyPrefix(k, prefixCols, totalCols)
					if hasBound {
						if !bytes.Equal(prefix, boundBuf) {
							return out, nil
						}
						out = append(out, rid)
						continue
					}
					out = append(out, rid)
					if len(out) >= limit {
						boundBuf = append(boundBuf[:0], prefix...)
						hasBound = true
					}
					continue
				}
				out = append(out, rid)
				if len(out) >= limit {
					return out, nil
				}
				continue
			}
			out = append(out, rid)
		}
		if hi != nil && (bytes.Compare(lastKey, hi) > 0 || (bytes.Equal(lastKey, hi) && !inclHi)) {
			break // nothing at or beyond hi can match
		}
		// Only in the single-key case does the descent target bound the match
		// from above; a wider range continues into later pages freely.
		if descended && exact && bytes.Compare(lastKey, hi) < 0 {
			break
		}
	}
	return out, nil
}

// LookupRange returns the RowIDs of every entry whose key lies between lo and
// hi, bounds inclusive per the flags, in key order. A nil bound is open on
// that side.
func (t *Tree) LookupRange(lo, hi []byte, inclLo, inclHi bool) ([]page.RowID, error) {
	return t.lookupRangeInto(nil, lo, hi, inclLo, inclHi)
}

// LookupRangeInto is LookupRange appending to dst, so a caller that probes the
// same index repeatedly reuses one slice instead of allocating per probe. The
// returned slice may alias dst; the caller must not retain it past the next call.
func (t *Tree) LookupRangeInto(dst []page.RowID, lo, hi []byte, inclLo, inclHi bool) ([]page.RowID, error) {
	return t.lookupRangeInto(dst, lo, hi, inclLo, inclHi)
}

// LookupRangeWithTiesInto collects up to limit RowIDs (plus any boundary ties on
// prefixCols components when withTies is true) whose keys lie in [lo, hi].
func (t *Tree) LookupRangeWithTiesInto(
	dst []page.RowID,
	lo, hi []byte,
	inclLo, inclHi bool,
	limit, prefixCols, totalCols int,
	withTies bool,
) ([]page.RowID, error) {
	return t.rangeScanRowIDsInto(dst, lo, hi, inclLo, inclHi, limit, prefixCols, totalCols, withTies)
}

// LookupRangeEntriesInto is LookupRangeInto returning each entry's key alongside
// its RowID, so a caller that needs the key — a key-covered probe reading a
// trailing index column — does not re-descend. The keys alias the tree's page
// buffers and are valid only until the tree is next modified. It walks the tree
// exactly as LookupRangeInto does; the two are kept separate so the RowID-only
// hot path pays no per-entry indirection.
func (t *Tree) LookupRangeEntriesInto(
	dst []KeyEntry,
	lo, hi []byte,
	inclLo, inclHi bool,
) ([]KeyEntry, error) {
	exact := inclLo && inclHi && lo != nil && hi != nil && bytes.Equal(lo, hi)
	start, descended, err := t.lookupStartPage(lo, inclLo)
	if err != nil {
		return nil, err
	}

	out := dst[:0]
	if hi == nil && start < len(t.pages) {
		need := (len(t.pages) - start) * int(t.pages[start].bp.Count())
		if cap(out) < need {
			out = make([]KeyEntry, 0, need)
		}
	}
	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue // a hole: matching keys may resume on later pages
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return nil, err
		}

		lo0, hi0 := 0, int(p.Count())
		if lo != nil {
			for lo0 < hi0 {
				mid := int(uint(lo0+hi0) >> 1)
				k, _, err := p.GetLeaf(uint16(mid))
				if err != nil {
					return nil, err
				}
				cmp := bytes.Compare(k, lo)
				if cmp < 0 || (!inclLo && cmp == 0) {
					lo0 = mid + 1
				} else {
					hi0 = mid
				}
			}
		}
		for j := lo0; j < int(p.Count()); j++ {
			k, rid, err := p.GetLeaf(uint16(j))
			if err != nil {
				return nil, err
			}
			if hi != nil {
				cmp := bytes.Compare(k, hi)
				if cmp > 0 || (!inclHi && cmp == 0) {
					break
				}
			}
			out = append(out, KeyEntry{Key: k, RowID: rid})
		}
		if hi != nil && (bytes.Compare(lastKey, hi) > 0 || (bytes.Equal(lastKey, hi) && !inclHi)) {
			break
		}
		if descended && exact && bytes.Compare(lastKey, hi) < 0 {
			break
		}
	}
	return out, nil
}

// CountRange returns the number of entries whose key lies between lo and hi,
// bounds inclusive per the flags, in O(log N + boundary search) time without
// materializing RowIDs. A nil bound is open on that side.
func (t *Tree) CountRange(lo, hi []byte, inclLo, inclHi bool) (int, error) {
	if len(t.pages) == 0 {
		return 0, nil
	}
	if lo != nil && hi != nil {
		cmp := bytes.Compare(lo, hi)
		if cmp > 0 || (cmp == 0 && (!inclLo || !inclHi)) {
			return 0, nil
		}
	}
	exact := inclLo && inclHi && lo != nil && hi != nil && bytes.Equal(lo, hi)
	start, descended, err := t.lookupStartPage(lo, inclLo)
	if err != nil {
		return 0, err
	}

	total := 0
	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		cnt := int(p.Count())
		if cnt == 0 {
			continue
		}
		firstKey, _, err := p.GetLeaf(0)
		if err != nil {
			return 0, err
		}
		if hi != nil {
			cmp := bytes.Compare(firstKey, hi)
			if cmp > 0 || (!inclHi && cmp == 0) {
				break
			}
		}
		lastKey, _, err := p.GetLeaf(uint16(cnt - 1))
		if err != nil {
			return 0, err
		}
		loInside := lo == nil
		if !loInside {
			cmp := bytes.Compare(firstKey, lo)
			loInside = cmp > 0 || (inclLo && cmp == 0)
		}
		hiInside := hi == nil
		if !hiInside {
			cmp := bytes.Compare(lastKey, hi)
			hiInside = cmp < 0 || (inclHi && cmp == 0)
		}
		if loInside && hiInside {
			total += cnt
			if descended && exact && bytes.Compare(lastKey, hi) < 0 {
				break
			}
			continue
		}

		lo0 := 0
		if !loInside {
			hiSearch := cnt
			for lo0 < hiSearch {
				mid := int(uint(lo0+hiSearch) >> 1)
				k, _, kerr := p.GetLeaf(uint16(mid))
				if kerr != nil {
					return 0, kerr
				}
				cmp := bytes.Compare(k, lo)
				if cmp < 0 || (!inclLo && cmp == 0) {
					lo0 = mid + 1
				} else {
					hiSearch = mid
				}
			}
		}
		hi0 := cnt
		if !hiInside {
			l, r := lo0, cnt
			for l < r {
				mid := int(uint(l+r) >> 1)
				k, _, kerr := p.GetLeaf(uint16(mid))
				if kerr != nil {
					return 0, kerr
				}
				cmp := bytes.Compare(k, hi)
				if cmp < 0 || (inclHi && cmp == 0) {
					l = mid + 1
				} else {
					r = mid
				}
			}
			hi0 = l
		}
		if hi0 > lo0 {
			total += hi0 - lo0
		}
		if !hiInside || (descended && exact && bytes.Compare(lastKey, hi) < 0) {
			break
		}
	}
	return total, nil
}

// CountByKey walks every leaf entry in ascending key order and invokes visit
// once per distinct key with its occurrence count. The key slice aliases an
// internal buffer; callers retaining it must copy or decode it.
func (t *Tree) CountByKey(visit func(key []byte, count int64) error) error {
	var (
		curKey   []byte
		hasCur   bool
		runCount int64
	)
	for i := range t.pages {
		p := t.pages[i].bp
		cnt := int(p.Count())
		for j := range cnt {
			k, _, err := p.GetLeaf(uint16(j))
			if err != nil {
				return err
			}
			if !hasCur {
				curKey = append(curKey[:0], k...)
				hasCur = true
				runCount = 1
				continue
			}
			if bytes.Equal(k, curKey) {
				runCount++
				continue
			}
			if err := visit(curKey, runCount); err != nil {
				return err
			}
			curKey = append(curKey[:0], k...)
			runCount = 1
		}
	}
	if hasCur {
		return visit(curKey, runCount)
	}
	return nil
}

// OrderedCursor streams RowIDs sequentially across leaf pages in ascending
// (desc=false) or descending (desc=true) key order without pre-allocating a
// slice of matching RowIDs.
type OrderedCursor struct {
	tree    *Tree
	desc    bool
	pageIdx int
	slotIdx int
	curCnt  int
}

// NewOrderedCursor creates an OrderedCursor starting at the first entry in
// ascending or descending key order.
func (t *Tree) NewOrderedCursor(desc bool) OrderedCursor {
	if t == nil || len(t.pages) == 0 {
		return OrderedCursor{pageIdx: -1}
	}
	if desc {
		return OrderedCursor{
			tree:    t,
			desc:    true,
			pageIdx: len(t.pages) - 1,
			slotIdx: -1,
		}
	}
	return OrderedCursor{
		tree:    t,
		desc:    false,
		pageIdx: 0,
		slotIdx: 0,
	}
}

// Next returns the next RowID in index order, or (0, false, nil)
// once the cursor is exhausted.
func (c *OrderedCursor) Next() (page.RowID, bool, error) {
	if c.tree == nil {
		return 0, false, nil
	}
	for c.pageIdx >= 0 && c.pageIdx < len(c.tree.pages) {
		p := c.tree.pages[c.pageIdx].bp
		if c.desc {
			if c.slotIdx < 0 {
				c.curCnt = int(p.Count())
				c.slotIdx = c.curCnt - 1
			}
			if c.slotIdx >= 0 {
				_, rid, err := p.GetLeaf(uint16(c.slotIdx))
				c.slotIdx--
				if c.slotIdx < 0 {
					c.pageIdx--
				}
				if err != nil {
					return 0, false, err
				}
				return rid, true, nil
			}
			c.pageIdx--
			c.slotIdx = -1
			continue
		}
		if c.slotIdx == 0 {
			c.curCnt = int(p.Count())
		}
		if c.slotIdx < c.curCnt {
			_, rid, err := p.GetLeaf(uint16(c.slotIdx))
			c.slotIdx++
			if err != nil {
				return 0, false, err
			}
			return rid, true, nil
		}
		c.pageIdx++
		c.slotIdx = 0
	}
	return 0, false, nil
}

// LookupDistinctKeys invokes visit once for each distinct key in ascending
// (desc=false) or descending (desc=true) order without decoding row payloads.
// Full pages whose boundary key still equals the last visited key are skipped
// in O(1), and partially matching pages binary-search to the next distinct key.
func (t *Tree) LookupDistinctKeys(desc bool, visit func(key []byte) error) error {
	var (
		curKey []byte
		hasCur bool
	)
	nPages := len(t.pages)
	for step := range nPages {
		pageIdx := step
		if desc {
			pageIdx = nPages - 1 - step
		}
		p := t.pages[pageIdx].bp
		cnt := int(p.Count())
		if cnt == 0 {
			continue
		}

		lowK, _, err := p.GetLeaf(0)
		if err != nil {
			return err
		}
		highK, _, err := p.GetLeaf(uint16(cnt - 1))
		if err != nil {
			return err
		}

		if !desc {
			if hasCur && bytes.Equal(highK, curKey) {
				continue
			}
			slotIdx := 0
			if hasCur && bytes.Equal(lowK, curKey) {
				slotIdx = sort.Search(cnt, func(j int) bool {
					k, _, _ := p.GetLeaf(uint16(j))
					return !bytes.Equal(k, curKey)
				})
			}
			for ; slotIdx < cnt; slotIdx++ {
				k, _, kerr := p.GetLeaf(uint16(slotIdx))
				if kerr != nil {
					return kerr
				}
				if hasCur && bytes.Equal(k, curKey) {
					continue
				}
				curKey = append(curKey[:0], k...)
				hasCur = true
				if verr := visit(curKey); verr != nil {
					return verr
				}
				if bytes.Equal(highK, curKey) {
					break
				}
			}
			continue
		}

		if hasCur && bytes.Equal(lowK, curKey) {
			continue
		}
		slotIdx := cnt - 1
		if hasCur && bytes.Equal(highK, curKey) {
			firstGE := sort.Search(cnt, func(j int) bool {
				k, _, _ := p.GetLeaf(uint16(j))
				return bytes.Compare(k, curKey) >= 0
			})
			slotIdx = firstGE - 1
		}
		for ; slotIdx >= 0; slotIdx-- {
			k, _, kerr := p.GetLeaf(uint16(slotIdx))
			if kerr != nil {
				return kerr
			}
			if hasCur && bytes.Equal(k, curKey) {
				continue
			}
			curKey = append(curKey[:0], k...)
			hasCur = true
			if verr := visit(curKey); verr != nil {
				return verr
			}
			if bytes.Equal(lowK, curKey) {
				break
			}
		}
	}
	return nil
}

// walkLeavesOrdered traverses every leaf entry in ascending (desc=false) or
// descending (desc=true) key order until visit returns false or all leaves are
// exhausted.
func (t *Tree) walkLeavesOrdered(desc bool, visit func(key []byte, rid page.RowID) bool) error {
	nPages := len(t.pages)
	for step := range nPages {
		pageIdx := step
		if desc {
			pageIdx = nPages - 1 - step
		}
		p := t.pages[pageIdx].bp
		cnt := int(p.Count())
		for slotStep := range cnt {
			slotIdx := slotStep
			if desc {
				slotIdx = cnt - 1 - slotStep
			}
			k, rid, err := p.GetLeaf(uint16(slotIdx))
			if err != nil {
				return err
			}
			if !visit(k, rid) {
				return nil
			}
		}
	}
	return nil
}

// LookupOrderedInto collects up to limit RowIDs in ascending or descending key
// order, appending to dst[:0]. A negative limit returns all entries; limit == 0
// returns dst[:0] immediately.
func (t *Tree) LookupOrderedInto(dst []page.RowID, desc bool, limit int) ([]page.RowID, error) {
	out := dst[:0]
	if limit == 0 {
		return out, nil
	}
	if err := t.walkLeavesOrdered(desc, func(_ []byte, rid page.RowID) bool {
		out = append(out, rid)
		return limit < 0 || len(out) < limit
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// LookupOrderedEntriesInto collects up to limit KeyEntries in ascending or
// descending key order, appending to dst[:0]. Keys alias the tree's page
// buffers until the tree is next modified.
func (t *Tree) LookupOrderedEntriesInto(dst []KeyEntry, desc bool, limit int) ([]KeyEntry, error) {
	out := dst[:0]
	if limit == 0 {
		return out, nil
	}
	if err := t.walkLeavesOrdered(desc, func(key []byte, rid page.RowID) bool {
		out = append(out, KeyEntry{Key: key, RowID: rid})
		return limit < 0 || len(out) < limit
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// LookupOrderedWithTiesInto collects at least limit RowIDs in key order and,
// once limit is reached, continues collecting trailing entries sharing the same
// prefixCols-component key prefix so a downstream multi-key sort can break ties
// without missing tied boundary rows.
func (t *Tree) LookupOrderedWithTiesInto(
	dst []page.RowID,
	desc bool,
	limit int,
	prefixCols, totalCols int,
) ([]page.RowID, error) {
	out := dst[:0]
	if limit == 0 {
		return out, nil
	}
	var (
		hasBound bool
		boundBuf []byte
	)
	if err := t.walkLeavesOrdered(desc, func(key []byte, rid page.RowID) bool {
		prefix := orderedKeyPrefix(key, prefixCols, totalCols)
		if hasBound {
			if !bytes.Equal(prefix, boundBuf) {
				return false
			}
			out = append(out, rid)
			return true
		}
		out = append(out, rid)
		if limit > 0 && len(out) >= limit {
			boundBuf = append(boundBuf[:0], prefix...)
			hasBound = true
		}
		return true
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// orderedKeyPrefix returns the leading prefixCols-component slice of key; when
// the index has a single column or all columns are matched, the full key is
// already exact.
func orderedKeyPrefix(key []byte, prefixCols, totalCols int) []byte {
	if prefixCols <= 0 || totalCols <= 1 || prefixCols >= totalCols {
		return key
	}
	pos := 0
	for range prefixCols {
		if pos >= len(key) {
			return key
		}
		if key[pos] == 0x00 {
			pos++
			continue
		}
		pos++ // skip 0x01 non-null presence byte
		for pos < len(key) {
			if key[pos] != 0x00 {
				pos++
				continue
			}
			if pos+1 < len(key) && key[pos+1] == 0xFF {
				pos += 2
				continue
			}
			if pos+1 < len(key) && key[pos+1] == 0x00 {
				pos += 2
				break
			}
			pos++
		}
	}
	return key[:pos]
}

// Delete removes one entry per page matching the key. Absent keys are a
// no-op. Rows sharing a duplicate key each hold their own entry; surgical
// deletion of a specific duplicate is not supported — the delete path
// rebuilds trees instead.
func (t *Tree) Delete(key []byte) error {
	t.invalidateDistinct()
	start := 0
	descended := false
	if len(t.parents) > 0 {
		idx, err := t.descendLeaf(key)
		if err != nil {
			return err
		}
		start = idx
		descended = true
	}
	for start > 0 {
		prev := t.pages[start-1].bp
		if prev.Count() == 0 {
			start--
			continue
		}
		lastKey, _, err := prev.GetLeaf(prev.Count() - 1)
		if err != nil {
			return err
		}
		if !bytes.Equal(lastKey, key) {
			break
		}
		start--
	}

	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		if p.Count() == 0 {
			if descended {
				// The descent proves later pages hold larger keys, but the
				// matching run may continue past this hole: step over it.
				continue
			}
			continue
		}
		if err := p.DeleteLeaf(key); err != nil {
			return err
		}
		t.markDirty(t.pages[i].id)
		if p.Count() == 0 {
			// This page just emptied: the run may continue on later pages.
			continue
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return err
		}
		if bytes.Compare(lastKey, key) > 0 {
			break
		}
		if descended && bytes.Compare(lastKey, key) < 0 {
			break
		}
	}
	return nil
}

// DeleteEntry removes the single leaf entry matching (key, rowID), leaving
// other rows that share the same key untouched. Absent entries are a no-op.
func (t *Tree) DeleteEntry(key []byte, rowID page.RowID) error {
	t.invalidateDistinct()
	start := 0
	descended := false
	if len(t.parents) > 0 {
		idx, err := t.descendLeaf(key)
		if err != nil {
			return err
		}
		start = idx
		descended = true
	}
	for start > 0 {
		prev := t.pages[start-1].bp
		if prev.Count() == 0 {
			start--
			continue
		}
		lastKey, _, err := prev.GetLeaf(prev.Count() - 1)
		if err != nil {
			return err
		}
		if !bytes.Equal(lastKey, key) {
			break
		}
		start--
	}

	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue
		}
		deleted, err := p.DeleteLeafEntry(key, rowID)
		if err != nil {
			return err
		}
		if deleted {
			t.markDirty(t.pages[i].id)
			return nil
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return err
		}
		if bytes.Compare(lastKey, key) > 0 {
			break
		}
		if descended && bytes.Compare(lastKey, key) < 0 {
			break
		}
	}
	return nil
}

// FirstAtOrAfter returns the smallest key in the tree that is >= probe, with
// found=false when no such key exists. The planner uses this to position
// range scans without materializing the whole range.
func (t *Tree) FirstAtOrAfter(probe []byte) ([]byte, bool, error) {
	start := 0
	if len(t.parents) > 0 {
		idx, err := t.descendLeaf(probe)
		if err != nil {
			return nil, false, err
		}
		start = idx
	}
	// Candidates may sit in earlier leaves: step back over pages whose last
	// key is >= probe, then holes, mirroring the range walk.
	for start > 0 {
		prev := t.pages[start-1].bp
		if prev.Count() == 0 {
			start--
			continue
		}
		lastKey, _, err := prev.GetLeaf(prev.Count() - 1)
		if err != nil {
			return nil, false, err
		}
		if bytes.Compare(lastKey, probe) < 0 {
			break
		}
		start--
	}
	for i := start; i < len(t.pages); i++ {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue // hole: keep walking
		}
		// Binary search for the first entry >= probe.
		lo, hi := 0, int(p.Count())
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			k, _, err := p.GetLeaf(uint16(mid))
			if err != nil {
				return nil, false, err
			}
			if bytes.Compare(k, probe) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < int(p.Count()) {
			k, _, err := p.GetLeaf(uint16(lo))
			if err != nil {
				return nil, false, err
			}
			return k, true, nil
		}
	}
	return nil, false, nil
}

// LastAtOrBefore returns the largest key in the tree that is <= probe, with
// found=false when no such key exists. Mirrors FirstAtOrAfter descending
// instead of ascending.
func (t *Tree) LastAtOrBefore(probe []byte) ([]byte, bool, error) {
	if len(t.pages) == 0 {
		return nil, false, nil
	}
	idx := len(t.pages) - 1
	if len(t.parents) > 0 {
		var err error
		idx, err = t.descendLeaf(probe)
		if err != nil {
			return nil, false, err
		}
		// Step forward if subsequent leaves also contain keys <= probe (e.g.
		// duplicate separators spanning leaves).
		for idx+1 < len(t.pages) {
			next := t.pages[idx+1].bp
			if next.Count() == 0 {
				idx++
				continue
			}
			firstKey, _, err := next.GetLeaf(0)
			if err != nil {
				return nil, false, err
			}
			if bytes.Compare(firstKey, probe) > 0 {
				break
			}
			idx++
		}
	}
	for i := idx; i >= 0; i-- {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue
		}
		lo, hi := 0, int(p.Count())
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			kk, _, err := p.GetLeaf(uint16(mid))
			if err != nil {
				return nil, false, err
			}
			if bytes.Compare(kk, probe) <= 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			kk, _, err := p.GetLeaf(uint16(lo - 1))
			if err != nil {
				return nil, false, err
			}
			return append([]byte(nil), kk...), true, nil
		}
	}
	return nil, false, nil
}
