package exec

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/page"
)

// IndexTree is a multi-page index: a chain of sorted leaf pages linked by the
// page format's NextLeaf pointers. The head page ID is the durable identity
// recorded in sys_indexes; splits allocate fresh pages through the tree's
// allocator, so an index grows without a row-count ceiling.
//
// The allocator is carried by the tree from creation (DDL build) or load, so
// later DML-driven splits draw from the same watermark without the caller
// needing to supply one.
type IndexTree struct {
	headID uint32
	pages  []indexPage // chain order; pages[0] is the head
	alloc  func() (uint32, error)
}

type indexPage struct {
	id uint32
	bp *page.BTreePage
}

// NewIndexTree creates an empty index tree rooted at headID. alloc supplies
// page IDs for splits; nil makes any split fail loudly.
func NewIndexTree(headID uint32, alloc func() (uint32, error)) *IndexTree {
	return &IndexTree{
		headID: headID,
		pages:  []indexPage{{id: headID, bp: page.NewBTreePage(page.PageTypeBTreeLeaf)}},
		alloc:  alloc,
	}
}

// LoadIndexTree reconstructs a tree by walking the page chain from headID.
// A corrupt or cyclic chain fails loudly rather than hanging.
func LoadIndexTree(
	headID uint32,
	read func(pageID uint32, buf []byte) error,
	alloc func() (uint32, error),
) (*IndexTree, error) {
	t := &IndexTree{headID: headID, alloc: alloc}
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
		bp, err := page.WrapBTreePage(sp)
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
	return t, nil
}

// HeadID returns the durable head page ID recorded in the catalog.
func (t *IndexTree) HeadID() uint32 {
	return t.headID
}

// allocator exposes the tree's page allocator for rebuilding a tree in place
// with the same identity and watermark source.
func (t *IndexTree) allocator() func() (uint32, error) {
	return t.alloc
}

// SetAllocator injects the page allocator. Load paths create trees before the
// owning Database exists; the allocator is wired before the database is
// returned to callers, so no split can observe a nil allocator.
func (t *IndexTree) SetAllocator(alloc func() (uint32, error)) {
	t.alloc = alloc
}

// PageIDs returns every page ID in the chain, in order. Drop paths use this
// to defer reclamation of the whole chain to the orphan sweep.
func (t *IndexTree) PageIDs() []uint32 {
	out := make([]uint32, 0, len(t.pages))
	for _, ip := range t.pages {
		out = append(out, ip.id)
	}
	return out
}

// Page returns the B+Tree page with the given ID, for inspection.
func (t *IndexTree) Page(id uint32) *page.BTreePage {
	for _, ip := range t.pages {
		if ip.id == id {
			return ip.bp
		}
	}
	return nil
}

// Count returns the total number of entries across all pages.
func (t *IndexTree) Count() int {
	total := 0
	for _, ip := range t.pages {
		total += int(ip.bp.Count())
	}
	return total
}

// Insert adds a key→RowID entry, splitting the target leaf when it is full.
func (t *IndexTree) Insert(key []byte, rowID page.RowID) error {
	for {
		idx := t.findTargetPage(key)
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
		return nil
	}
}

// findTargetPage returns the index of the page that owns the key range
// containing key: the first page whose last key is >= key, or the last page.
func (t *IndexTree) findTargetPage(key []byte) int {
	for i := range t.pages {
		p := t.pages[i].bp
		if p.Count() == 0 {
			return i
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return i
		}
		if bytes.Compare(key, lastKey) <= 0 {
			return i
		}
	}
	return len(t.pages) - 1
}

// splitPage splits the page at idx, allocating a new page for the upper half
// and linking it into the chain.
func (t *IndexTree) splitPage(idx int) error {
	if t.alloc == nil {
		return errors.New("index tree has no page allocator for split")
	}
	newID, err := t.alloc()
	if err != nil {
		return fmt.Errorf("allocate index page: %w", err)
	}

	left := t.pages[idx].bp
	right := page.NewBTreePage(page.PageTypeBTreeLeaf)
	if _, err := left.Split(right); err != nil {
		return err
	}
	// Split wires right's NextLeaf to left's old next; the caller links
	// left to right.
	right.SetNextLeaf(left.NextLeaf())
	left.SetNextLeaf(page.ID(newID))

	t.pages = append(t.pages, indexPage{})
	copy(t.pages[idx+2:], t.pages[idx+1:])
	t.pages[idx+1] = indexPage{id: newID, bp: right}
	return nil
}

// LookupAll returns the RowIDs of every entry whose key equals the target,
// including duplicates that span page boundaries.
func (t *IndexTree) LookupAll(key []byte) ([]page.RowID, error) {
	var out []page.RowID
	for i := range t.pages {
		p := t.pages[i].bp
		if p.Count() == 0 {
			continue
		}
		lastKey, _, err := p.GetLeaf(p.Count() - 1)
		if err != nil {
			return nil, err
		}
		if bytes.Compare(key, lastKey) > 0 {
			continue // the key can only live in later pages
		}

		// Binary search for the first entry >= key.
		lo, hi := 0, int(p.Count())
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			k, _, err := p.GetLeaf(uint16(mid))
			if err != nil {
				return nil, err
			}
			if bytes.Compare(k, key) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for j := lo; j < int(p.Count()); j++ {
			k, rid, err := p.GetLeaf(uint16(j))
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(k, key) {
				break
			}
			out = append(out, rid)
		}
		if bytes.Compare(lastKey, key) > 0 {
			break // no duplicates beyond this page
		}
	}
	return out, nil
}

// Delete removes one entry per page matching the key. Absent keys are a
// no-op. Rows sharing a duplicate key each hold their own entry; surgical
// deletion of a specific duplicate is not supported — the delete path
// rebuilds trees instead.
func (t *IndexTree) Delete(key []byte) error {
	for i := range t.pages {
		if err := t.pages[i].bp.DeleteLeaf(key); err != nil {
			return err
		}
	}
	return nil
}

// Clear removes every entry from every page in the chain, keeping the page
// IDs. Rebuild paths use this to refill the existing chain without leaking
// pages.
func (t *IndexTree) Clear() error {
	for i := range t.pages {
		if err := t.pages[i].bp.Clear(); err != nil {
			return err
		}
	}
	return nil
}

// Flush encodes and writes every page in the chain through the write callback.
func (t *IndexTree) Flush(write func(pageID uint32, buf []byte) error) error {
	for _, ip := range t.pages {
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
