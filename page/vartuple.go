package page

import (
	"encoding/binary"
	"errors"
)

const (
	// MaxVarFields is the maximum number of variable-length columns supported by a single row header.
	// Derived from SPEC.md: max 32-byte header for 100 leaf fields / 10 var fields.
	MaxVarFields = 10
)

// ErrInvalidVarTupleSize indicates a buffer is smaller than the required end-offset header array size.
var ErrInvalidVarTupleSize = errors.New("buffer size is smaller than required variable tuple header size")

// VarTuple manages the end-offset header array for variable-length columns in a heap record.
//
// For every variable-length leaf column, a 2-byte end-offset (uint16) is stored relative to the
// start of the data payload (SPEC.md Section 2):
//   - To read field i: start = end_offset[i-1] (or 0 for the first field), end = end_offset[i].
//   - The last field's end boundary is self-contained (no lookup of payload_length required).
//
// NULL vs Empty distinction (foot gun mitigation): an empty value stores a length prefix of 0
// (end_offset[i] == end_offset[i-1]); a NULL value has no payload bytes and is additionally marked
// in the NullBitmap.
type VarTuple struct {
	endOffsets [MaxVarFields]uint16
	varCount   int
}

// NewVarTuple creates a VarTuple sized for the given number of variable-length columns.
func NewVarTuple(varCount int) *VarTuple {
	if varCount < 0 {
		varCount = 0
	}
	if varCount > MaxVarFields {
		varCount = MaxVarFields
	}
	return &VarTuple{varCount: varCount}
}

// VarCount returns the number of variable-length columns tracked.
func (vt *VarTuple) VarCount() int {
	return vt.varCount
}

// HeaderSize returns the size in bytes of the end-offset header array (2 * varCount).
func (vt *VarTuple) HeaderSize() int {
	return 2 * vt.varCount
}

// SetEndOffset stores the end offset for the given variable-length column.
func (vt *VarTuple) SetEndOffset(i int, offset uint16) {
	if i < 0 || i >= vt.varCount {
		return
	}
	vt.endOffsets[i] = offset
}

// EndOffset returns the end offset for the given variable-length column.
func (vt *VarTuple) EndOffset(i int) uint16 {
	if i < 0 || i >= vt.varCount {
		return 0
	}
	return vt.endOffsets[i]
}

// FieldStart returns the start offset of field i (end_offset[i-1], or 0 for the first field).
func (vt *VarTuple) FieldStart(i int) uint16 {
	if i < 0 || i >= vt.varCount {
		return 0
	}
	if i == 0 {
		return 0
	}
	return vt.endOffsets[i-1]
}

// FieldEnd returns the end offset of field i (end_offset[i]).
func (vt *VarTuple) FieldEnd(i int) uint16 {
	return vt.EndOffset(i)
}

// FieldLength returns the byte length of field i (end_offset[i] - end_offset[i-1]).
func (vt *VarTuple) FieldLength(i int) uint16 {
	if i < 0 || i >= vt.varCount {
		return 0
	}
	start := vt.FieldStart(i)
	end := vt.endOffsets[i]
	if end < start {
		return 0
	}
	return end - start
}

// IsEmpty reports whether field i has zero length (end_offset[i] == end_offset[i-1]).
// An empty field is distinct from NULL; NULL is tracked separately in the NullBitmap.
func (vt *VarTuple) IsEmpty(i int) bool {
	if i < 0 || i >= vt.varCount {
		return false
	}
	return vt.endOffsets[i] == vt.FieldStart(i)
}

// Encode serializes the end-offset header array into dst in Little-Endian order with zero allocations.
func (vt *VarTuple) Encode(dst []byte) error {
	if len(dst) < vt.HeaderSize() {
		return ErrInvalidVarTupleSize
	}
	for i := range vt.varCount {
		binary.LittleEndian.PutUint16(dst[i*2:i*2+2], vt.endOffsets[i])
	}
	return nil
}

// Decode deserializes an end-offset header array from src in Little-Endian order with zero allocations.
func (vt *VarTuple) Decode(src []byte, varCount int) error {
	if varCount < 0 {
		varCount = 0
	}
	if varCount > MaxVarFields {
		varCount = MaxVarFields
	}
	if len(src) < varCount*2 {
		return ErrInvalidVarTupleSize
	}

	vt.varCount = varCount
	for i := range varCount {
		vt.endOffsets[i] = binary.LittleEndian.Uint16(src[i*2 : i*2+2])
	}
	return nil
}
