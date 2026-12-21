package btree

import (
	"context"
	"math"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

// OpenCursor opens a bidirectional cursor over idx.
func (idx Index) OpenCursor(ctx context.Context, r pager.PageReader) (*IndexCursor, error) {
	payloadLen, err := validateRootReader(ctx, r, idx.Root)
	if err != nil {
		return nil, err
	}
	maxValBytes, err := resolveMaxValueBytes(idx.MaxValueBytes)
	if err != nil {
		return nil, err
	}
	return &IndexCursor{
		index:       idx,
		r:           r,
		payloadLen:  payloadLen,
		maxValBytes: maxValBytes,
	}, nil
}

// IndexCursor provides bidirectional iteration over an Index B+Tree snapshot.
type IndexCursor struct {
	index       Index
	r           pager.PageReader
	payloadLen  int
	maxValBytes uint32

	hasPin    bool
	leafView  pager.PageView
	leafHdr   slottedHeader
	slotIdx   int
	curKey    []byte
	curRowKey int64
	curFlags  uint8
	valid     bool
	closed    bool
}

func (c *IndexCursor) releaseLeaf() {
	if c.hasPin {
		c.leafView.Release()
		c.hasPin = false
	}
	c.valid = false
}

func (c *IndexCursor) positionAtLeaf(view pager.PageView, hdr slottedHeader, idx int) (bool, error) {
	key, rk, flags, _, _, err := readIndexLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return false, err
	}
	c.leafView = view
	c.hasPin = true
	c.leafHdr = hdr
	c.slotIdx = idx
	c.curKey = append(c.curKey[:0], key...)
	c.curRowKey = rk
	c.curFlags = flags
	c.valid = true
	return true, nil
}

func (c *IndexCursor) descendExtreme(ctx context.Context, leftmost bool) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	totalPages := c.r.TotalPages()
	currID := c.index.Root
	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		v, err := c.r.ReadPage(ctx, currID)
		if err != nil {
			return false, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != page.KindIndexLeaf && kind != page.KindIndexInterior {
			v.Release()
			return false, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), c.payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return false, err
		}
		if kind == page.KindIndexLeaf {
			if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
				v.Release()
				return false, err
			}
			if hdr.cellCount == 0 {
				v.Release()
				if currID == c.index.Root {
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
		if err := ensureIndexInteriorVerified(v, hdr, currID, c.index.Root, totalPages); err != nil {
			v.Release()
			return false, err
		}
		var nextID page.ID
		if leftmost && hdr.cellCount > 0 {
			nextID, _, _, _, err = readIndexInteriorCellAt(v.Payload(), hdr, 0, currID, c.index.Root, totalPages)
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

// First positions the cursor at the smallest (Key, RowKey) entry in the index.
func (c *IndexCursor) First(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, true)
}

// Last positions the cursor at the largest (Key, RowKey) entry in the index.
func (c *IndexCursor) Last(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, false)
}

// Seek positions the cursor at the first entry with entry.Key >= key.
func (c *IndexCursor) Seek(ctx context.Context, key []byte) (bool, error) {
	return c.SeekLower(ctx, key, math.MinInt64)
}

// SeekLower positions the cursor at the first entry with (entry.Key, entry.RowKey) >= (key, rowKey).
func (c *IndexCursor) SeekLower(ctx context.Context, key []byte, rowKey int64) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	view, leafID, hdr, _, err := descendIndexToLeaf(ctx, c.r, c.index.Root, c.payloadLen, key, rowKey, nil)
	if err != nil {
		return false, err
	}
	if _, err := ensureIndexLeafVerified(view, hdr); err != nil {
		view.Release()
		return false, err
	}
	if hdr.cellCount == 0 {
		view.Release()
		if leafID == c.index.Root {
			return false, nil
		}
		return false, ErrCorruptTree
	}

	idx, _, err := searchIndexLeaf(view.Payload(), hdr, key, rowKey)
	if err != nil {
		view.Release()
		return false, err
	}
	if idx < int(hdr.cellCount) {
		return c.positionAtLeaf(view, hdr, idx)
	}

	nextID := hdr.auxID2
	lk, lrk, _, _, _, err := readIndexLeafCellAt(view.Payload(), hdr, int(hdr.cellCount)-1)
	var lastKey []byte
	if err == nil {
		lastKey = append([]byte(nil), lk...)
	}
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
	if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != leafID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	fk, frk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || compareIndexEntry(fk, frk, lastKey, lrk) <= 0 || compareIndexEntry(fk, frk, key, rowKey) < 0 {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Next advances the cursor to the next entry in ascending (Key, RowKey) order.
func (c *IndexCursor) Next(ctx context.Context) (bool, error) {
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

	if c.slotIdx+1 < int(c.leafHdr.cellCount) {
		nextIdx := c.slotIdx + 1
		k, rk, flags, _, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, nextIdx)
		if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) <= 0 {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = nextIdx
		c.curKey = append(c.curKey[:0], k...)
		c.curRowKey = rk
		c.curFlags = flags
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
	if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	k, rk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) <= 0 {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Prev moves the cursor to the previous entry in descending (Key, RowKey) order.
func (c *IndexCursor) Prev(ctx context.Context) (bool, error) {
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

	if c.slotIdx > 0 {
		prevIdx := c.slotIdx - 1
		k, rk, flags, _, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, prevIdx)
		if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) >= 0 {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = prevIdx
		c.curKey = append(c.curKey[:0], k...)
		c.curRowKey = rk
		c.curFlags = flags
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
	if err != nil || pv.Kind() != page.KindIndexLeaf || ph.cellCount == 0 || ph.auxID2 != currID {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(pv, ph); err != nil {
		pv.Release()
		return false, err
	}
	lastIdx := int(ph.cellCount) - 1
	k, rk, _, _, _, err := readIndexLeafCellAt(pv.Payload(), ph, lastIdx)
	if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) >= 0 {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(pv, ph, lastIdx)
}

// KeyInto appends the current key into dst[:0] when Valid() is true, returning nil otherwise.
func (c *IndexCursor) KeyInto(dst []byte) []byte {
	if !c.Valid() {
		return nil
	}
	return append(dst[:0], c.curKey...)
}

// Key returns an independent copy of the current key when Valid() is true.
func (c *IndexCursor) Key() []byte {
	if !c.Valid() {
		return nil
	}
	out := make([]byte, len(c.curKey))
	copy(out, c.curKey)
	return out
}

// RowKey returns the current clustered row key when Valid() is true.
func (c *IndexCursor) RowKey() int64 {
	if !c.Valid() {
		return 0
	}
	return c.curRowKey
}

// HasNull reports whether the current index entry had any NULL key column when Valid() is true.
func (c *IndexCursor) HasNull() bool {
	return c.Valid() && c.curFlags&indexFlagHasNull != 0
}

// Include returns the current covering INCLUDE payload when Valid() is true.
func (c *IndexCursor) Include(ctx context.Context) ([]byte, error) {
	if c == nil || c.closed {
		return nil, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.valid {
		return nil, ErrInvalidArgument
	}
	_, _, flags, incData, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, c.slotIdx)
	if err != nil {
		return nil, err
	}
	var toastFlag uint8
	if flags&indexFlagOverflow != 0 {
		toastFlag = cellFlagOverflow
	}
	return readCellPayload(ctx, c.r, toastFlag, incData, c.maxValBytes)
}

// Valid reports whether the cursor is positioned on an entry.
func (c *IndexCursor) Valid() bool {
	return c != nil && c.valid && !c.closed
}

// Close releases any held page pins idempotently.
func (c *IndexCursor) Close() error {
	if c == nil || c.closed {
		return nil
	}
	c.releaseLeaf()
	c.closed = true
	return nil
}
