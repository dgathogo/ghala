package index

import (
	"errors"

	"github.com/dgathogo/zenithdb/internal/page"
)

// BulkEntry is one pre-sorted key→RowID pair passed to BuildTreeSorted.
type BulkEntry struct {
	Key   []byte
	RowID page.RowID
}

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
		t.upperLevels = append(t.upperLevels, lvl)
		childNodes = lvl
		childMinKeys = nextMinKeys
	}

	t.stampHeadLeaf()
	return t, nil
}
