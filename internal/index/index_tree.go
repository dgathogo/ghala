// Package index owns the physical secondary-index layer: the multi-page
// B+Tree structure that backs every index, and the typed order-preserving key
// encoding that feeds it.
package index

import (
	"bytes"
	"errors"
	"fmt"
	"sort"

	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrCorruptedIndex indicates an index tree whose pages disagree with each
// other — an interior separator or child reference that does not match the
// leaf chain, or an interior page of the wrong shape. Load refuses the tree
// rather than descending on bad bookkeeping.
var ErrCorruptedIndex = errors.New("zenithdb: corrupted index structure")

// Tree is a multi-page index: a chain of sorted leaf pages linked by the
// page format's NextLeaf pointers, indexed by interior pages once it grows
// beyond one leaf. The head page ID is the durable identity recorded in
// sys_indexes; splits allocate fresh pages through the tree's allocator, so
// an index grows without a row-count ceiling.
//
// The interior layer maps key ranges to leaves so lookups, inserts, and
// deletes descend instead of scanning every leaf. Each leaf-parent entry's
// separator is a lower bound for its child leaf's keys; the child is found
// positionally (entry j of a parent covers leaf firstLeaf+j+1), so the
// in-memory child IDs serve as durable identity and corruption checks rather
// than lookup keys. When a leaf-parent fills it splits and a single root page
// grows above the parent level; a full root is a loud cap rather than a
// third level.
//
// The interior is persisted through the head leaf's reserved header field,
// which names the entry-point page at flush time; loading reconstructs and
// verifies the hierarchy against the leaf chain. The allocator is carried by
// the tree from creation (DDL build) or load, so later DML-driven splits draw
// from the same watermark without the caller needing to supply one.
type Tree struct {
	headID  uint32
	pages   []indexPage // leaf chain order; pages[0] is the head
	parents []indexPage // leaf-parent interior pages, ordered by firstLeaf
	root    *indexPage  // root interior above the parent level; nil until a parent splits
	retired []indexPage // cleared interior pages kept for grafting by later splits
	alloc   func() (uint32, error)
	// dirty holds the IDs of pages whose image changed since the last
	// ClearDirty. The commit path frames them so a crash replays the tree
	// changes alongside the heap; without it the base-file tree goes stale.
	dirty map[uint32]struct{}
}

type indexPage struct {
	id        uint32
	bp        *BTreePage
	firstLeaf int // leaf-parent pages: slice index of the first leaf in range
}

// NewTree creates an empty index tree rooted at headID. alloc supplies
// page IDs for splits; nil makes any split fail loudly.
func NewTree(headID uint32, alloc func() (uint32, error)) *Tree {
	return &Tree{
		headID: headID,
		pages:  []indexPage{{id: headID, bp: NewBTreePage(page.PageTypeBTreeLeaf)}},
		alloc:  alloc,
	}
}

// LoadTree reconstructs a tree by walking the page chain from headID and
// rebuilding the interior hierarchy named by the head leaf's reserved field.
// A corrupt or cyclic chain, or an interior that disagrees with the leaves,
// fails loudly rather than hanging or misdescent.
func LoadTree(
	headID uint32,
	read func(pageID uint32, buf []byte) error,
	alloc func() (uint32, error),
) (*Tree, error) {
	t := &Tree{headID: headID, alloc: alloc}
	pid := headID
	seen := make(map[uint32]bool)
	for {
		if seen[pid] {
			return nil, fmt.Errorf("index page chain cycle at page %d", pid)
		}
		seen[pid] = true

		buf := make([]byte, page.PageSize)
		if err := read(pid, buf); err != nil {
			return nil, fmt.Errorf("read index page %d: %w", pid, err)
		}
		sp, err := page.WrapSlottedPage(buf)
		if err != nil {
			return nil, fmt.Errorf("wrap index page %d: %w", pid, err)
		}
		bp, err := WrapBTreePage(sp)
		if err != nil {
			return nil, fmt.Errorf("wrap btree page %d: %w", pid, err)
		}
		t.pages = append(t.pages, indexPage{id: pid, bp: bp})

		next := bp.NextLeaf()
		if next == 0 {
			break
		}
		pid = uint32(next)
	}

	if t.pages[0].bp.Reserved() != 0 {
		if err := t.loadInterior(read); err != nil {
			return nil, errors.Join(ErrCorruptedIndex, err)
		}
	}
	return t, nil
}

// HeadID returns the durable head page ID recorded in the catalog.
func (t *Tree) HeadID() uint32 {
	return t.headID
}

// Allocator exposes the tree's page allocator for rebuilding a tree in place
// with the same identity and watermark source.
func (t *Tree) Allocator() func() (uint32, error) {
	return t.alloc
}

// SetAllocator injects the page allocator. Load paths create trees before the
// owning Database exists; the allocator is wired before the database is
// returned to callers, so no split can observe a nil allocator.
func (t *Tree) SetAllocator(alloc func() (uint32, error)) {
	t.alloc = alloc
}

// markDirty records that a page's on-disk image changed. It is idempotent.
func (t *Tree) markDirty(id uint32) {
	if t.dirty == nil {
		t.dirty = make(map[uint32]struct{})
	}
	t.dirty[id] = struct{}{}
}

// DirtyPageIDs returns the IDs of pages modified since the last ClearDirty, in
// ascending order.
func (t *Tree) DirtyPageIDs() []uint32 {
	out := make([]uint32, 0, len(t.dirty))
	for id := range t.dirty {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ClearDirty forgets the dirty set after the pages have been framed.
func (t *Tree) ClearDirty() {
	t.dirty = nil
}

// SetPageLSN stamps the replay-barrier LSN into the tree page with the given
// ID. The commit path calls it after framing the page.
func (t *Tree) SetPageLSN(id, lsn uint32) {
	if bp := t.Page(id); bp != nil {
		bp.SetPageLSN(lsn)
	}
}

// PageIDs returns every page ID in the tree — leaves, leaf-parents, root,
// and retired interiors — so drop paths defer reclamation of the whole
// structure to the orphan sweep.
func (t *Tree) PageIDs() []uint32 {
	out := make([]uint32, 0, len(t.pages)+len(t.parents)+len(t.retired)+1)
	for _, ip := range t.pages {
		out = append(out, ip.id)
	}
	for _, ip := range t.parents {
		out = append(out, ip.id)
	}
	if t.root != nil {
		out = append(out, t.root.id)
	}
	for _, ip := range t.retired {
		out = append(out, ip.id)
	}
	return out
}

// Page returns the B+Tree page with the given ID, for inspection.
func (t *Tree) Page(id uint32) *BTreePage {
	for _, ip := range t.pages {
		if ip.id == id {
			return ip.bp
		}
	}
	for i := range t.parents {
		if t.parents[i].id == id {
			return t.parents[i].bp
		}
	}
	if t.root != nil && t.root.id == id {
		return t.root.bp
	}
	for _, ip := range t.retired {
		if ip.id == id {
			return ip.bp
		}
	}
	return nil
}

// Count returns the total number of entries across all leaf pages.
func (t *Tree) Count() int {
	total := 0
	for _, ip := range t.pages {
		total += int(ip.bp.Count())
	}
	return total
}

// Insert adds a key→RowID entry, splitting the target leaf when it is full.
func (t *Tree) Insert(key []byte, rowID page.RowID) error {
	for {
		idx, err := t.findTargetPage(key)
		if err != nil {
			return err
		}
		if _, err := t.pages[idx].bp.InsertLeaf(key, rowID); err != nil {
			if !errors.Is(err, page.ErrPageFull) {
				return err
			}
			if serr := t.splitPage(idx); serr != nil {
				return serr
			}
			// Re-find the target: the key now belongs to the left or right half.
			continue
		}
		t.markDirty(t.pages[idx].id)
		return nil
	}
}

// findTargetPage returns the index of the leaf that owns the key range
// containing key: through the interior when one exists, otherwise by scanning
// the chain for the first page whose last key is >= key (or the first empty
// page).
func (t *Tree) findTargetPage(key []byte) (int, error) {
	if len(t.parents) > 0 {
		return t.descendLeaf(key)
	}
	return t.findTargetPageLinear(key)
}

// findTargetPageLinear scans the leaf chain for the insert target. Used while
// the tree has no interior pages.
func (t *Tree) findTargetPageLinear(key []byte) (int, error) {
	for i := range t.pages {
		p := t.pages[i].bp
		if p.Count() == 0 {
			return i, nil
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return 0, err
		}
		if bytes.Compare(key, lastKey) <= 0 {
			return i, nil
		}
	}
	return len(t.pages) - 1, nil
}

// lastSepAtOrBefore returns the index of the last interior entry whose
// separator is <= key. found is false when every separator exceeds key, meaning
// the implicit first child owns the key.
func lastSepAtOrBefore(bp *BTreePage, key []byte) (int, bool, error) {
	lo, hi := 0, int(bp.Count())
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, _, err := bp.GetInterior(uint16(mid))
		if err != nil {
			return 0, false, err
		}
		if bytes.Compare(k, key) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0, false, nil
	}
	return lo - 1, true, nil
}

// descendLeaf returns the slice index of the leaf whose key range contains
// key, walking root → leaf-parent → leaf position.
func (t *Tree) descendLeaf(key []byte) (int, error) {
	if len(t.parents) == 0 {
		return 0, nil
	}
	parent := &t.parents[0]
	if t.root != nil {
		idx, found, err := lastSepAtOrBefore(t.root.bp, key)
		if err != nil {
			return 0, err
		}
		if found {
			parent = &t.parents[idx] // root entry j binds parents[j]
		}
	}
	idx, found, err := lastSepAtOrBefore(parent.bp, key)
	if err != nil {
		return 0, err
	}
	if !found {
		return parent.firstLeaf, nil
	}
	return parent.firstLeaf + idx + 1, nil
}

// coveringParent returns the index into parents of the parent whose leaf
// range contains leafIdx, or -1 when none does.
func (t *Tree) coveringParent(leafIdx int) int {
	for i := range t.parents {
		p := &t.parents[i]
		if leafIdx >= p.firstLeaf && leafIdx <= p.firstLeaf+int(p.bp.Count()) {
			return i
		}
	}
	return -1
}

// splitPage splits the leaf at idx, linking the upper half into the chain —
// reusing the next page when it is empty (a hole left by Clear or deletes) —
// and recording the new leaf's separator in the leaf-parent level.
func (t *Tree) splitPage(idx int) error {
	left := t.pages[idx].bp

	// Reuse an empty successor page: no allocation, no chain mutation, and
	// the covering parent's entry for it (if any) keeps its position.
	reuse := idx+1 < len(t.pages) && t.pages[idx+1].bp.Count() == 0
	var right *BTreePage
	var newID uint32
	if reuse {
		right = t.pages[idx+1].bp
		newID = t.pages[idx+1].id
	} else {
		if t.alloc == nil {
			return errors.New("index tree has no page allocator for split")
		}
		id, err := t.alloc()
		if err != nil {
			return fmt.Errorf("allocate index page: %w", err)
		}
		newID = id
		right = NewBTreePage(page.PageTypeBTreeLeaf)
	}

	sep, err := left.Split(right)
	if err != nil {
		return err
	}
	// Split wires right's NextLeaf to left's old next; the caller links
	// left to right.
	right.SetNextLeaf(left.NextLeaf())
	left.SetNextLeaf(page.ID(newID))
	// Both halves changed. The head leaf is marked too: a split may install or
	// move the interior entry point its reserved field names, so its image must
	// be framed for a reload to find the hierarchy.
	t.markDirty(t.pages[idx].id)
	t.markDirty(newID)
	t.markDirty(t.pages[0].id)

	if !reuse {
		t.pages = append(t.pages, indexPage{})
		copy(t.pages[idx+2:], t.pages[idx+1:])
		t.pages[idx+1] = indexPage{id: newID, bp: right}

		// Parents covering leaves to the right of the split shift by one; the
		// covering parent's range starts at or before idx and is unchanged.
		for pi := range t.parents {
			if t.parents[pi].firstLeaf > idx {
				t.parents[pi].firstLeaf++
			}
		}
	}
	return t.addLeafSeparator(sep, newID, idx, reuse)
}

// addLeafSeparator records the leaf created at slice index leafIdx+1 (first
// key sep) in the leaf-parent level, splitting the covering parent when full.
// The entry lands at the position aligned with the new leaf, never at a
// key-derived position: duplicate separators make key positioning ambiguous.
// replace is true when the split reused an empty successor page: the entry at
// the aligned position already exists (same page identity, stale separator)
// and is replaced rather than duplicated.
func (t *Tree) addLeafSeparator(sep []byte, leafID uint32, leafIdx int, replace bool) error {
	pi := t.coveringParent(leafIdx)
	if pi < 0 {
		if len(t.parents) > 0 {
			// Descent only targets leaves inside the tiled coverage, so a gap
			// means corrupted bookkeeping rather than a reachable state.
			return errors.New("index parent coverage gap")
		}
		if leafIdx != 0 {
			return errors.New("index first split away from the head leaf")
		}
		// First split of the tree: create the leaf-parent level.
		ip, err := t.graftRetired("parent")
		if err != nil {
			return err
		}
		if _, err := ip.bp.InsertInteriorAt(0, sep, page.ID(leafID)); err != nil {
			return err
		}
		ip.firstLeaf = 0
		t.parents = append(t.parents, ip)
		t.markDirty(ip.id)
		return nil
	}

	for {
		parent := &t.parents[pi]
		pos := leafIdx - parent.firstLeaf
		slot := uint16(pos)
		if replace && int(slot) < int(parent.bp.Count()) {
			// A reused page's stale separator occupies the aligned position;
			// replace it. On the allocate path the entry at this position
			// belongs to the leaf that shifted right and must be kept.
			if err := parent.bp.DeleteInteriorAt(slot); err != nil {
				return err
			}
		}
		_, err := parent.bp.InsertInteriorAt(slot, sep, page.ID(leafID))
		if err == nil {
			t.markDirty(parent.id)
			return nil
		}
		if !errors.Is(err, page.ErrPageFull) {
			return err
		}
		if serr := t.splitParent(pi); serr != nil {
			return serr
		}
		// The covering parent may now be the freshly created right half.
		pi = t.coveringParent(leafIdx)
		if pi < 0 {
			return errors.New("index parent coverage lost after split")
		}
	}
}

// graftRetired returns an empty interior page for a split, reusing a retired
// one when available and allocating otherwise.
func (t *Tree) graftRetired(what string) (indexPage, error) {
	if n := len(t.retired); n > 0 {
		ip := t.retired[n-1]
		t.retired = t.retired[:n-1]
		return ip, nil
	}
	if t.alloc == nil {
		return indexPage{}, fmt.Errorf("index tree has no page allocator for %s", what)
	}
	id, err := t.alloc()
	if err != nil {
		return indexPage{}, fmt.Errorf("allocate index %s page: %w", what, err)
	}
	return indexPage{id: id, bp: NewBTreePage(page.PageTypeBTreeInterior)}, nil
}

// splitParent splits the leaf-parent at pi into two halves, growing the root
// level when this is the first parent split.
func (t *Tree) splitParent(pi int) error {
	right, err := t.graftRetired("parent")
	if err != nil {
		return err
	}

	left := t.parents[pi]
	promoted, err := left.bp.Split(right.bp)
	if err != nil {
		return err
	}
	t.markDirty(left.id)
	t.markDirty(right.id)
	// Left kept entries [0, mid); right's first leaf follows left's last
	// covered leaf.
	right.firstLeaf = left.firstLeaf + int(left.bp.Count()) + 1

	// Parents stay ordered by firstLeaf: the right half follows the left.
	t.parents = append(t.parents, indexPage{})
	copy(t.parents[pi+2:], t.parents[pi+1:])
	t.parents[pi+1] = right

	if t.root == nil {
		rootIP, err := t.graftRetired("root")
		if err != nil {
			return err
		}
		root := rootIP.bp
		// Entry 0 binds the implicit first child — the leftmost parent — with
		// the empty key, which compares <= every encoded key.
		if _, err := root.InsertInteriorAt(0, nil, page.ID(left.id)); err != nil {
			return err
		}
		if _, err := root.InsertInteriorAt(1, promoted, page.ID(right.id)); err != nil {
			return err
		}
		rootIP.firstLeaf = 0
		t.root = &rootIP
		t.markDirty(rootIP.id)
		return nil
	}
	// Root entry j binds parents[j]; the new parent sits at parents[pi+1].
	if _, err := t.root.bp.InsertInteriorAt(uint16(pi+1), promoted, page.ID(right.id)); err != nil {
		return fmt.Errorf("index root page full: %w", err)
	}
	t.markDirty(t.root.id)
	return nil
}

// LookupAll returns the RowIDs of every entry whose key equals the target,
// including duplicates that span page boundaries.
func (t *Tree) LookupAll(key []byte) ([]page.RowID, error) {
	return t.lookupRange(key, key, true, true)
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
	exact := inclLo && inclHi && lo != nil && hi != nil && bytes.Equal(lo, hi)
	start := 0
	descended := false
	if lo != nil && len(t.parents) > 0 {
		idx, err := t.descendLeaf(lo)
		if err != nil {
			return nil, err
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
			return nil, err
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

	var out []page.RowID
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
					break
				}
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
	return t.lookupRange(lo, hi, inclLo, inclHi)
}

// Delete removes one entry per page matching the key. Absent keys are a
// no-op. Rows sharing a duplicate key each hold their own entry; surgical
// deletion of a specific duplicate is not supported — the delete path
// rebuilds trees instead.
func (t *Tree) Delete(key []byte) error {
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
	// Walk the whole chain from the start: the largest key <= probe may sit in
	// any leaf up to the descent target. Single pass, constant memory.
	var best []byte
	for i := range t.pages {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue
		}
		k, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return nil, false, err
		}
		if bytes.Compare(k, probe) <= 0 {
			best = append(best[:0], k...)
			continue
		}
		// Page's last key exceeds the probe; its first <= probe entries may
		// still qualify.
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
			best = append(best[:0], kk...)
		}
		// This page's keys exceed the probe beyond position lo-1; every later
		// page's keys are larger, so stop.
		break
	}
	if best == nil {
		return nil, false, nil
	}
	return best, true, nil
}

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
	if len(t.parents) > 0 && len(t.pages) > 0 {
		entry := t.parents[0].id
		if t.root != nil {
			entry = t.root.id
		}
		t.pages[0].bp.SetReserved(entry)
	}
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
	if covered != lastNonEmpty+1 {
		return fmt.Errorf("index parents cover %d leaves, want %d", covered, lastNonEmpty+1)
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
