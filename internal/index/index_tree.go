// Package index owns the physical secondary-index layer: the multi-page
// B+Tree structure that backs every index, and the typed order-preserving key
// encoding that feeds it.
package index

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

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
	headID      uint32
	pages       []indexPage   // leaf chain order; pages[0] is the head
	parents     []indexPage   // leaf-parent interior pages (level 0), ordered by firstLeaf
	upperLevels [][]indexPage // intermediate interior levels above parents (levels 1..k) for height >= 4
	root        *indexPage    // top root interior page; nil until parents split
	retired     []indexPage   // cleared interior pages kept for grafting by later splits
	pageIndex   map[uint32]*BTreePage
	alloc       func() (uint32, error)
	// dirty holds the IDs of pages whose image changed since the last
	// ClearDirty. The commit path frames them so a crash replays the tree
	// changes alongside the heap; without it the base-file tree goes stale.
	dirty map[uint32]struct{}
	// checkpointDirty holds the IDs of pages whose image changed since the last
	// ClearCheckpointDirty. Index pages live only in memory, so a checkpoint
	// must write every page changed since the previous checkpoint to the base
	// file; the framing set above is cleared on every commit and cannot serve
	// that purpose.
	checkpointDirty    map[uint32]struct{}
	checkpointDirtyGen uint64

	// distinctCached caches (distinctKeys + 1), with 0 meaning invalid. Using a
	// single atomic word allows concurrent readers holding a shared table RLock
	// to warm the cache after a mutation without racing on plain struct fields.
	// Any mutation resets it to 0 under the table's exclusive write lock.
	distinctCached atomic.Int64
}

type indexPage struct {
	id        uint32
	bp        *BTreePage
	firstLeaf int // leaf-parent pages: slice index of the first leaf in range
}

// indexPageReg records a page in the O(1) pageIndex map.
func (t *Tree) registerPage(id uint32, bp *BTreePage) {
	if t.pageIndex == nil {
		t.pageIndex = make(map[uint32]*BTreePage, 8)
	}
	t.pageIndex[id] = bp
}

// NewTree creates an empty index tree rooted at headID. alloc supplies
// page IDs for splits; nil makes any split fail loudly.
func NewTree(headID uint32, alloc func() (uint32, error)) *Tree {
	head := NewBTreePage(page.PageTypeBTreeLeaf)
	t := &Tree{
		headID:    headID,
		pages:     []indexPage{{id: headID, bp: head}},
		pageIndex: map[uint32]*BTreePage{headID: head},
		alloc:     alloc,
	}
	t.markDirty(headID)
	return t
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
		if !bp.IsLeaf() {
			return nil, fmt.Errorf("index leaf chain page %d: %w", pid, ErrWrongNodeType)
		}
		t.pages = append(t.pages, indexPage{id: pid, bp: bp})
		t.registerPage(pid, bp)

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
	if t.checkpointDirty == nil {
		t.checkpointDirty = make(map[uint32]struct{})
	}
	t.checkpointDirty[id] = struct{}{}
	t.checkpointDirtyGen++
}

// DirtyPageIDs returns the IDs of pages modified since the last ClearDirty, in
// ascending order.
func (t *Tree) DirtyPageIDs() []uint32 {
	return sortedIDs(t.dirty)
}

// ClearDirty forgets the dirty set after the pages have been framed.
func (t *Tree) ClearDirty() {
	t.dirty = nil
}

// CheckpointDirtyPageIDs returns the IDs of pages modified since the last
// ClearCheckpointDirty, in ascending order. The checkpoint writes exactly this
// set to the base file.
func (t *Tree) CheckpointDirtyPageIDs() []uint32 {
	return sortedIDs(t.checkpointDirty)
}

// ClearCheckpointDirty forgets the checkpoint dirty set after the pages have
// been written to the base file.
func (t *Tree) ClearCheckpointDirty() {
	t.checkpointDirty = nil
}

// CheckpointDirtyGen returns the monotonic generation incremented whenever a
// page enters the checkpoint-dirty set.
func (t *Tree) CheckpointDirtyGen() uint64 {
	return t.checkpointDirtyGen
}

// ClearCheckpointDirtyIfGen clears the checkpoint dirty set only if no tree
// mutations incremented the generation since gen was observed.
func (t *Tree) ClearCheckpointDirtyIfGen(gen uint64) {
	if t.checkpointDirtyGen == gen {
		t.checkpointDirty = nil
	}
}

// sortedIDs returns the keys of ids in ascending order.
func sortedIDs(ids map[uint32]struct{}) []uint32 {
	out := make([]uint32, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// SetPageLSN stamps the replay-barrier LSN into the tree page with the given
// ID. The commit path calls it after framing the page.
func (t *Tree) SetPageLSN(id uint32, lsn uint64) {
	if bp := t.Page(id); bp != nil {
		bp.SetPageLSN(lsn)
	}
}

// PageIDs returns every page ID in the tree — leaves, leaf-parents, upper
// interior levels, root, and retired interiors — so drop paths defer
// reclamation of the whole structure to the orphan sweep.
func (t *Tree) PageIDs() []uint32 {
	extra := 0
	for _, lvl := range t.upperLevels {
		extra += len(lvl)
	}
	out := make([]uint32, 0, len(t.pages)+len(t.parents)+extra+len(t.retired)+1)
	for _, ip := range t.pages {
		out = append(out, ip.id)
	}
	for _, ip := range t.parents {
		out = append(out, ip.id)
	}
	for _, lvl := range t.upperLevels {
		for _, ip := range lvl {
			out = append(out, ip.id)
		}
	}
	if t.root != nil {
		out = append(out, t.root.id)
	}
	for _, ip := range t.retired {
		out = append(out, ip.id)
	}
	return out
}

// Page returns the B+Tree page with the given ID in O(1), for inspection.
func (t *Tree) Page(id uint32) *BTreePage {
	if bp, ok := t.pageIndex[id]; ok {
		return bp
	}
	for _, ip := range t.pages {
		if ip.id == id {
			t.registerPage(id, ip.bp)
			return ip.bp
		}
	}
	for i := range t.parents {
		if t.parents[i].id == id {
			t.registerPage(id, t.parents[i].bp)
			return t.parents[i].bp
		}
	}
	for _, lvl := range t.upperLevels {
		for i := range lvl {
			if lvl[i].id == id {
				t.registerPage(id, lvl[i].bp)
				return lvl[i].bp
			}
		}
	}
	if t.root != nil && t.root.id == id {
		t.registerPage(id, t.root.bp)
		return t.root.bp
	}
	for _, ip := range t.retired {
		if ip.id == id {
			t.registerPage(id, ip.bp)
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

// DistinctKeys returns the number of distinct keys in the tree and whether the
// count could be produced. Keys are stored sorted, so equal keys are adjacent
// and the count is the number of runs across the leaf chain. It is the equality
// selectivity denominator the planner reads (rowCount / distinctKeys), so it is
// exact — no histogram, no sampling. The count is computed lazily on first use
// and cached until the next mutation; the walk is allocation-free. ok is false
// only if a leaf page fails to yield an entry, which the caller treats as an
// unknown cardinality rather than a wrong (smaller) count.
func (t *Tree) DistinctKeys() (int, bool) {
	if cached := t.distinctCached.Load(); cached > 0 {
		return int(cached - 1), true
	}
	count := 0
	var prev []byte
	havePrev := false
	for i := range t.pages {
		p := t.pages[i].bp
		n := int(p.Count())
		for j := range n {
			k, _, err := p.GetLeaf(uint16(j))
			if err != nil {
				return 0, false
			}
			if !havePrev || !bytes.Equal(k, prev) {
				count++
				prev = k
				havePrev = true
			}
		}
	}
	t.distinctCached.Store(int64(count) + 1)
	return count, true
}

// invalidateDistinct drops the cached distinct-key count after a mutation.
func (t *Tree) invalidateDistinct() {
	t.distinctCached.Store(0)
}

// Insert adds a key→RowID entry, splitting the target leaf when it is full.
func (t *Tree) Insert(key []byte, rowID page.RowID) error {
	t.invalidateDistinct()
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
// key, walking root → upper interior levels → leaf-parent → leaf position.
func (t *Tree) descendLeaf(key []byte) (int, error) {
	if len(t.parents) == 0 {
		return 0, nil
	}
	parentIdx := 0
	if t.root != nil {
		idx, found, err := lastSepAtOrBefore(t.root.bp, key)
		if err != nil {
			return 0, err
		}
		childIdx := 0
		if found {
			childIdx = idx
		}
		for _, level := range slices.Backward(t.upperLevels) {
			node := &level[childIdx]
			nidx, nfound, err := lastSepAtOrBefore(node.bp, key)
			if err != nil {
				return 0, err
			}
			if nfound {
				childIdx = node.firstLeaf + nidx
			} else {
				childIdx = node.firstLeaf
			}
		}
		parentIdx = childIdx
	}
	parent := &t.parents[parentIdx]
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

	// Snapshot left's raw bytes before mutating so an error during interior
	// separator insertion leaves the tree completely intact (atomic split).
	leftSnap := page.GetBuffer()
	defer page.PutBuffer(leftSnap)
	copy(leftSnap[:], left.sp.Data())
	var nextPrevSnap page.ID
	hasNextSibling := !reuse && idx+1 < len(t.pages)
	if hasNextSibling {
		nextPrevSnap = t.pages[idx+1].bp.PrevLeaf()
	}

	sep, err := left.Split(right)
	if err != nil {
		copy(left.sp.Data(), leftSnap[:])
		return err
	}
	// Split wires right's NextLeaf to left's old next; the caller links
	// left to right and maintains PrevLeaf on right and right's successor.
	oldNext := left.NextLeaf()
	right.SetNextLeaf(oldNext)
	right.SetPrevLeaf(page.ID(t.pages[idx].id))
	left.SetNextLeaf(page.ID(newID))
	if hasNextSibling {
		t.pages[idx+1].bp.SetPrevLeaf(page.ID(newID))
	}

	if !reuse {
		t.pages = append(t.pages, indexPage{})
		copy(t.pages[idx+2:], t.pages[idx+1:])
		t.pages[idx+1] = indexPage{id: newID, bp: right}
		t.registerPage(newID, right)

		// Parents covering leaves to the right of the split shift by one; the
		// covering parent's range starts at or before idx and is unchanged.
		for pi := range t.parents {
			if t.parents[pi].firstLeaf > idx {
				t.parents[pi].firstLeaf++
			}
		}
	}
	if err := t.addLeafSeparator(sep, newID, idx, reuse); err != nil {
		// Roll back the leaf split so t.pages and t.parents never desync.
		copy(left.sp.Data(), leftSnap[:])
		if reuse {
			_ = right.Clear()
		} else {
			copy(t.pages[idx+1:], t.pages[idx+2:])
			t.pages = t.pages[:len(t.pages)-1]
			delete(t.pageIndex, newID)
			if hasNextSibling {
				t.pages[idx+1].bp.SetPrevLeaf(nextPrevSnap)
			}
			for pi := range t.parents {
				if t.parents[pi].firstLeaf > idx {
					t.parents[pi].firstLeaf--
				}
			}
		}
		return err
	}
	if hasNextSibling {
		t.markDirty(t.pages[idx+2].id)
	}
	// Both halves changed. The head leaf is marked too: a split may install or
	// move the interior entry point its reserved field names, so its image must
	// be framed for a reload to find the hierarchy.
	t.markDirty(t.pages[idx].id)
	t.markDirty(newID)
	t.markDirty(t.pages[0].id)
	return nil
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
		var (
			replaced bool
			oldKey   []byte
			oldChild page.ID
		)
		if replace && int(slot) < int(parent.bp.Count()) {
			// A reused page's stale separator occupies the aligned position;
			// save it before deleting so that if InsertInteriorAt hits
			// ErrPageFull we restore the parent before splitting (keeping
			// right.firstLeaf and sibling coverage exact).
			k, cid, gerr := parent.bp.GetInterior(slot)
			if gerr != nil {
				return gerr
			}
			oldKey = append([]byte(nil), k...)
			oldChild = cid
			if err := parent.bp.DeleteInteriorAt(slot); err != nil {
				return err
			}
			replaced = true
		}
		_, err := parent.bp.InsertInteriorAt(slot, sep, page.ID(leafID))
		if err == nil {
			t.markDirty(parent.id)
			return nil
		}
		if !errors.Is(err, page.ErrPageFull) {
			return err
		}
		if replaced {
			if _, rerr := parent.bp.InsertInteriorAt(slot, oldKey, oldChild); rerr != nil {
				return rerr
			}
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
	bp := NewBTreePage(page.PageTypeBTreeInterior)
	t.registerPage(id, bp)
	return indexPage{id: id, bp: bp}, nil
}

// splitParent splits the leaf-parent at pi into two halves, propagating splits
// upward through upperLevels and growing a new root when the current root
// fills so the tree has no fixed height cap.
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

	// Shift firstLeaf (child start index) in upperLevels[0] if height >= 4.
	if len(t.upperLevels) > 0 {
		for ui := range t.upperLevels[0] {
			if t.upperLevels[0][ui].firstLeaf > pi {
				t.upperLevels[0][ui].firstLeaf++
			}
		}
		return t.insertIntoUpperLevel(0, pi, promoted, right.id)
	}

	// Height 3: insert into t.root, and if t.root is full, split it into a new
	// upper level and grow a fresh root above it (height 4).
	if _, err := t.root.bp.InsertInteriorAt(uint16(pi+1), promoted, page.ID(right.id)); err == nil {
		t.markDirty(t.root.id)
		return nil
	} else if !errors.Is(err, page.ErrPageFull) {
		return err
	}
	if err := t.splitRoot(); err != nil {
		return err
	}
	return t.insertIntoUpperLevel(0, pi, promoted, right.id)
}

// insertIntoUpperLevel inserts (sep, childID) after childIdx into upperLevels[lvl],
// splitting nodes and propagating upward to t.root as needed.
func (t *Tree) insertIntoUpperLevel(lvl, childIdx int, sep []byte, childID uint32) error {
	for {
		nodes := t.upperLevels[lvl]
		ni := -1
		for i := range nodes {
			start := nodes[i].firstLeaf
			if childIdx >= start && childIdx < start+int(nodes[i].bp.Count()) {
				ni = i
				break
			}
		}
		if ni < 0 {
			return errors.New("index upper level coverage gap")
		}
		node := &t.upperLevels[lvl][ni]
		pos := uint16(childIdx - node.firstLeaf + 1)
		if _, err := node.bp.InsertInteriorAt(pos, sep, page.ID(childID)); err == nil {
			t.markDirty(node.id)
			return nil
		} else if !errors.Is(err, page.ErrPageFull) {
			return err
		}
		if err := t.splitUpperNode(lvl, ni); err != nil {
			return err
		}
	}
}

// splitUpperPage splits an upper-level interior node (where entry 0 carries an
// empty key binding its first child) into left [0..mid-1] and right
// [(nil, midChild), mid+1..count-1], returning mid's key as the promoted separator.
func splitUpperPage(left, right *BTreePage) ([]byte, error) {
	mid := left.Count() / 2
	midKey, midChild, err := left.GetInterior(mid)
	if err != nil {
		return nil, err
	}
	promoted := append([]byte(nil), midKey...)
	if _, err := right.InsertInteriorAt(0, nil, midChild); err != nil {
		return nil, err
	}
	count := left.Count()
	for i := mid + 1; i < count; i++ {
		k, cid, gerr := left.GetInterior(i)
		if gerr != nil {
			return nil, gerr
		}
		if _, ierr := right.InsertInteriorAt(i-mid, k, cid); ierr != nil {
			return nil, ierr
		}
	}
	for i := mid; i < count; i++ {
		left.sp.SetSlotAt(i, page.Slot{Offset: 0, Length: 0})
	}
	left.sp.SetSlotCount(mid)
	if err := left.sp.Compact(); err != nil {
		return nil, err
	}
	return promoted, nil
}

// splitUpperNode splits upperLevels[lvl][ni] into two halves and promotes the
// separator into upperLevels[lvl+1] or t.root (splitting t.root if full).
func (t *Tree) splitUpperNode(lvl, ni int) error {
	right, err := t.graftRetired("interior")
	if err != nil {
		return err
	}
	left := t.upperLevels[lvl][ni]
	promoted, err := splitUpperPage(left.bp, right.bp)
	if err != nil {
		return err
	}
	right.firstLeaf = left.firstLeaf + int(left.bp.Count())
	t.markDirty(left.id)
	t.markDirty(right.id)

	s := t.upperLevels[lvl]
	s = append(s, indexPage{})
	copy(s[ni+2:], s[ni+1:])
	s[ni+1] = right
	t.upperLevels[lvl] = s

	if lvl+1 < len(t.upperLevels) {
		for ui := range t.upperLevels[lvl+1] {
			if t.upperLevels[lvl+1][ui].firstLeaf > ni {
				t.upperLevels[lvl+1][ui].firstLeaf++
			}
		}
		return t.insertIntoUpperLevel(lvl+1, ni, promoted, right.id)
	}

	if _, err := t.root.bp.InsertInteriorAt(uint16(ni+1), promoted, page.ID(right.id)); err == nil {
		t.markDirty(t.root.id)
		return nil
	} else if !errors.Is(err, page.ErrPageFull) {
		return err
	}
	if err := t.splitRoot(); err != nil {
		return err
	}
	return t.insertIntoUpperLevel(lvl+1, ni, promoted, right.id)
}

// splitRoot splits t.root into two halves, pushes them as the newest level of
// t.upperLevels, and installs a fresh root above them.
func (t *Tree) splitRoot() error {
	right, err := t.graftRetired("interior")
	if err != nil {
		return err
	}
	newRoot, err := t.graftRetired("root")
	if err != nil {
		t.retired = append(t.retired, right)
		return err
	}
	left := *t.root
	promoted, err := splitUpperPage(left.bp, right.bp)
	if err != nil {
		return err
	}
	left.firstLeaf = 0
	right.firstLeaf = int(left.bp.Count())
	if _, err := newRoot.bp.InsertInteriorAt(0, nil, page.ID(left.id)); err != nil {
		return err
	}
	if _, err := newRoot.bp.InsertInteriorAt(1, promoted, page.ID(right.id)); err != nil {
		return err
	}
	newRoot.firstLeaf = 0
	t.upperLevels = append(t.upperLevels, []indexPage{left, right})
	t.root = &newRoot
	t.markDirty(left.id)
	t.markDirty(right.id)
	t.markDirty(newRoot.id)
	t.markDirty(t.pages[0].id)
	return nil
}
