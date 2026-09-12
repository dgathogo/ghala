package page

import (
	"errors"
	"testing"
)

func TestValidateRowSize(t *testing.T) {
	tests := []struct {
		name      string
		size      int
		wantError bool
	}{
		{name: "zero size", size: 0, wantError: false},
		{name: "one byte", size: 1, wantError: false},
		{name: "typical row", size: 100, wantError: false},
		{name: "max payload size", size: MaxPayloadSize, wantError: true},
		{name: "exact max row boundary", size: MaxRowSize, wantError: false},
		{name: "one over max row", size: MaxRowSize + 1, wantError: true},
		{name: "page size", size: PageSize, wantError: true},
		{name: "negative size", size: -1, wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRowSize(tc.size)
			if tc.wantError {
				if !errors.Is(err, ErrRowTooLarge) {
					t.Errorf("expected ErrRowTooLarge for size %d, got %v", tc.size, err)
				}
			} else {
				if err != nil {
					t.Errorf("expected no error for size %d, got %v", tc.size, err)
				}
			}
		})
	}
}

func TestValidateRowSize_Consistency(t *testing.T) {
	// MaxRowSize (8100) must be strictly less than MaxPayloadSize (8164)
	if MaxRowSize >= MaxPayloadSize {
		t.Fatalf("MaxRowSize (%d) must be less than MaxPayloadSize (%d)", MaxRowSize, MaxPayloadSize)
	}

	// A payload of MaxRowSize must be insertable into a fresh page
	sp := NewSlottedPage(PageTypeHeap)
	payload := make([]byte, MaxRowSize)
	slot, err := sp.Insert(payload)
	if err != nil {
		t.Fatalf("inserting MaxRowSize payload failed: %v", err)
	}
	if slot != 0 {
		t.Fatalf("expected slot 0, got %d", slot)
	}

	// ValidateRowSize must agree with Insert
	if err := ValidateRowSize(MaxRowSize); err != nil {
		t.Errorf("ValidateRowSize(MaxRowSize) = %v, expected nil", err)
	}
	if err := ValidateRowSize(MaxRowSize + 1); !errors.Is(err, ErrRowTooLarge) {
		t.Errorf("ValidateRowSize(MaxRowSize+1) = %v, expected ErrRowTooLarge", err)
	}
}

func TestValidateRowSize_UpdateBoundary(t *testing.T) {
	sp := NewSlottedPage(PageTypeHeap)

	// Insert a small row, then update to exactly MaxRowSize
	slot, err := sp.Insert([]byte("small row"))
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	exactMax := make([]byte, MaxRowSize)
	if err := sp.Update(slot, exactMax); err != nil {
		t.Fatalf("update to MaxRowSize failed: %v", err)
	}

	// Update to MaxRowSize+1 must fail
	over := make([]byte, MaxRowSize+1)
	if err := sp.Update(slot, over); !errors.Is(err, ErrRowTooLarge) {
		t.Fatalf("expected ErrRowTooLarge on oversized update, got %v", err)
	}
}

func TestValidateRowSize_OverflowChainsExcluded(t *testing.T) {
	// Overflow chain pages are excluded from MVP: a single payload over 8100 bytes
	// is rejected outright rather than split across pages.
	sp := NewSlottedPage(PageTypeHeap)

	over := make([]byte, MaxRowSize+1)
	if _, err := sp.Insert(over); !errors.Is(err, ErrRowTooLarge) {
		t.Fatalf("expected ErrRowTooLarge, got %v", err)
	}

	// The page must remain untouched after a rejected insert
	if sp.SlotCount() != 0 {
		t.Errorf("expected slot count 0 after rejected insert, got %d", sp.SlotCount())
	}
	if sp.FreeSpacePointer() != PageSize {
		t.Errorf("expected free space pointer %d after rejected insert, got %d", PageSize, sp.FreeSpacePointer())
	}
}
