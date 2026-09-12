package page

import (
	"errors"
	"testing"
)

func TestRowFlags_Predicates(t *testing.T) {
	tests := []struct {
		name   string
		flags  RowFlags
		live   bool
		redir  bool
		target bool
	}{
		{name: "zero flags", flags: 0, live: false, redir: false, target: false},
		{name: "live only", flags: FlagLive, live: true, redir: false, target: false},
		{name: "redirect only", flags: FlagForwardedRedirect, live: false, redir: true, target: false},
		{name: "target only", flags: FlagForwardingTarget, live: false, redir: false, target: true},
		{name: "live + redirect", flags: FlagLive | FlagForwardedRedirect, live: true, redir: true, target: false},
		{name: "live + target", flags: FlagLive | FlagForwardingTarget, live: true, redir: false, target: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.flags.IsLive() != tc.live {
				t.Errorf("IsLive = %v, expected %v", tc.flags.IsLive(), tc.live)
			}
			if tc.flags.IsForwardedRedirect() != tc.redir {
				t.Errorf("IsForwardedRedirect = %v, expected %v", tc.flags.IsForwardedRedirect(), tc.redir)
			}
			if tc.flags.IsForwardingTarget() != tc.target {
				t.Errorf("IsForwardingTarget = %v, expected %v", tc.flags.IsForwardingTarget(), tc.target)
			}
		})
	}
}

func TestRowFlags_SetClear(t *testing.T) {
	var f RowFlags

	f = f.Set(FlagLive)
	if !f.IsLive() {
		t.Error("expected live flag set")
	}

	f = f.Set(FlagForwardingTarget)
	if !f.IsForwardingTarget() {
		t.Error("expected forwarding target flag set")
	}

	f = f.Clear(FlagLive)
	if f.IsLive() {
		t.Error("expected live flag cleared")
	}
	if !f.IsForwardingTarget() {
		t.Error("forwarding target flag should remain set")
	}
}

func TestComputeHeaderOffsets(t *testing.T) {
	tests := []struct {
		name         string
		flags        RowFlags
		leafFields   int
		varCount     int
		nullOffset   int
		varEndOffset int
	}{
		{
			name:         "normal row, 8 leaf fields",
			flags:        FlagLive,
			leafFields:   8,
			varCount:     2,
			nullOffset:   1,
			varEndOffset: 2, // 1 + ceil(8/8)
		},
		{
			name:         "normal row, 9 leaf fields",
			flags:        FlagLive,
			leafFields:   9,
			varCount:     2,
			nullOffset:   1,
			varEndOffset: 3, // 1 + ceil(9/8)
		},
		{
			name:         "forwarding target, 8 leaf fields",
			flags:        FlagForwardingTarget,
			leafFields:   8,
			varCount:     2,
			nullOffset:   7, // 1 flag + 6 back-pointer bytes
			varEndOffset: 8, // 7 + ceil(8/8)
		},
		{
			name:         "forwarding target, 9 leaf fields",
			flags:        FlagForwardingTarget,
			leafFields:   9,
			varCount:     2,
			nullOffset:   7,
			varEndOffset: 9, // 7 + ceil(9/8)
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			off := ComputeHeaderOffsets(tc.flags, tc.leafFields, tc.varCount)
			if off.NullBitmapOffset != tc.nullOffset {
				t.Errorf("NullBitmapOffset = %d, expected %d", off.NullBitmapOffset, tc.nullOffset)
			}
			if off.VarEndOffsetOffset != tc.varEndOffset {
				t.Errorf("VarEndOffsetOffset = %d, expected %d", off.VarEndOffsetOffset, tc.varEndOffset)
			}
		})
	}
}

func TestForwarding_SingleHopInvariant(t *testing.T) {
	// Original redirect slot A
	sourceA := NewRowID(1, 0)
	// Initial target slot B
	targetB := NewRowID(2, 5)

	f := NewForwarding(sourceA, targetB)

	if f.Source() != sourceA {
		t.Errorf("Source = %v, expected %v", f.Source(), sourceA)
	}
	if f.Target() != targetB {
		t.Errorf("Target = %v, expected %v", f.Target(), targetB)
	}

	// Back-pointer of target B must reference original source A
	if f.BackPointer() != sourceA {
		t.Errorf("BackPointer = %v, expected original source %v", f.BackPointer(), sourceA)
	}

	// Target B expands and moves to C. The redirect must update to point directly to C.
	targetC := NewRowID(3, 9)
	f.RedirectTo(targetC)

	if f.Target() != targetC {
		t.Errorf("Target after RedirectTo = %v, expected %v", f.Target(), targetC)
	}
	if f.Source() != sourceA {
		t.Errorf("Source must remain original slot A, got %v", f.Source())
	}

	// Foot gun mitigation: C's back-pointer must reference original slot A, NOT B.
	if f.BackPointer() != sourceA {
		t.Errorf("BackPointer after redirect must reference original A (%v), got %v", sourceA, f.BackPointer())
	}

	// Further expansion C -> D: back-pointer still references original A.
	targetD := NewRowID(4, 12)
	f.RedirectTo(targetD)
	if f.BackPointer() != sourceA {
		t.Errorf("BackPointer after C->D must still reference original A, got %v", f.BackPointer())
	}
}

func TestForwarding_EncodeRedirect(t *testing.T) {
	target := NewRowID(7, 3)
	buf := make([]byte, RowIDSize)

	if err := EncodeRedirect(buf, target); err != nil {
		t.Fatalf("EncodeRedirect failed: %v", err)
	}

	decoded, err := DecodeRowID(buf)
	if err != nil {
		t.Fatalf("DecodeRowID failed: %v", err)
	}
	if decoded != target {
		t.Errorf("decoded redirect = %v, expected %v", decoded, target)
	}

	// Short buffer error
	shortBuf := make([]byte, RowIDSize-1)
	if err := EncodeRedirect(shortBuf, target); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short encode, got %v", err)
	}
}

func TestForwarding_EncodeBackPointer(t *testing.T) {
	source := NewRowID(1, 0)
	buf := make([]byte, BackPointerSize)

	if err := EncodeBackPointer(buf, source); err != nil {
		t.Fatalf("EncodeBackPointer failed: %v", err)
	}

	decoded, err := DecodeBackPointer(buf)
	if err != nil {
		t.Fatalf("DecodeBackPointer failed: %v", err)
	}
	if decoded.PageID() != source.PageID() || decoded.SlotIndex() != source.SlotIndex() {
		t.Errorf("decoded back-pointer = (%d,%d), expected (%d,%d)",
			decoded.PageID(), decoded.SlotIndex(), source.PageID(), source.SlotIndex())
	}

	// Short buffer error
	shortBuf := make([]byte, BackPointerSize-1)
	if err := EncodeBackPointer(shortBuf, source); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short encode, got %v", err)
	}
}
