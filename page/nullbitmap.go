package page

import (
	"errors"
)

const (
	// MaxLeafFields is the maximum number of leaf columns supported by a single row header.
	// Derived from SPEC.md: max 32-byte header for 100 leaf fields / 10 var fields.
	MaxLeafFields = 100

	// MaxNullBitmapBytes is the maximum null bitmap size in bytes (ceil(100/8) = 13).
	MaxNullBitmapBytes = (MaxLeafFields + 7) / 8
)

// ErrInvalidNullBitmapSize indicates a buffer is smaller than the required null bitmap byte count.
var ErrInvalidNullBitmapSize = errors.New("buffer size is smaller than required null bitmap size")

// NullBitmapByteCount returns the number of bytes required to store 1 bit per leaf field:
// ceil(leafFields/8).
func NullBitmapByteCount(leafFields int) int {
	return (leafFields + 7) / 8
}

// NullBitmap tracks per-leaf-field NULL state (1 bit per leaf column) plus a parent-null flag
// byte to distinguish a NULL composite struct from a non-NULL struct with all children NULL.
//
// Bit semantics (SPEC.md Section 2): 1 = NULL, 0 = Not NULL.
type NullBitmap struct {
	bitmap      [MaxNullBitmapBytes]byte // 1 bit per leaf field
	parentNull  [MaxNullBitmapBytes]byte // 1 bit per composite parent field
	leafFields  int
	parentCount int
}

// NewNullBitmap creates a NullBitmap sized for the given number of leaf fields.
func NewNullBitmap(leafFields int) *NullBitmap {
	return &NullBitmap{
		leafFields: leafFields,
	}
}

// ByteCount returns the number of bytes in the encoded null bitmap (ceil(leafFields/8)).
func (nb *NullBitmap) ByteCount() int {
	return NullBitmapByteCount(nb.leafFields)
}

// TotalByteCount returns the total encoded byte count (leaf bitmap bytes + parent null bytes).
func (nb *NullBitmap) TotalByteCount() int {
	return nb.ByteCount() + NullBitmapByteCount(nb.parentCount)
}

// LeafFields returns the number of leaf fields tracked by this bitmap.
func (nb *NullBitmap) LeafFields() int {
	return nb.leafFields
}

// Reset clears all null bits and parent-null flags.
func (nb *NullBitmap) Reset() {
	clear(nb.bitmap[:])
	clear(nb.parentNull[:])
}

// SetNull marks the given leaf field as NULL.
func (nb *NullBitmap) SetNull(field int) {
	if field < 0 || field >= nb.leafFields {
		return
	}
	nb.bitmap[field/8] |= 1 << uint(field%8)
}

// ClearNull marks the given leaf field as NOT NULL.
func (nb *NullBitmap) ClearNull(field int) {
	if field < 0 || field >= nb.leafFields {
		return
	}
	nb.bitmap[field/8] &^= 1 << uint(field%8)
}

// IsNull reports whether the given leaf field is NULL.
func (nb *NullBitmap) IsNull(field int) bool {
	if field < 0 || field >= nb.leafFields {
		return false
	}
	return nb.bitmap[field/8]&(1<<uint(field%8)) != 0
}

// SetParentNull marks the given composite parent field as NULL.
func (nb *NullBitmap) SetParentNull(parent int) {
	if parent < 0 || parent >= nb.parentCount {
		return
	}
	nb.parentNull[parent/8] |= 1 << uint(parent%8)
}

// ClearParentNull marks the given composite parent field as NOT NULL.
func (nb *NullBitmap) ClearParentNull(parent int) {
	if parent < 0 || parent >= nb.parentCount {
		return
	}
	nb.parentNull[parent/8] &^= 1 << uint(parent%8)
}

// IsParentNull reports whether the given composite parent field is NULL.
func (nb *NullBitmap) IsParentNull(parent int) bool {
	if parent < 0 || parent >= nb.parentCount {
		return false
	}
	return nb.parentNull[parent/8]&(1<<uint(parent%8)) != 0
}

// SetParentCount configures the number of composite parent fields tracked for parent-null flags.
func (nb *NullBitmap) SetParentCount(count int) {
	if count < 0 {
		count = 0
	}
	nb.parentCount = count
}

// ParentCount returns the number of composite parent fields tracked for parent-null flags.
func (nb *NullBitmap) ParentCount() int {
	return nb.parentCount
}

// Encode serializes the null bitmap into dst with zero allocations.
// The parent-null flag byte is appended after the leaf-field bitmap bytes.
func (nb *NullBitmap) Encode(dst []byte) error {
	leafBytes := nb.ByteCount()
	parentBytes := NullBitmapByteCount(nb.parentCount)
	total := leafBytes + parentBytes

	if len(dst) < total {
		return ErrInvalidNullBitmapSize
	}

	copy(dst[:leafBytes], nb.bitmap[:leafBytes])
	copy(dst[leafBytes:leafBytes+parentBytes], nb.parentNull[:parentBytes])
	return nil
}

// Decode deserializes a null bitmap from src with zero allocations.
// leafFields specifies the number of scalar leaf fields.
// parentCount specifies the number of composite parent fields tracked for parent-null flags.
func (nb *NullBitmap) Decode(src []byte, leafFields, parentCount int) error {
	if leafFields < 0 {
		leafFields = 0
	}
	if parentCount < 0 {
		parentCount = 0
	}
	if leafFields > MaxLeafFields {
		leafFields = MaxLeafFields
	}

	leafBytes := NullBitmapByteCount(leafFields)
	parentBytes := NullBitmapByteCount(parentCount)
	total := leafBytes + parentBytes

	if len(src) < total {
		return ErrInvalidNullBitmapSize
	}

	nb.leafFields = leafFields
	nb.parentCount = parentCount
	clear(nb.bitmap[:])
	clear(nb.parentNull[:])
	copy(nb.bitmap[:leafBytes], src[:leafBytes])
	copy(nb.parentNull[:parentBytes], src[leafBytes:total])
	return nil
}
