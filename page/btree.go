package page

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// ErrWrongNodeType indicates an operation was attempted on the wrong B+Tree node type
// (e.g., a leaf operation on an interior node).
var ErrWrongNodeType = errors.New("operation not valid for this B+Tree node type")

// BTreePage wraps a slotted page as a B+Tree index page (SPEC.md Section 4).
//
// Interior Nodes (Type 3): array of (Key, Child Page ID) pairs.
// Leaf Nodes (Type 2): array of (Key, RowID) pairs, with Next/Prev Leaf Page ID pointers
// for O(1) directional range scans.
//
// Entry payload layout (fixed suffix, no length prefix):
//   - Leaf:     [key bytes][RowID 8 bytes]
//   - Interior: [key bytes][Child Page ID 4 bytes]
//
// Keys are stored as memcomparable byte slices and kept sorted for binary search.
type BTreePage struct {
	sp *SlottedPage
}

// NewBTreePage creates a new B+Tree page of the given type (Leaf or Interior).
// Returns nil for an invalid page type.
func NewBTreePage(pageType uint16) *BTreePage {
	if pageType != PageTypeBTreeLeaf && pageType != PageTypeBTreeInterior {
		return nil
	}
	sp := NewSlottedPage(pageType)
	return &BTreePage{sp: sp}
}

// WrapBTreePage wraps an existing slotted page as a B+Tree page.
func WrapBTreePage(sp *SlottedPage) (*BTreePage, error) {
	if sp.PageType() != PageTypeBTreeLeaf && sp.PageType() != PageTypeBTreeInterior {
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
	return bp.sp.PageType() == PageTypeBTreeLeaf
}

// NextLeaf returns the Next Leaf Page ID (leaf nodes only).
func (bp *BTreePage) NextLeaf() ID {
	return bp.sp.NextPageID()
}

// SetNextLeaf updates the Next Leaf Page ID.
func (bp *BTreePage) SetNextLeaf(id ID) {
	bp.sp.SetNextPageID(id)
}

// PrevLeaf returns the Prev Leaf Page ID (leaf nodes only).
func (bp *BTreePage) PrevLeaf() ID {
	return bp.sp.PrevPageID()
}

// SetPrevLeaf updates the Prev Leaf Page ID.
func (bp *BTreePage) SetPrevLeaf(id ID) {
	bp.sp.SetPrevPageID(id)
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
		if len(payload) < RowIDSize {
			return nil, nil, ErrCorruptedPage
		}
		keyLen := len(payload) - RowIDSize
		return payload[:keyLen], payload[keyLen:], nil
	}
	if len(payload) < 4 {
		return nil, nil, ErrCorruptedPage
	}
	keyLen := len(payload) - 4
	return payload[:keyLen], payload[keyLen:], nil
}

// GetLeaf returns the key and RowID at the given index (leaf nodes only).
func (bp *BTreePage) GetLeaf(i uint16) ([]byte, RowID, error) {
	if !bp.IsLeaf() {
		return nil, 0, ErrWrongNodeType
	}
	key, value, err := bp.GetEntry(i)
	if err != nil {
		return nil, 0, err
	}
	rowID, _ := DecodeRowID(value)
	return key, rowID, nil
}

// GetInterior returns the key and Child Page ID at the given index (interior nodes only).
func (bp *BTreePage) GetInterior(i uint16) ([]byte, ID, error) {
	if bp.IsLeaf() {
		return nil, 0, ErrWrongNodeType
	}
	key, value, err := bp.GetEntry(i)
	if err != nil {
		return nil, 0, err
	}
	childID := ID(binary.LittleEndian.Uint32(value[:4]))
	return key, childID, nil
}

// InsertLeaf inserts a (key, RowID) pair into a leaf node, keeping entries sorted by key.
func (bp *BTreePage) InsertLeaf(key []byte, rowID RowID) (uint16, error) {
	if !bp.IsLeaf() {
		return 0, ErrWrongNodeType
	}
	payload := make([]byte, len(key)+RowIDSize)
	copy(payload[:len(key)], key)
	_ = rowID.Encode(payload[len(key):])

	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, err
	}
	return bp.insertAt(pos, payload)
}

// InsertInterior inserts a (key, Child Page ID) pair into an interior node, keeping entries sorted.
func (bp *BTreePage) InsertInterior(key []byte, childPageID ID) (uint16, error) {
	if bp.IsLeaf() {
		return 0, ErrWrongNodeType
	}
	payload := make([]byte, len(key)+4)
	copy(payload[:len(key)], key)
	binary.LittleEndian.PutUint32(payload[len(key):], uint32(childPageID))

	pos, err := bp.findSlot(key)
	if err != nil {
		return 0, err
	}
	return bp.insertAt(pos, payload)
}

// DeleteLeaf removes the entry with the given key from a leaf node, shifting subsequent
// entries left and compacting to reclaim the freed slot. A missing key is a no-op.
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

	// Shift entries [pos+1, count-1] left by one to fill the gap.
	count := bp.Count()
	for i := pos; i+1 < count; i++ {
		nextKey, nextValue, err := bp.GetEntry(i + 1)
		if err != nil {
			return err
		}
		nextPayload := make([]byte, len(nextKey)+len(nextValue))
		copy(nextPayload[:len(nextKey)], nextKey)
		copy(nextPayload[len(nextKey):], nextValue)
		if err := bp.sp.Update(i, nextPayload); err != nil {
			return err
		}
	}

	// Mark the trailing duplicate slot deleted, then compact to trim it.
	if err := bp.sp.Delete(count - 1); err != nil {
		return err
	}
	return bp.sp.Compact()
}

// insertAt inserts a payload at the given slot position, shifting subsequent entries.
func (bp *BTreePage) insertAt(pos uint16, payload []byte) (uint16, error) {
	count := bp.Count()
	if pos > count {
		pos = count
	}

	// Append the new payload at the end (slot == count).
	slot, err := bp.sp.Insert(payload)
	if err != nil {
		return 0, err
	}

	// Save the new payload before shifting (slot will be overwritten by the rotation).
	newKey, newValue, err := bp.GetEntry(slot)
	if err != nil {
		return 0, err
	}
	newPayload := make([]byte, len(newKey)+len(newValue))
	copy(newPayload[:len(newKey)], newKey)
	copy(newPayload[len(newKey):], newValue)

	// Shift entries [pos, count-1] right by one to make room at position pos.
	for i := count; i > pos; i-- {
		prevKey, prevValue, err := bp.GetEntry(i - 1)
		if err != nil {
			return 0, err
		}
		prevPayload := make([]byte, len(prevKey)+len(prevValue))
		copy(prevPayload[:len(prevKey)], prevKey)
		copy(prevPayload[len(prevKey):], prevValue)
		if err := bp.sp.Update(i, prevPayload); err != nil {
			return 0, err
		}
	}

	// Write the new payload into position pos.
	if err := bp.sp.Update(pos, newPayload); err != nil {
		return 0, err
	}

	return pos, nil
}

// LookupLeaf finds the RowID for a key in a leaf node via binary search.
func (bp *BTreePage) LookupLeaf(key []byte) (RowID, bool, error) {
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
func (bp *BTreePage) LookupInterior(key []byte) (ID, bool, error) {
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

// Encode writes the full 8192-byte B+Tree page into dst.
func (bp *BTreePage) Encode(dst []byte) error {
	return bp.sp.Encode(dst)
}

// Decode loads and validates an 8192-byte B+Tree page from src.
func (bp *BTreePage) Decode(src []byte) error {
	return bp.sp.Decode(src)
}
