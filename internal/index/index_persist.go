package index

import (
	"bytes"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Clear removes every entry from every page — leaves and interior levels
// alike — keeping the page IDs. The interior collapses to its leftmost
// parent: stale parent boundaries cannot be re-tiled against the emptied
// chain, so the remaining parents and the root are retired as empty pages
// that later splits graft back instead of allocating. Retired pages are
// flushed and reclaimed with the tree; ones that survive a reload are
// unreferenced below the allocation watermark and are re-derived as orphans
// at the next open. Rebuild paths use Clear to refill the existing structure
// without leaking pages.
func (t *Tree) Clear() error {
	t.invalidateDistinct()
	for i := range t.pages {
		if err := t.pages[i].bp.Clear(); err != nil {
			return err
		}
		t.markDirty(t.pages[i].id)
	}
	if len(t.parents) > 0 {
		for i := 1; i < len(t.parents); i++ {
			if err := t.parents[i].bp.Clear(); err != nil {
				return err
			}
			t.markDirty(t.parents[i].id)
			t.retired = append(t.retired, t.parents[i])
		}
		if t.root != nil {
			if err := t.root.bp.Clear(); err != nil {
				return err
			}
			t.markDirty(t.root.id)
			t.retired = append(t.retired, *t.root)
			t.root = nil
		}
		t.parents[0].firstLeaf = 0
		if err := t.parents[0].bp.Clear(); err != nil {
			return err
		}
		t.markDirty(t.parents[0].id)
		t.parents = t.parents[:1]
	}
	return nil
}

// stampHeadLeaf records the interior entry point in the head leaf's reserved
// field so a reload can find the hierarchy; single-leaf trees keep it zero. It
// is idempotent and deterministic, so it is safe to call before every encode.
func (t *Tree) stampHeadLeaf() {
	if len(t.pages) == 0 {
		return
	}
	if len(t.parents) > 0 && (t.root != nil || t.parents[0].bp.Count() > 0) {
		entry := t.parents[0].id
		if t.root != nil {
			entry = t.root.id
		}
		t.pages[0].bp.SetReserved(entry)
		return
	}
	t.pages[0].bp.SetReserved(0)
}

// PageImage encodes the tree page with the given ID into dst (len >= PageSize),
// stamping the head leaf's interior entry point exactly as Flush does. It
// returns false if id is not a page of this tree. It backs the checkpoint dirty
// source so index pages reach the base file without a clean close.
func (t *Tree) PageImage(id uint32, dst []byte) bool {
	t.stampHeadLeaf()
	bp := t.Page(id)
	if bp == nil {
		return false
	}
	return bp.Encode(dst) == nil
}

// Flush encodes and writes every page in the tree through the write callback.
// The head leaf's reserved field is stamped with the interior entry point so
// a reload can find the hierarchy; single-leaf trees keep it zero.
func (t *Tree) Flush(write func(pageID uint32, buf []byte) error) error {
	t.stampHeadLeaf()
	for _, ip := range t.pages {
		buf := make([]byte, page.PageSize)
		if err := ip.bp.Encode(buf); err != nil {
			return err
		}
		if err := write(ip.id, buf); err != nil {
			return err
		}
	}
	for _, ip := range t.parents {
		buf := make([]byte, page.PageSize)
		if err := ip.bp.Encode(buf); err != nil {
			return err
		}
		if err := write(ip.id, buf); err != nil {
			return err
		}
	}
	if t.root != nil {
		buf := make([]byte, page.PageSize)
		if err := t.root.bp.Encode(buf); err != nil {
			return err
		}
		if err := write(t.root.id, buf); err != nil {
			return err
		}
	}
	for _, ip := range t.retired {
		buf := make([]byte, page.PageSize)
		if err := ip.bp.Encode(buf); err != nil {
			return err
		}
		if err := write(ip.id, buf); err != nil {
			return err
		}
	}
	return nil
}

// loadInterior reconstructs the parent and root levels from the entry-point
// page named by the head leaf's reserved field, verifying every separator and
// child reference against the loaded leaf chain. Any disagreement is
// corruption and fails the load.
func (t *Tree) loadInterior(read func(pageID uint32, buf []byte) error) error {
	entryID := t.pages[0].bp.Reserved()
	bp, err := readInteriorPage(entryID, read)
	if err != nil {
		return err
	}

	leafIDs := make(map[uint32]struct{}, len(t.pages))
	for i := range t.pages {
		leafIDs[t.pages[i].id] = struct{}{}
	}

	// Classify the entry point: children that are all leaf IDs mean it is the
	// single leaf-parent; otherwise it is the root and its children are the
	// leaf-parents.
	allLeaves := true
	for i := range bp.Count() {
		_, child, err := bp.GetInterior(i)
		if err != nil {
			return fmt.Errorf("index interior page %d entry %d: %w", entryID, i, err)
		}
		if _, ok := leafIDs[uint32(child)]; !ok {
			allLeaves = false
			break
		}
	}

	if allLeaves {
		ip := indexPage{id: entryID, bp: bp}
		if err := t.verifyParent(&ip); err != nil {
			return err
		}
		t.parents = []indexPage{ip}
	} else {
		if err := verifyRootEntryZero(bp, entryID); err != nil {
			return err
		}
		t.parents = make([]indexPage, 0, bp.Count())
		for i := range bp.Count() {
			_, child, err := bp.GetInterior(i)
			if err != nil {
				return fmt.Errorf("index root page %d entry %d: %w", entryID, i, err)
			}
			pid := uint32(child)
			if _, ok := leafIDs[pid]; ok {
				return fmt.Errorf("index root page %d references leaf %d as a child", entryID, pid)
			}
			pbp, err := readInteriorPage(pid, read)
			if err != nil {
				return err
			}
			ip := indexPage{id: pid, bp: pbp}
			if err := t.verifyParent(&ip); err != nil {
				return err
			}
			t.parents = append(t.parents, ip)
		}
		root := &indexPage{id: entryID, bp: bp}
		t.root = root
	}

	// The parents must tile the leaf chain up to and including the last
	// non-empty leaf: no gaps, no overlaps. Empty leaves beyond it are
	// unclaimed until a split reuses them.
	lastNonEmpty := -1
	for i := range t.pages {
		if t.pages[i].bp.Count() > 0 {
			lastNonEmpty = i
		}
	}
	covered := 0
	for i := range t.parents {
		if t.parents[i].firstLeaf != covered {
			return fmt.Errorf(
				"index parent %d covers leaves from %d, want %d",
				i,
				t.parents[i].firstLeaf,
				covered,
			)
		}
		covered = t.parents[i].firstLeaf + int(t.parents[i].bp.Count()) + 1
	}
	if covered < lastNonEmpty+1 || covered > len(t.pages) {
		return fmt.Errorf(
			"index parents cover %d leaves, want in [%d, %d]",
			covered, lastNonEmpty+1, len(t.pages),
		)
	}
	return nil
}

// readInteriorPage reads and validates one interior page through the load
// callback.
func readInteriorPage(
	pageID uint32,
	read func(pageID uint32, buf []byte) error,
) (*BTreePage, error) {
	buf := make([]byte, page.PageSize)
	if err := read(pageID, buf); err != nil {
		return nil, fmt.Errorf("read index interior page %d: %w", pageID, err)
	}
	sp, err := page.WrapSlottedPage(buf)
	if err != nil {
		return nil, fmt.Errorf("wrap index interior page %d: %w", pageID, err)
	}
	bp, err := WrapBTreePage(sp)
	if err != nil {
		return nil, fmt.Errorf("wrap index interior page %d: %w", pageID, err)
	}
	if bp.IsLeaf() {
		return nil, fmt.Errorf("index interior page %d is a leaf page", pageID)
	}
	return bp, nil
}

// verifyRootEntryZero checks that the root's entry 0 binds the leftmost parent
// with the empty-key separator the flush path wrote.
func verifyRootEntryZero(root *BTreePage, entryID uint32) error {
	if root.Count() == 0 {
		return fmt.Errorf("index root page %d is empty", entryID)
	}
	sep, _, err := root.GetInterior(0)
	if err != nil {
		return fmt.Errorf("index root page %d entry 0: %w", entryID, err)
	}
	if len(sep) != 0 {
		return fmt.Errorf("index root page %d entry 0 separator is not the empty key", entryID)
	}
	return nil
}

// verifyParent checks a loaded parent page against the leaf chain: entry j
// must reference the leaf at firstLeaf+j+1, and its separator must be a lower
// bound for that leaf's keys. firstLeaf is derived from entry 0's child.
func (t *Tree) verifyParent(ip *indexPage) error {
	if ip.bp.Count() == 0 {
		return fmt.Errorf("index parent page %d is empty", ip.id)
	}
	_, firstChild, err := ip.bp.GetInterior(0)
	if err != nil {
		return fmt.Errorf("index parent page %d entry 0: %w", ip.id, err)
	}
	firstLeaf := -1
	for i := range t.pages {
		if t.pages[i].id == uint32(firstChild) {
			firstLeaf = i
			break
		}
	}
	if firstLeaf <= 0 {
		return fmt.Errorf(
			"index parent page %d entry 0 references leaf %d with no preceding leaf",
			ip.id,
			firstChild,
		)
	}
	ip.firstLeaf = firstLeaf - 1

	for j := range ip.bp.Count() {
		sep, child, err := ip.bp.GetInterior(j)
		if err != nil {
			return fmt.Errorf("index parent page %d entry %d: %w", ip.id, j, err)
		}
		leafIdx := ip.firstLeaf + int(j) + 1
		if leafIdx >= len(t.pages) {
			return fmt.Errorf("index parent page %d entry %d points past the leaf chain", ip.id, j)
		}
		if t.pages[leafIdx].id != uint32(child) {
			return fmt.Errorf("index parent page %d entry %d references leaf %d, want leaf %d",
				ip.id, j, child, t.pages[leafIdx].id)
		}
		leaf := t.pages[leafIdx].bp
		if leaf.Count() == 0 {
			continue // an emptied leaf keeps its stale-but-plausible separator
		}
		firstKey, _, err := leaf.GetLeaf(0)
		if err != nil {
			return fmt.Errorf("leaf %d first key: %w", leafIdx, err)
		}
		if bytes.Compare(sep, firstKey) > 0 {
			return fmt.Errorf(
				"index parent page %d entry %d separator exceeds leaf %d first key",
				ip.id,
				j,
				leafIdx,
			)
		}
	}
	return nil
}
