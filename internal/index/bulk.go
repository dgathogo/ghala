package index

import (
	"bytes"
	"errors"

	"ghala.dev/internal/page"
)

// BulkEntry is one pre-sorted key→RowID pair passed to BuildTreeSorted.
type BulkEntry struct {
	Key   []byte
	RowID page.RowID
}

const (
	// bulkBuildMinEntries is the threshold above which fresh-empty trees build
	// bottom-up via ReplaceFromSorted.
	bulkBuildMinEntries = 16
	// maxBulkInteriorKeyLen caps keys eligible for bottom-up ReplaceFromSorted
	// so every interior parent and upper-level node holds at least 2 separators.
	maxBulkInteriorKeyLen = 4000
)

// BuildTreeSorted constructs a B+Tree bottom-up from entries sorted in
// ascending byte-lexicographical Key order, packing leaves sequentially and
// assembling interior parent/upper levels without per-key tree descents or splits.
func BuildTreeSorted(
	headID uint32,
	alloc func() (uint32, error),
	entries []BulkEntry,
) (*Tree, error) {
	if len(entries) == 0 {
		return NewTree(headID, alloc), nil
	}
	for _, e := range entries {
		if len(e.Key)+page.RowIDSize > page.MaxRowSize {
			return nil, page.ErrRowTooLarge
		}
	}

	head := NewBTreePage(page.PageTypeBTreeLeaf)
	t := &Tree{
		headID:    headID,
		pages:     []indexPage{{id: headID, bp: head}},
		pageIndex: map[uint32]*BTreePage{headID: head},
		alloc:     alloc,
	}
	t.markDirty(headID)

	curIdx := 0
	for _, e := range entries {
		cur := t.pages[curIdx]
		if _, err := cur.bp.AppendLeaf(e.Key, e.RowID); err == nil {
			continue
		} else if !errors.Is(err, page.ErrPageFull) {
			return nil, err
		}

		if alloc == nil {
			return nil, errors.New("no page allocator configured for index splits")
		}
		nid, err := alloc()
		if err != nil {
			return nil, err
		}
		nextLeaf := NewBTreePage(page.PageTypeBTreeLeaf)
		cur.bp.SetNextLeaf(page.ID(nid))
		nextLeaf.SetPrevLeaf(page.ID(cur.id))
		t.pages = append(t.pages, indexPage{id: nid, bp: nextLeaf})
		t.registerPage(nid, nextLeaf)
		t.markDirty(nid)
		curIdx++

		if _, err := nextLeaf.AppendLeaf(e.Key, e.RowID); err != nil {
			return nil, err
		}
	}

	if len(t.pages) == 1 {
		t.stampHeadLeaf()
		return t, nil
	}
	if alloc == nil {
		return nil, errors.New("no page allocator configured for index interior")
	}

	leafMinKeys := make([][]byte, len(t.pages))
	for i := range t.pages {
		k, _, err := t.pages[i].bp.GetLeaf(0)
		if err != nil {
			return nil, err
		}
		leafMinKeys[i] = k
	}

	// Build leaf-parent level: each parent covers leaf[firstLeaf] implicitly and
	// holds entries for leaf[firstLeaf+1 .. firstLeaf+count].
	for leafIdx := 0; leafIdx < len(t.pages); {
		pid, err := alloc()
		if err != nil {
			return nil, err
		}
		bp := NewBTreePage(page.PageTypeBTreeInterior)
		t.registerPage(pid, bp)
		t.markDirty(pid)
		firstLeaf := leafIdx
		leafIdx++
		for leafIdx < len(t.pages) {
			if _, err := bp.InsertInteriorAt(
				bp.Count(),
				leafMinKeys[leafIdx],
				page.ID(t.pages[leafIdx].id),
			); err != nil {
				if !errors.Is(err, page.ErrPageFull) {
					return nil, err
				}
				// Ensure any trailing parent still covers at least 2 leaves (Count >= 1).
				if leafIdx == len(t.pages)-1 && bp.Count() > 1 {
					if derr := bp.DeleteInteriorAt(bp.Count() - 1); derr != nil {
						return nil, derr
					}
					leafIdx--
				}
				break
			}
			leafIdx++
		}
		if bp.Count() == 0 {
			return nil, page.ErrRowTooLarge
		}
		t.parents = append(t.parents, indexPage{id: pid, bp: bp, firstLeaf: firstLeaf})
	}

	if len(t.parents) == 1 {
		t.stampHeadLeaf()
		return t, nil
	}

	childNodes := t.parents
	childMinKeys := make([][]byte, len(childNodes))
	for i, cn := range childNodes {
		childMinKeys[i] = leafMinKeys[cn.firstLeaf]
	}

	for len(childNodes) > 1 {
		var (
			lvl         []indexPage
			nextMinKeys [][]byte
		)
		for ci := 0; ci < len(childNodes); {
			uid, err := alloc()
			if err != nil {
				return nil, err
			}
			bp := NewBTreePage(page.PageTypeBTreeInterior)
			t.registerPage(uid, bp)
			t.markDirty(uid)

			firstChild := ci
			if _, err := bp.InsertInteriorAt(0, nil, page.ID(childNodes[ci].id)); err != nil {
				return nil, err
			}
			ci++
			for ci < len(childNodes) {
				if _, err := bp.InsertInteriorAt(bp.Count(), childMinKeys[ci], page.ID(childNodes[ci].id)); err != nil {
					if !errors.Is(err, page.ErrPageFull) {
						return nil, err
					}
					break
				}
				ci++
			}
			lvl = append(lvl, indexPage{id: uid, bp: bp, firstLeaf: firstChild})
			nextMinKeys = append(nextMinKeys, childMinKeys[firstChild])
		}
		if len(lvl) == 1 {
			root := lvl[0]
			t.root = &root
			break
		}
		if len(lvl) >= len(childNodes) {
			return nil, page.ErrRowTooLarge
		}
		t.upperLevels = append(t.upperLevels, lvl)
		childNodes = lvl
		childMinKeys = nextMinKeys
	}

	t.stampHeadLeaf()
	return t, nil
}

// IsFreshEmpty reports whether t is a single-page empty tree with no interior
// or retired pages, safe to populate bottom-up via ReplaceFromSorted without
// leaking allocated pages.
func (t *Tree) IsFreshEmpty() bool {
	return len(t.pages) == 1 &&
		t.pages[0].bp.Count() == 0 &&
		len(t.parents) == 0 &&
		len(t.upperLevels) == 0 &&
		t.root == nil &&
		len(t.retired) == 0
}

// ReplaceFromSorted populates a fresh-empty tree bottom-up from entries sorted
// in ascending byte-lexicographical Key order, preserving t's headID and
// marking every created page dirty for WAL framing and checkpoints.
func (t *Tree) ReplaceFromSorted(entries []BulkEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if !t.IsFreshEmpty() {
		return errors.New("index tree is not fresh empty")
	}
	prevLSN := t.pages[0].bp.PageLSN()
	var allocated []uint32
	trackedAlloc := func() (uint32, error) {
		if t.alloc == nil {
			return 0, errors.New("no page allocator configured")
		}
		id, err := t.alloc()
		if err != nil {
			return 0, err
		}
		allocated = append(allocated, id)
		return id, nil
	}
	if t.alloc == nil {
		trackedAlloc = nil
	}
	built, err := BuildTreeSorted(t.headID, trackedAlloc, entries)
	if err != nil {
		// Retain any pages obtained from the caller's allocator as retired
		// empty pages so PageIDs() and WAL/freelist accounting never leak them.
		for _, id := range allocated {
			bp := NewBTreePage(page.PageTypeBTreeInterior)
			t.registerPage(id, bp)
			t.markDirty(id)
			t.retired = append(t.retired, indexPage{id: id, bp: bp})
		}
		return err
	}
	built.pages[0].bp.SetPageLSN(prevLSN)
	t.pages = built.pages
	t.parents = built.parents
	t.upperLevels = built.upperLevels
	t.root = built.root
	t.pageIndex = built.pageIndex
	t.invalidateDistinct()
	for _, pid := range built.PageIDs() {
		t.markDirty(pid)
	}
	return nil
}

func allKeysFitBulkInterior(entries []BulkEntry) bool {
	for _, e := range entries {
		if len(e.Key) > maxBulkInteriorKeyLen {
			return false
		}
	}
	return true
}

// InsertSorted inserts entries that are pre-sorted in ascending Key order. For
// fresh-empty trees with at least 16 entries and an allocator, it builds the
// tree bottom-up via ReplaceFromSorted; otherwise it walks leaves with a hint
// to avoid repeated root descents while falling back to findTargetPage on
// splits or boundary transitions.
func (t *Tree) InsertSorted(entries []BulkEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if t.IsFreshEmpty() && t.alloc != nil && len(entries) >= bulkBuildMinEntries && allKeysFitBulkInterior(entries) {
		return t.ReplaceFromSorted(entries)
	}

	t.invalidateDistinct()
	leafHint := -1
	for _, e := range entries {
		for {
			idx, usedHint := t.resolveInsertLeafHint(leafHint, e.Key)
			if !usedHint {
				var err error
				idx, err = t.findTargetPage(e.Key)
				if err != nil {
					return err
				}
			}
			if _, err := t.pages[idx].bp.InsertLeaf(e.Key, e.RowID); err != nil {
				if !errors.Is(err, page.ErrPageFull) {
					return err
				}
				if serr := t.splitPage(idx); serr != nil {
					return serr
				}
				leafHint = -1
				continue
			}
			t.markDirty(t.pages[idx].id)
			leafHint = idx
			break
		}
	}
	return nil
}

// resolveInsertLeafHint returns (idx, true) when hint or its immediate right
// neighbor hint+1 strictly brackets key within its existing first/last keys
// (avoiding both unbounded linear scans and post-delete separator violations).
func (t *Tree) resolveInsertLeafHint(hint int, key []byte) (int, bool) {
	if hint < 0 || hint >= len(t.pages) {
		return 0, false
	}
	if t.leafStrictlyBrackets(hint, key) {
		return hint, true
	}
	if hint+1 < len(t.pages) && t.leafStrictlyBrackets(hint+1, key) {
		return hint + 1, true
	}
	return 0, false
}

func (t *Tree) leafStrictlyBrackets(idx int, key []byte) bool {
	cur := t.pages[idx].bp
	cnt := cur.Count()
	if cnt == 0 {
		return false
	}
	if idx > 0 {
		firstKey, _, err := cur.GetLeaf(0)
		if err != nil || bytes.Compare(key, firstKey) < 0 {
			return false
		}
	}
	if idx < len(t.pages)-1 {
		lastKey, _, err := cur.GetLeaf(cnt - 1)
		if err != nil || bytes.Compare(key, lastKey) > 0 {
			return false
		}
	}
	return true
}

// locateDeleteStart finds the leftmost leaf index that may hold key, reusing
// hint when key lies strictly after hint's first key and at or before its last.
func (t *Tree) locateDeleteStart(key []byte, hint int) (start int, descended bool, err error) {
	if hint >= 0 && hint < len(t.pages) && t.pages[hint].bp.Count() > 0 {
		cur := t.pages[hint].bp
		firstKey, _, ferr := cur.GetLeaf(0)
		if ferr == nil && bytes.Compare(key, firstKey) > 0 {
			lastKey, _, lerr := cur.GetLeaf(cur.Count() - 1)
			if lerr == nil && bytes.Compare(key, lastKey) <= 0 {
				return hint, len(t.parents) > 0, nil
			}
		}
	}
	if len(t.parents) > 0 {
		idx, derr := t.descendLeaf(key)
		if derr != nil {
			return 0, false, derr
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
		lastKey, _, lerr := prev.GetLeaf(prev.Count() - 1)
		if lerr != nil {
			return 0, false, lerr
		}
		if !bytes.Equal(lastKey, key) {
			break
		}
		start--
	}
	return start, descended, nil
}

// DeleteSorted removes entries matching keys (pre-sorted ascending), reusing the
// last touched leaf hint across consecutive keys inside the same leaf.
func (t *Tree) DeleteSorted(keys [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	t.invalidateDistinct()
	hint := -1
	for _, key := range keys {
		start, descended, err := t.locateDeleteStart(key, hint)
		if err != nil {
			return err
		}
		for i := start; i < len(t.pages); i++ {
			p := t.pages[i].bp
			if p.Count() == 0 {
				continue
			}
			if err := p.DeleteLeaf(key); err != nil {
				return err
			}
			t.markDirty(t.pages[i].id)
			hint = i
			if p.Count() == 0 {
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
	}
	return nil
}

// DeleteEntrySorted removes single (key, rowID) entries (pre-sorted ascending
// by key), reusing the last touched leaf hint within each leaf.
func (t *Tree) DeleteEntrySorted(entries []BulkEntry) error {
	if len(entries) == 0 {
		return nil
	}
	t.invalidateDistinct()
	hint := -1
	for _, e := range entries {
		start, descended, err := t.locateDeleteStart(e.Key, hint)
		if err != nil {
			return err
		}
		for i := start; i < len(t.pages); i++ {
			p := t.pages[i].bp
			if p.Count() == 0 {
				continue
			}
			deleted, err := p.DeleteLeafEntry(e.Key, e.RowID)
			if err != nil {
				return err
			}
			if deleted {
				t.markDirty(t.pages[i].id)
				hint = i
				break
			}
			lastKey, _, err := p.GetLeaf(p.Count() - 1)
			if err != nil {
				return err
			}
			if bytes.Compare(lastKey, e.Key) > 0 {
				break
			}
			if descended && bytes.Compare(lastKey, e.Key) < 0 {
				break
			}
		}
	}
	return nil
}
