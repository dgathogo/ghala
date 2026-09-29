package page

// Row flag constants.
const (
	// FlagLive marks a live row payload.
	FlagLive RowFlags = 0x01

	// FlagForwardedRedirect marks a redirect slot whose RowIDSize payload contains the target RowID.
	FlagForwardedRedirect RowFlags = 0x02

	// FlagForwardingTarget marks a forwarding target payload with a BackPointerSize back-pointer.
	FlagForwardingTarget RowFlags = 0x04
)

// RowFlags is a single byte of row header flags.
type RowFlags byte

// IsLive reports whether the row is live.
func (f RowFlags) IsLive() bool { return f&FlagLive != 0 }

// IsForwardedRedirect reports whether the slot is a forwarding redirect.
func (f RowFlags) IsForwardedRedirect() bool { return f&FlagForwardedRedirect != 0 }

// IsForwardingTarget reports whether the payload is a forwarding target.
func (f RowFlags) IsForwardingTarget() bool { return f&FlagForwardingTarget != 0 }

// Set returns the flags with the given flag bit(s) set.
func (f RowFlags) Set(flag RowFlags) RowFlags { return f | flag }

// Clear returns the flags with the given flag bit(s) cleared.
func (f RowFlags) Clear(flag RowFlags) RowFlags { return f &^ flag }

// HeaderOffsets describes the byte offsets of the null bitmap and var end-offset array
// within a row header, accounting for the conditional BackPointerSize shift for forwarding targets.
type HeaderOffsets struct {
	// NullBitmapOffset is the byte offset where the null bitmap begins.
	NullBitmapOffset int

	// VarEndOffsetOffset is the byte offset where the var end-offset array begins.
	VarEndOffsetOffset int
}

// ComputeHeaderOffsets computes the null bitmap and var end-offset array offsets for a row header.
//
// If Flags & FlagForwardingTarget is set, the null bitmap starts at offset 1 + BackPointerSize
// (1 flag byte + BackPointerSize back-pointer bytes) instead of 1, and var end-offsets start at
// 1 + BackPointerSize + ceil(LeafFields/8) instead of 1 + ceil(LeafFields/8).
func ComputeHeaderOffsets(flags RowFlags, leafFields, varCount int) HeaderOffsets {
	nullBitmapOffset := 1
	if flags.IsForwardingTarget() {
		nullBitmapOffset = 1 + BackPointerSize
	}
	varEndOffsetOffset := nullBitmapOffset + NullBitmapByteCount(leafFields)
	return HeaderOffsets{
		NullBitmapOffset:   nullBitmapOffset,
		VarEndOffsetOffset: varEndOffsetOffset,
	}
}

// Forwarding manages single-hop forwarding redirects.
//
// The original redirect slot A stays in place with Flags = FlagForwardedRedirect and its RowIDSize payload
// contains the current target RowID. When a target expands and moves (B -> C), the redirect
// is updated to point directly to C (never A -> B -> C). The back-pointer stored in any
// forwarding target payload always references the original redirect slot A to preserve the
// single-hop invariant across infinite expansions.
type Forwarding struct {
	source RowID // original redirect slot A (invariant: always the original)
	target RowID // current target slot
}

// NewForwarding creates a forwarding record where source is the original redirect slot A
// and target is the initial target slot B.
func NewForwarding(source, target RowID) *Forwarding {
	return &Forwarding{source: source, target: target}
}

// Source returns the original redirect slot A.
func (f *Forwarding) Source() RowID { return f.source }

// Target returns the current target slot.
func (f *Forwarding) Target() RowID { return f.target }

// RedirectTo moves the target to newTarget. The original source A is preserved so that the
// redirect always points directly to the current target (single-hop guarantee).
func (f *Forwarding) RedirectTo(newTarget RowID) {
	f.target = newTarget
}

// BackPointer returns the RowID that a forwarding target payload must store to preserve the
// single-hop invariant: always the original redirect slot A, never an intermediate target.
func (f *Forwarding) BackPointer() RowID {
	return f.source
}

// EncodeRedirect writes the RowIDSize target RowID into a redirect slot A payload.
func EncodeRedirect(dst []byte, target RowID) error {
	return target.Encode(dst)
}

// EncodeBackPointer writes the 6-byte back-pointer (uint32 Page ID + uint16 Slot Index)
// to the original redirect slot A into dst.
func EncodeBackPointer(dst []byte, source RowID) error {
	return source.EncodeBackPointer(dst)
}
