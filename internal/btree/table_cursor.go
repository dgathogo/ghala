package btree

import (
	"context"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// OpenCursor opens a bidirectional cursor over t.
func (t Table) OpenCursor(ctx context.Context, r pager.PageReader) (*TableCursor, error) {
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return nil, err
	}
	maxValBytes, err := resolveMaxValueBytes(t.MaxValueBytes)
	if err != nil {
		return nil, err
	}
	return &TableCursor{
		table:       t,
		r:           r,
		payloadLen:  payloadLen,
		maxValBytes: maxValBytes,
	}, nil
}

// TableCursor provides bidirectional iteration over a Table B+Tree snapshot.
type TableCursor struct {
	table       Table
	r           pager.PageReader
	payloadLen  int
	maxValBytes uint32

	hasPin   bool
	leafView pager.PageView
	leafHdr  slottedHeader
	slotIdx  int
	curKey   int64
	valid    bool
	closed   bool
}

func (c *TableCursor) releaseLeaf() {
	if c.hasPin {
		c.leafView.Release()
		c.hasPin = false
	}
	c.valid = false
}

func (c *TableCursor) positionAtLeaf(view pager.PageView, hdr slottedHeader, idx int) (bool, error) {
	key, _, _, _, err := readLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return false, err
	}
	c.leafView = view
	c.hasPin = true
	c.leafHdr = hdr
	c.slotIdx = idx
	c.curKey = key
	c.valid = true
	return true, nil
}

func (c *TableCursor) descendExtreme(ctx context.Context, leftmost bool) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	totalPages := c.r.TotalPages()
	currID := c.table.Root
	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		v, err := c.r.ReadPage(ctx, currID)
		if err != nil {
			return false, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != page.KindTableLeaf && kind != page.KindTableInterior {
			v.Release()
			return false, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), c.payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return false, err
		}
		if kind == page.KindTableLeaf {
			if _, err := ensureTableLeafVerified(v, hdr); err != nil {
				v.Release()
				return false, err
			}
			if hdr.cellCount == 0 {
				v.Release()
				if currID == c.table.Root {
					return false, nil
				}
				return false, ErrCorruptTree
			}
			idx := 0
			if !leftmost {
				idx = int(hdr.cellCount) - 1
			}
			return c.positionAtLeaf(v, hdr, idx)
		}
		if d == MaxTreeDepth {
			v.Release()
			return false, ErrDepthExceeded
		}
		if err := ensureTableInteriorVerified(v, hdr, currID, c.table.Root, totalPages); err != nil {
			v.Release()
			return false, err
		}
		var nextID page.ID
		if leftmost && hdr.cellCount > 0 {
			nextID, _, err = readInteriorCellAt(v.Payload(), hdr, 0, currID, c.table.Root, totalPages)
			if err != nil {
				v.Release()
				return false, err
			}
		} else {
			nextID = hdr.auxID1
		}
		v.Release()
		currID = nextID
	}
	return false, ErrDepthExceeded
}

// First positions the cursor at the smallest key in the table.
func (c *TableCursor) First(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, true)
}

// Last positions the cursor at the largest key in the table.
func (c *TableCursor) Last(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, false)
}

// Seek positions the cursor at the first entry with key >= target.
func (c *TableCursor) Seek(ctx context.Context, key int64) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	view, leafID, hdr, _, err := descendToLeaf(ctx, c.r, c.table.Root, c.payloadLen, key, nil)
	if err != nil {
		return false, err
	}
	if _, err := ensureTableLeafVerified(view, hdr); err != nil {
		view.Release()
		return false, err
	}
	if hdr.cellCount == 0 {
		view.Release()
		if leafID == c.table.Root {
			return false, nil
		}
		return false, ErrCorruptTree
	}

	idx, _, err := searchLeaf(view.Payload(), hdr, key)
	if err != nil {
		view.Release()
		return false, err
	}
	if idx < int(hdr.cellCount) {
		return c.positionAtLeaf(view, hdr, idx)
	}

	nextID := hdr.auxID2
	lastKey, _, _, _, err := readLeafCellAt(view.Payload(), hdr, int(hdr.cellCount)-1)
	view.Release()
	if err != nil {
		return false, err
	}
	if nextID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	nv, err := c.r.ReadPage(ctx, nextID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), c.payloadLen, nextID, totalPages)
	if err != nil || nv.Kind() != page.KindTableLeaf || nh.cellCount == 0 || nh.auxID1 != leafID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	firstKey, _, _, _, err := readLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || firstKey <= lastKey || firstKey < key {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Next advances the cursor to the next entry in ascending key order.
func (c *TableCursor) Next(ctx context.Context) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		c.releaseLeaf()
		return false, err
	}
	if !c.valid {
		return false, nil
	}

	prevKey := c.curKey
	if c.slotIdx+1 < int(c.leafHdr.cellCount) {
		nextIdx := c.slotIdx + 1
		k, _, _, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, nextIdx)
		if err != nil || k <= prevKey {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = nextIdx
		c.curKey = k
		return true, nil
	}

	currID := c.leafView.ID()
	nextID := c.leafHdr.auxID2
	c.releaseLeaf()
	if nextID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	nv, err := c.r.ReadPage(ctx, nextID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), c.payloadLen, nextID, totalPages)
	if err != nil || nv.Kind() != page.KindTableLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	k, _, _, _, err := readLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || k <= prevKey {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Prev moves the cursor to the previous entry in descending key order.
func (c *TableCursor) Prev(ctx context.Context) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		c.releaseLeaf()
		return false, err
	}
	if !c.valid {
		return false, nil
	}

	nextKey := c.curKey
	if c.slotIdx > 0 {
		prevIdx := c.slotIdx - 1
		k, _, _, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, prevIdx)
		if err != nil || k >= nextKey {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = prevIdx
		c.curKey = k
		return true, nil
	}

	currID := c.leafView.ID()
	prevID := c.leafHdr.auxID1
	c.releaseLeaf()
	if prevID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	pv, err := c.r.ReadPage(ctx, prevID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	ph, err := readSlottedHeader(pv.Kind(), pv.Flags(), pv.TypeHeader(), c.payloadLen, prevID, totalPages)
	if err != nil || pv.Kind() != page.KindTableLeaf || ph.cellCount == 0 || ph.auxID2 != currID {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(pv, ph); err != nil {
		pv.Release()
		return false, err
	}
	lastIdx := int(ph.cellCount) - 1
	k, _, _, _, err := readLeafCellAt(pv.Payload(), ph, lastIdx)
	if err != nil || k >= nextKey {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(pv, ph, lastIdx)
}

// Key returns the current key when Valid() is true.
func (c *TableCursor) Key() int64 {
	if !c.Valid() {
		return 0
	}
	return c.curKey
}

// ValueInto copies the current row payload into dst[:0] when Valid() is true.
// Inline rows reuse dst when capacity permits; overflow rows allocate via record.ReadToast.
func (c *TableCursor) ValueInto(ctx context.Context, dst []byte) ([]byte, error) {
	base := dst[:0]
	if c == nil || c.closed {
		return base, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		return base, err
	}
	if !c.valid {
		return base, ErrInvalidArgument
	}
	_, flags, data, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, c.slotIdx)
	if err != nil {
		return base, err
	}
	if flags == cellFlagInline {
		return append(base, data...), nil
	}
	ptr, err := record.DecodeToastPointer(data)
	if err != nil {
		return base, err
	}
	out, err := record.ReadToast(ctx, c.r, ptr, c.maxValBytes)
	if err != nil {
		return base, err
	}
	return out, nil
}

// Value returns the current row payload when Valid() is true.
func (c *TableCursor) Value(ctx context.Context) ([]byte, error) {
	return c.ValueInto(ctx, nil)
}

// Valid reports whether the cursor is positioned on an entry.
func (c *TableCursor) Valid() bool {
	return c != nil && c.valid && !c.closed
}

// Close releases any held page pins idempotently.
func (c *TableCursor) Close() error {
	if c == nil || c.closed {
		return nil
	}
	c.releaseLeaf()
	c.closed = true
	return nil
}

// TableStats holds lightweight physical size estimates for a B+Tree table.
type TableStats struct {
	RowCount  int64
	LeafPages int64
	Depth     int
}

const maxEstStat int64 = 1 << 40

// EstimateStats samples the middle root-to-leaf path in O(depth) page reads to estimate
// table row count, leaf page count, and tree depth without scanning leaves.
func (t Table) EstimateStats(ctx context.Context, r pager.PageReader) (TableStats, error) {
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return TableStats{}, err
	}
	totalPages := r.TotalPages()
	currID := t.Root
	estLeaves := int64(1)

	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return TableStats{}, err
		}
		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return TableStats{}, wrapPageErr(err)
		}
		kind := v.Kind()
		hdr, herr := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if herr != nil {
			v.Release()
			return TableStats{}, herr
		}
		switch kind {
		case page.KindTableLeaf:
			v.Release()
			if d == 1 {
				return TableStats{
					RowCount:  int64(hdr.cellCount),
					LeafPages: 1,
					Depth:     1,
				}, nil
			}
			estRows := estLeaves * max(int64(hdr.cellCount), 1)
			return TableStats{
				RowCount:  min(estRows, maxEstStat),
				LeafPages: estLeaves,
				Depth:     d,
			}, nil
		case page.KindTableInterior:
			if d == MaxTreeDepth {
				v.Release()
				return TableStats{}, ErrDepthExceeded
			}
			fanout := int64(hdr.cellCount) + 1
			if fanout > maxEstStat/max(estLeaves, 1) {
				estLeaves = maxEstStat
			} else {
				estLeaves *= fanout
			}
			var childID page.ID
			if hdr.cellCount == 0 {
				if !validChildPageID(hdr.auxID1, currID, t.Root, totalPages) {
					v.Release()
					return TableStats{}, ErrCorruptTree
				}
				childID = hdr.auxID1
			} else {
				var cerr error
				childID, _, cerr = readInteriorCellAt(
					v.Payload(),
					hdr,
					int(hdr.cellCount)/2,
					currID,
					t.Root,
					totalPages,
				)
				if cerr != nil {
					v.Release()
					return TableStats{}, cerr
				}
			}
			v.Release()
			currID = childID
		default:
			v.Release()
			return TableStats{}, ErrCorruptTree
		}
	}
	return TableStats{}, ErrDepthExceeded
}

// CountCells returns the exact number of live cells in t by descending the leftmost
// path and summing slotted leaf cell counts across the sibling leaf chain without
// decoding row payloads or TOAST pages.
func (t Table) CountCells(ctx context.Context, r pager.PageReader) (int64, error) {
	return countTreeCells(ctx, r, t.Root, false)
}

func countTreeCells(ctx context.Context, r pager.PageReader, root page.ID, isIndex bool) (int64, error) {
	payloadLen, err := validateRootReader(ctx, r, root)
	if err != nil {
		return 0, err
	}
	leafKind := page.KindTableLeaf
	intKind := page.KindTableInterior
	if isIndex {
		leafKind = page.KindIndexLeaf
		intKind = page.KindIndexInterior
	}

	totalPages := r.TotalPages()
	currID := root
	var total int64
	var prevID, nextID page.ID

	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return 0, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != leafKind && kind != intKind {
			v.Release()
			return 0, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return 0, err
		}
		if kind == leafKind {
			if hdr.auxID1 != 0 {
				v.Release()
				return 0, ErrCorruptTree
			}
			if isIndex {
				if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
					v.Release()
					return 0, err
				}
			} else if _, err := ensureTableLeafVerified(v, hdr); err != nil {
				v.Release()
				return 0, err
			}
			if hdr.cellCount == 0 {
				next := hdr.auxID2
				v.Release()
				if currID == root && next == 0 {
					return 0, nil
				}
				return 0, ErrCorruptTree
			}
			total = int64(hdr.cellCount)
			prevID = currID
			nextID = hdr.auxID2
			v.Release()
			break
		}
		if d == MaxTreeDepth {
			v.Release()
			return 0, ErrDepthExceeded
		}
		if isIndex {
			if err := ensureIndexInteriorVerified(v, hdr, currID, root, totalPages); err != nil {
				v.Release()
				return 0, err
			}
		} else if err := ensureTableInteriorVerified(v, hdr, currID, root, totalPages); err != nil {
			v.Release()
			return 0, err
		}
		var childID page.ID
		if hdr.cellCount > 0 {
			if isIndex {
				childID, _, _, _, err = readIndexInteriorCellAt(v.Payload(), hdr, 0, currID, root, totalPages)
			} else {
				childID, _, err = readInteriorCellAt(v.Payload(), hdr, 0, currID, root, totalPages)
			}
			if err != nil {
				v.Release()
				return 0, err
			}
		} else {
			if !validChildPageID(hdr.auxID1, currID, root, totalPages) {
				v.Release()
				return 0, ErrCorruptTree
			}
			childID = hdr.auxID1
		}
		v.Release()
		currID = childID
	}

	visited := uint64(1)
	for nextID != 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if visited >= uint64(totalPages) || nextID == root || nextID == prevID {
			return 0, ErrCorruptTree
		}
		v, err := r.ReadPage(ctx, nextID)
		if err != nil {
			return 0, wrapPageErr(err)
		}
		if v.Kind() != leafKind {
			v.Release()
			return 0, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(leafKind, v.Flags(), v.TypeHeader(), payloadLen, nextID, totalPages)
		if err != nil || hdr.cellCount == 0 || hdr.auxID1 != prevID {
			v.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return 0, err
		}
		if isIndex {
			if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
				v.Release()
				return 0, err
			}
		} else if _, err := ensureTableLeafVerified(v, hdr); err != nil {
			v.Release()
			return 0, err
		}
		total += int64(hdr.cellCount)
		prevID = nextID
		nextID = hdr.auxID2
		visited++
		v.Release()
	}
	return total, nil
}
