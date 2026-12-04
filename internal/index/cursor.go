package index

import (
	"bytes"

	"ghala.dev/internal/page"
)

// PrefixCursor streams leaf entries across a half-open byte range [lo, hi) in
// ascending key order and supports forward exponential/galloping Seek without
// allocating per-range RowID slices. A nil hi leaves the upper bound open.
//
// PrefixCursor is a value type suitable for stack allocation; callers initialize
// it via Tree.InitPrefixCursor (which copies short hi bounds inline so cursors
// can be moved by value without dangling interior pointers or heap escapes).
// The slice returned by Key aliases the tree's underlying page buffer and is
// valid only until the tree is modified.
type PrefixCursor struct {
	tree    *Tree
	hiBuf   [16]byte
	hiLen   int8 // -1 means open upper bound (nil hi)
	hiHeap  []byte
	pageIdx int
	slotIdx int
	curKey  []byte
	curRID  page.RowID
	valid   bool
}

func (c *PrefixCursor) setHi(hi []byte) {
	if hi == nil {
		c.hiLen = -1
		c.hiHeap = nil
		return
	}
	if len(hi) <= len(c.hiBuf) {
		copy(c.hiBuf[:], hi)
		c.hiLen = int8(len(hi))
		c.hiHeap = nil
		return
	}
	c.hiLen = int8(len(c.hiBuf)) + 1
	c.hiHeap = bytes.Clone(hi)
}

func (c *PrefixCursor) hiBytes() []byte {
	if c.hiLen < 0 {
		return nil
	}
	if int(c.hiLen) <= len(c.hiBuf) {
		return c.hiBuf[:c.hiLen]
	}
	return c.hiHeap
}

// InitPrefixCursor resets c to the first entry in [lo, hi) within t (nil lo or
// nil hi leaves that side open). If no entry lies in range, c.Valid() is false.
func (t *Tree) InitPrefixCursor(c *PrefixCursor, lo, hi []byte) error {
	*c = PrefixCursor{
		tree:  t,
		hiLen: -1,
	}
	c.setHi(hi)
	if t == nil || len(t.pages) == 0 {
		return nil
	}
	if lo != nil && hi != nil && bytes.Compare(lo, hi) >= 0 {
		return nil
	}

	start := 0
	if lo != nil {
		s, _, err := t.lookupStartPage(lo, true)
		if err != nil {
			c.invalidate()
			return err
		}
		start = s
	}
	return c.positionFromPage(start, lo)
}

// Valid reports whether the cursor is positioned on an in-range entry.
func (c *PrefixCursor) Valid() bool {
	return c.valid
}

// Key returns the current entry's key bytes. Only valid when Valid() is true.
func (c *PrefixCursor) Key() []byte {
	return c.curKey
}

// RowID returns the current entry's RowID. Only valid when Valid() is true.
func (c *PrefixCursor) RowID() page.RowID {
	return c.curRID
}

// Next advances the cursor to the next entry in [lo, hi). Calling Next when
// !Valid() is a no-op.
func (c *PrefixCursor) Next() error {
	if !c.valid {
		return nil
	}
	p := c.tree.pages[c.pageIdx].bp
	nextSlot := c.slotIdx + 1
	if nextSlot < int(p.Count()) {
		return c.loadSlot(c.pageIdx, nextSlot)
	}
	return c.advanceToNextNonEmpty(c.pageIdx + 1)
}

// Seek advances the cursor forward to the first entry whose key is >= target
// (while still < hi). If !Valid(), target == nil, or Key() >= target, Seek is a
// no-op.
func (c *PrefixCursor) Seek(target []byte) error {
	if !c.valid || target == nil || bytes.Compare(c.curKey, target) >= 0 {
		return nil
	}
	if hi := c.hiBytes(); hi != nil && bytes.Compare(target, hi) >= 0 {
		c.invalidate()
		return nil
	}

	// Intra-leaf fast path: gallop from slotIdx+1 if this leaf can reach target.
	p := c.tree.pages[c.pageIdx].bp
	cnt := int(p.Count())
	if c.slotIdx+1 < cnt {
		lastKey, _, err := p.GetLeaf(uint16(cnt - 1))
		if err != nil {
			c.invalidate()
			return err
		}
		if bytes.Compare(lastKey, target) >= 0 {
			slot, err := gallopLeafSlot(p, c.slotIdx+1, cnt, target)
			if err != nil {
				c.invalidate()
				return err
			}
			if slot < cnt {
				return c.loadSlot(c.pageIdx, slot)
			}
		}
	}

	// Adjacent-leaf fast path: skip empty holes and check the immediate neighbor
	// leaf before descending through the interior tree.
	nextIdx := c.pageIdx + 1
	for nextIdx < len(c.tree.pages) && c.tree.pages[nextIdx].bp.Count() == 0 {
		nextIdx++
	}
	if nextIdx >= len(c.tree.pages) {
		c.invalidate()
		return nil
	}
	np := c.tree.pages[nextIdx].bp
	nLastKey, _, err := np.GetLeaf(np.Count() - 1)
	if err != nil {
		c.invalidate()
		return err
	}
	if bytes.Compare(nLastKey, target) >= 0 {
		slot, err := searchLeafSlot(np, 0, int(np.Count()), target)
		if err != nil {
			c.invalidate()
			return err
		}
		return c.loadSlot(nextIdx, slot)
	}

	// Multi-leaf skip: descend through interior pages when available, clamped to
	// stay strictly ahead of already-checked nextIdx.
	start := nextIdx + 1
	if start >= len(c.tree.pages) {
		c.invalidate()
		return nil
	}
	if len(c.tree.parents) > 0 {
		d, _, err := c.tree.lookupStartPage(target, true)
		if err != nil {
			c.invalidate()
			return err
		}
		if d > start {
			start = d
		}
	}
	return c.positionFromPage(start, target)
}

func (c *PrefixCursor) positionFromPage(start int, target []byte) error {
	for i := start; i < len(c.tree.pages); i++ {
		p := c.tree.pages[i].bp
		cnt := int(p.Count())
		if cnt == 0 {
			continue
		}
		if target != nil {
			lastKey, _, err := p.GetLeaf(uint16(cnt - 1))
			if err != nil {
				c.invalidate()
				return err
			}
			if bytes.Compare(lastKey, target) < 0 {
				continue
			}
		}
		slot := 0
		if target != nil {
			var err error
			slot, err = searchLeafSlot(p, 0, cnt, target)
			if err != nil {
				c.invalidate()
				return err
			}
			if slot >= cnt {
				continue
			}
		}
		return c.loadSlot(i, slot)
	}
	c.invalidate()
	return nil
}

func (c *PrefixCursor) advanceToNextNonEmpty(start int) error {
	for i := start; i < len(c.tree.pages); i++ {
		if c.tree.pages[i].bp.Count() > 0 {
			return c.loadSlot(i, 0)
		}
	}
	c.invalidate()
	return nil
}

func (c *PrefixCursor) loadSlot(pageIdx, slotIdx int) error {
	k, rid, err := c.tree.pages[pageIdx].bp.GetLeaf(uint16(slotIdx))
	if err != nil {
		c.invalidate()
		return err
	}
	if hi := c.hiBytes(); hi != nil && bytes.Compare(k, hi) >= 0 {
		c.invalidate()
		return nil
	}
	c.pageIdx = pageIdx
	c.slotIdx = slotIdx
	c.curKey = k
	c.curRID = rid
	c.valid = true
	return nil
}

func (c *PrefixCursor) invalidate() {
	c.valid = false
	c.curKey = nil
	c.curRID = 0
}

// gallopLeafSlot finds the first slot in [lo, cnt) whose key >= target,
// using exponential galloping from lo followed by binary search in the
// bracketed interval. Caller guarantees leaf lastKey >= target and lo < cnt.
func gallopLeafSlot(p *BTreePage, lo, cnt int, target []byte) (int, error) {
	k, _, err := p.GetLeaf(uint16(lo))
	if err != nil {
		return 0, err
	}
	if bytes.Compare(k, target) >= 0 {
		return lo, nil
	}
	prev := lo
	step := 1
	for {
		cur := prev + step
		if cur >= cnt {
			return searchLeafSlot(p, prev+1, cnt, target)
		}
		k, _, err := p.GetLeaf(uint16(cur))
		if err != nil {
			return 0, err
		}
		if bytes.Compare(k, target) >= 0 {
			return searchLeafSlot(p, prev+1, cur+1, target)
		}
		prev = cur
		step <<= 1
	}
}

// searchLeafSlot binary-searches [lo, hi) in p for the smallest slot with key >= target.
func searchLeafSlot(p *BTreePage, lo, hi int, target []byte) (int, error) {
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, _, err := p.GetLeaf(uint16(mid))
		if err != nil {
			return 0, err
		}
		if bytes.Compare(k, target) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, nil
}
