package index

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrWrongNodeType indicates an operation was attempted on the wrong B+Tree node type
// (e.g., a leaf operation on an interior node).
var ErrWrongNodeType = errors.New("operation not valid for this B+Tree node type")

// BTreePage wraps a slotted page as a B+Tree index page.
//
// Interior Nodes (page.PageTypeBTreeInterior): array of (Key, Child Page ID) pairs.
// Leaf Nodes (page.PageTypeBTreeLeaf): array of (Key, RowID) pairs, with Next/Prev Leaf Page ID pointers
// for O(1) directional range scans.
//
// Entry payload layout (fixed suffix, no length prefix):
//   - Leaf:     [key bytes][RowID 8 bytes]
//   - Interior: [key bytes][Child Page ID 4 bytes]
//
// Keys are stored as memcomparable byte slices and kept sorted for binary search.
type BTreePage struct {
	sp *page.SlottedPage
}

// NewBTreePage creates a new B+Tree page of the given type (Leaf or Interior).
// Returns nil for an invalid page type.
func NewBTreePage(pageType uint16) *BTreePage {
	if pageType != page.PageTypeBTreeLeaf && pageType != page.PageTypeBTreeInterior {
		return nil
	}
	sp := page.NewSlottedPage(pageType)
	return &BTreePage{sp: sp}
}

// WrapBTreePage wraps an existing slotted page as a B+Tree page.
func WrapBTreePage(sp *page.SlottedPage) (*BTreePage, error) {
	if sp.PageType() != page.PageTypeBTreeLeaf && sp.PageType() != page.PageTypeBTreeInterior {
		return nil, ErrWrongNodeType
	}
	return &BTreePage{sp: sp}, nil
}

// Count returns the number of entries in the page.
func (bp *BTreePage) Count() uint16 {
	return bp.sp.SlotCount()
}

// IsLeaf reports whether this is a leaf node.
func (bp *BTreePage) IsLeaf() bool {
	return bp.sp.PageType() == page.PageTypeBTreeLeaf
}

// NextLeaf returns the Next Leaf Page ID (leaf nodes only).
func (bp *BTreePage) NextLeaf() page.ID {
	return bp.sp.NextPageID()
}

// SetNextLeaf updates the Next Leaf Page ID.
func (bp *BTreePage) SetNextLeaf(id page.ID) {
	bp.sp.SetNextPageID(id)
}

// PrevLeaf returns the Prev Leaf Page ID (leaf nodes only).
func (bp *BTreePage) PrevLeaf() page.ID {
	return bp.sp.PrevPageID()
}

// SetPrevLeaf updates the Prev Leaf Page ID.
func (bp *BTreePage) SetPrevLeaf(id page.ID) {
	bp.sp.SetPrevPageID(id)
}

// PageLSN returns the page's replay-barrier LSN (bytes 16-23).
func (bp *BTreePage) PageLSN() uint64 {
	return bp.sp.PageLSN()
}

// SetPageLSN stamps the page's replay-barrier LSN. The commit path sets it to
// the LSN of the page's WAL frame so replay skips older frames for the page.
func (bp *BTreePage) SetPageLSN(lsn uint64) {
	bp.sp.SetPageLSN(lsn)
}

// Reserved returns the reserved header word (bytes 20-23). Index trees use it
// on the head leaf to name the interior entry point.
func (bp *BTreePage) Reserved() uint32 {
	return bp.sp.Reserved()
}

// SetReserved updates the reserved header word (bytes 20-23).
func (bp *BTreePage) SetReserved(v uint32) {
	bp.sp.SetReserved(v)
}

// compareKeys compares two memcomparable byte-slice keys.
func compareKeys(a, b []byte) int {
	return bytes.Compare(a, b)
}

// findSlot returns the index of the first entry whose key is >= target, or Count() if none.
func (bp *BTreePage) findSlot(target []byte) (uint16, error) {
	lo := uint16(0)
	hi := bp.Count()
	for lo < hi {
		mid := lo + (hi-lo)/2
		key, _, err := bp.GetEntry(mid)
		if err != nil {
			return 0, err
		}
		cmp := compareKeys(key, target)
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, nil
}

// GetEntry returns the key and the raw value bytes (RowID or Child Page ID) at the given index.
func (bp *BTreePage) GetEntry(i uint16) ([]byte, []byte, error) {
	payload, err := bp.sp.Get(i)
	if err != nil {
		return nil, nil, err
	}
	if bp.IsLeaf() {
		if len(payload) < page.RowIDSize {
			return nil, nil, page.ErrCorruptedPage
		}
		keyLen := len(payload) - page.RowIDSize
		return payload[:keyLen], payload[keyLen:], nil
	}
	if len(payload) < 4 {
		return nil, nil, page.ErrCorruptedPage
	}
	keyLen := len(payload) - 4
	return payload[:keyLen], payload[keyLen:], nil
}

// GetLeaf returns the key and RowID at the given index (leaf nodes only).
func (bp *BTreePage) GetLeaf(i uint16) ([]byte, page.RowID, error) {
	if !bp.IsLeaf() {
		return nil, 0, ErrWrongNodeType
	}
	key, value, err := bp.GetEntry(i)
	if err != nil {
		return nil, 0, err
	}
	rowID, _ := page.DecodeRowID(value)
	return key, rowID, nil
}

// GetInterior returns the key and Child Page ID at the given index (interior nodes only).
func (bp *BTreePage) GetInterior(i uint16) ([]byte, page.ID, error) {
	if bp.IsLeaf() {
		return nil, 0, ErrWrongNodeType
	}
	key, value, err := bp.GetEntry(i)
	if err != nil {
		return nil, 0, err
	}
	childID := page.ID(binary.LittleEndian.Uint32(value[:4]))
	return key, childID, nil
}

// InsertLeaf inserts a (key, RowID) pair into a leaf node, keeping entries sorted by key.
func (bp *BTreePage) InsertLeaf(key []byte, rowID page.RowID) (uint16, error) {
	if !bp.IsLeaf() {
		return 0, ErrWrongNodeType
	}
	totalLen := len(key) + page.RowIDSize
	if totalLen > page.MaxRowSize {
		return 0, page.ErrRowTooLarge
	}

	var stackBuf [128]byte
	var payload []byte
	if totalLen <= len(stackBuf) {
		payload = stackBuf[:totalLen]
	} else {
		buf := page.GetBuffer()
		defer page.PutBuffer(buf)
		payload = buf[:totalLen]
	}

	copy(payload[:len(key)], key)
	_ = rowID.Encode(payload[len(key):])

	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, err
	}
	return bp.sp.InsertAt(pos, payload)
}

// AppendLeaf appends a (key, RowID) pair at the end of a leaf node without
// binary search; callers must insert keys in sorted non-decreasing order.
func (bp *BTreePage) AppendLeaf(key []byte, rowID page.RowID) (uint16, error) {
	if !bp.IsLeaf() {
		return 0, ErrWrongNodeType
	}
	totalLen := len(key) + page.RowIDSize
	if totalLen > page.MaxRowSize {
		return 0, page.ErrRowTooLarge
	}

	var stackBuf [128]byte
	var payload []byte
	if totalLen <= len(stackBuf) {
		payload = stackBuf[:totalLen]
	} else {
		buf := page.GetBuffer()
		defer page.PutBuffer(buf)
		payload = buf[:totalLen]
	}
	copy(payload[:len(key)], key)
	_ = rowID.Encode(payload[len(key):])
	return bp.sp.InsertAt(bp.Count(), payload)
}

// InsertInterior inserts a (key, Child Page ID) pair into an interior node, keeping entries sorted.
func (bp *BTreePage) InsertInterior(key []byte, childPageID page.ID) (uint16, error) {
	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, err
	}
	return bp.InsertInteriorAt(pos, key, childPageID)
}

// InsertInteriorAt inserts a (key, Child Page ID) pair at the given entry
// position, shifting later entries right. Callers that derive the position
// from structural alignment (interior entry j ↔ child j) must use this rather
// than key-positioned insertion, which is ambiguous when duplicate
// separators exist.
func (bp *BTreePage) InsertInteriorAt(pos uint16, key []byte, childPageID page.ID) (uint16, error) {
	if bp.IsLeaf() {
		return 0, ErrWrongNodeType
	}
	totalLen := len(key) + 4
	if totalLen > page.MaxRowSize {
		return 0, page.ErrRowTooLarge
	}
	if pos > bp.Count() {
		return 0, page.ErrInvalidSlotIndex
	}

	var stackBuf [128]byte
	var payload []byte
	if totalLen <= len(stackBuf) {
		payload = stackBuf[:totalLen]
	} else {
		buf := page.GetBuffer()
		defer page.PutBuffer(buf)
		payload = buf[:totalLen]
	}

	copy(payload[:len(key)], key)
	binary.LittleEndian.PutUint32(payload[len(key):], uint32(childPageID))

	return bp.sp.InsertAt(pos, payload)
}

// DeleteInteriorAt removes the entry at the given position from an interior
// node, shifting later entries left and compacting.
func (bp *BTreePage) DeleteInteriorAt(pos uint16) error {
	if bp.IsLeaf() {
		return ErrWrongNodeType
	}
	if pos >= bp.Count() {
		return page.ErrInvalidSlotIndex
	}

	count := bp.Count()
	for i := pos; i+1 < count; i++ {
		bp.sp.SetSlotAt(i, bp.sp.SlotAt(i+1))
	}
	bp.sp.SetSlotAt(count-1, page.Slot{Offset: 0, Length: 0})
	bp.sp.SetSlotCount(count - 1)
	return nil
}

// DeleteLeaf removes the entry with the given key from a leaf node, shifting subsequent
// entries left. Payload bytes are reclaimed lazily by SlottedPage.Insert when needed.
func (bp *BTreePage) DeleteLeaf(key []byte) error {
	if !bp.IsLeaf() {
		return ErrWrongNodeType
	}

	pos, err := bp.findSlot(key)
	if err != nil {
		return err
	}
	if pos >= bp.Count() {
		return nil
	}
	gotKey, _, err := bp.GetLeaf(pos)
	if err != nil {
		return err
	}
	if compareKeys(gotKey, key) != 0 {
		return nil
	}

	// Shift slot directory entries [pos+1, count-1] left by one.
	count := bp.Count()
	for i := pos; i+1 < count; i++ {
		bp.sp.SetSlotAt(i, bp.sp.SlotAt(i+1))
	}
	bp.sp.SetSlotAt(count-1, page.Slot{Offset: 0, Length: 0})
	bp.sp.SetSlotCount(count - 1)
	return nil
}

// DeleteLeafEntry removes the single entry matching both key and rowID,
// leaving duplicate keys for other rows intact. Returns deleted=true if found.
func (bp *BTreePage) DeleteLeafEntry(key []byte, rowID page.RowID) (bool, error) {
	if !bp.IsLeaf() {
		return false, ErrWrongNodeType
	}

	pos, err := bp.findSlot(key)
	if err != nil {
		return false, err
	}
	count := bp.Count()
	for pos < count {
		gotKey, gotID, err := bp.GetLeaf(pos)
		if err != nil {
			return false, err
		}
		if compareKeys(gotKey, key) != 0 {
			return false, nil
		}
		if gotID == rowID {
			for i := pos; i+1 < count; i++ {
				bp.sp.SetSlotAt(i, bp.sp.SlotAt(i+1))
			}
			bp.sp.SetSlotAt(count-1, page.Slot{Offset: 0, Length: 0})
			bp.sp.SetSlotCount(count - 1)
			return true, nil
		}
		pos++
	}
	return false, nil
}

// LookupLeaf finds the RowID for a key in a leaf node via binary search.
func (bp *BTreePage) LookupLeaf(key []byte) (page.RowID, bool, error) {
	if !bp.IsLeaf() {
		return 0, false, ErrWrongNodeType
	}
	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, false, err
	}
	if pos >= bp.Count() {
		return 0, false, nil
	}
	gotKey, rowID, err := bp.GetLeaf(pos)
	if err != nil {
		return 0, false, err
	}
	if compareKeys(gotKey, key) != 0 {
		return 0, false, nil
	}
	return rowID, true, nil
}

// LookupInterior finds the Child Page ID for a key in an interior node via binary search.
func (bp *BTreePage) LookupInterior(key []byte) (page.ID, bool, error) {
	if bp.IsLeaf() {
		return 0, false, ErrWrongNodeType
	}
	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, false, err
	}
	if pos >= bp.Count() {
		return 0, false, nil
	}
	gotKey, childID, err := bp.GetInterior(pos)
	if err != nil {
		return 0, false, err
	}
	if compareKeys(gotKey, key) != 0 {
		return 0, false, nil
	}
	return childID, true, nil
}

// Encode writes the full B+Tree page into dst.
func (bp *BTreePage) Encode(dst []byte) error {
	return bp.sp.Encode(dst)
}

// Decode loads and validates a B+Tree page from src.
func (bp *BTreePage) Decode(src []byte) error {
	return bp.sp.Decode(src)
}

// Clear removes all entries from the node, keeping its page identity.
// Rebuild paths use it to refill an existing chain without leaking pages.
func (bp *BTreePage) Clear() error {
	count := int(bp.Count())
	for i := range count {
		bp.sp.SetSlotAt(uint16(i), page.Slot{Offset: 0, Length: 0})
	}
	bp.sp.SetSlotCount(0)
	return bp.sp.Compact()
}

// Split splits the current node into two halves, moving approximately half of its entries
// into rightSibling (which must be an empty BTreePage of the same node type).
//
// For Leaf nodes:
// - Entries from index mid (count/2) to count-1 are copied to rightSibling.
// - Returns splitKey, which is the first key in rightSibling.
// - The current node is truncated to retain entries [0, mid-1] and compacted.
// - The NextLeaf link of rightSibling inherits bp.NextLeaf().
//
// For Interior nodes:
// - The middle entry's key at mid is promoted and returned as splitKey.
// - Entries from mid+1 to count-1 are copied to rightSibling.
// - The current node is truncated to retain entries [0, mid-1] and compacted.
func (bp *BTreePage) Split(rightSibling *BTreePage) ([]byte, error) {
	if rightSibling == nil {
		return nil, errors.New("right sibling must not be nil")
	}
	if rightSibling.sp.PageType() != bp.sp.PageType() {
		return nil, ErrWrongNodeType
	}
	if rightSibling.Count() != 0 {
		return nil, errors.New("right sibling must be empty")
	}

	count := bp.Count()
	if count < 2 {
		return nil, errors.New("cannot split node with fewer than 2 entries")
	}

	mid := count / 2

	if bp.IsLeaf() {
		splitKey, _, err := bp.GetLeaf(mid)
		if err != nil {
			return nil, err
		}
		splitKeyCopy := make([]byte, len(splitKey))
		copy(splitKeyCopy, splitKey)

		// Move entries [mid, count-1] to rightSibling
		for i := mid; i < count; i++ {
			k, rID, err := bp.GetLeaf(i)
			if err != nil {
				return nil, err
			}
			if _, err := rightSibling.InsertLeaf(k, rID); err != nil {
				return nil, err
			}
		}

		rightSibling.SetNextLeaf(bp.NextLeaf())

		// Truncate left node to mid entries
		for i := mid; i < count; i++ {
			bp.sp.SetSlotAt(i, page.Slot{Offset: 0, Length: 0})
		}
		bp.sp.SetSlotCount(mid)
		if err := bp.sp.Compact(); err != nil {
			return nil, err
		}

		return splitKeyCopy, nil
	}

	// Interior node
	promotedKey, _, err := bp.GetInterior(mid)
	if err != nil {
		return nil, err
	}
	promotedKeyCopy := make([]byte, len(promotedKey))
	copy(promotedKeyCopy, promotedKey)

	// Move entries [mid+1, count-1] to rightSibling in positional order so
	// duplicate separators keep their exact child-pointer alignment.
	for i := mid + 1; i < count; i++ {
		k, childID, err := bp.GetInterior(i)
		if err != nil {
			return nil, err
		}
		if _, err := rightSibling.InsertInteriorAt(i-(mid+1), k, childID); err != nil {
			return nil, err
		}
	}

	// Truncate left node to mid entries
	for i := mid; i < count; i++ {
		bp.sp.SetSlotAt(i, page.Slot{Offset: 0, Length: 0})
	}
	bp.sp.SetSlotCount(mid)
	if err := bp.sp.Compact(); err != nil {
		return nil, err
	}

	return promotedKeyCopy, nil
}
