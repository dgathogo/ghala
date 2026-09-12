package page

import (
	"encoding/binary"
	"errors"
	"testing"
)

func TestRowID_BitLayout(t *testing.T) {
	tests := []struct {
		name      string
		pageID    ID
		slotIndex uint16
		flags     uint16
	}{
		{
			name:      "zero rowid",
			pageID:    0,
			slotIndex: 0,
			flags:     0,
		},
		{
			name:      "page 1 slot 0",
			pageID:    1,
			slotIndex: 0,
			flags:     0,
		},
		{
			name:      "typical page and slot",
			pageID:    42,
			slotIndex: 15,
			flags:     0,
		},
		{
			name:      "with flags",
			pageID:    100,
			slotIndex: 7,
			flags:     0x0002, // Forwarded Redirect flag
		},
		{
			name:      "max values",
			pageID:    ID(0xFFFFFFFF),
			slotIndex: 0xFFFF,
			flags:     0xFFFF,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRowIDWithFlags(tc.pageID, tc.slotIndex, tc.flags)

			if r.PageID() != tc.pageID {
				t.Errorf("PageID mismatch: expected %d, got %d", tc.pageID, r.PageID())
			}
			if r.SlotIndex() != tc.slotIndex {
				t.Errorf("SlotIndex mismatch: expected %d, got %d", tc.slotIndex, r.SlotIndex())
			}
			if r.Flags() != tc.flags {
				t.Errorf("Flags mismatch: expected 0x%04X, got 0x%04X", tc.flags, r.Flags())
			}

			// Validate explicit bit positions according to SPEC.md:
			// Bits 32-63: Page ID
			// Bits 16-31: Slot Index
			// Bits 0-15: Reserved / Flags
			val := r.Uint64()
			expectedVal := (uint64(tc.pageID) << 32) | (uint64(tc.slotIndex) << 16) | uint64(tc.flags)
			if val != expectedVal {
				t.Errorf("Uint64 bit representation mismatch: expected 0x%016X, got 0x%016X", expectedVal, val)
			}
		})
	}
}

func TestRowID_DefaultNewRowID(t *testing.T) {
	r := NewRowID(10, 5)
	if r.PageID() != 10 {
		t.Errorf("expected page ID 10, got %d", r.PageID())
	}
	if r.SlotIndex() != 5 {
		t.Errorf("expected slot index 5, got %d", r.SlotIndex())
	}
	if r.Flags() != 0 {
		t.Errorf("expected default flags 0, got 0x%04X", r.Flags())
	}
	if r.IsZero() {
		t.Error("expected non-zero RowID")
	}

	var zero RowID
	if !zero.IsZero() {
		t.Error("expected zero RowID to report IsZero = true")
	}
}

func TestRowID_LittleEndianSerialization(t *testing.T) {
	pageID := ID(0x12345678)
	slotIndex := uint16(0x9ABC)
	flags := uint16(0xDEF0)

	r := NewRowIDWithFlags(pageID, slotIndex, flags)

	buf := make([]byte, RowIDSize)
	if err := r.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Verify Little-Endian bytes:
	// Bytes 0-1: Flags (bits 0-15) -> 0xF0, 0xDE
	// Bytes 2-3: SlotIndex (bits 16-31) -> 0xBC, 0x9A
	// Bytes 4-7: PageID (bits 32-63) -> 0x78, 0x56, 0x34, 0x12
	expectedBytes := []byte{0xF0, 0xDE, 0xBC, 0x9A, 0x78, 0x56, 0x34, 0x12}
	for i, b := range expectedBytes {
		if buf[i] != b {
			t.Errorf("byte %d mismatch: expected 0x%02X, got 0x%02X", i, b, buf[i])
		}
	}

	rawLE := binary.LittleEndian.Uint64(buf)
	if rawLE != r.Uint64() {
		t.Errorf("raw LittleEndian uint64 mismatch: expected 0x%016X, got 0x%016X", r.Uint64(), rawLE)
	}

	// Decode round trip
	var decoded RowID
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded != r {
		t.Errorf("decoded RowID mismatch: expected %v, got %v", r, decoded)
	}

	// Helper DecodeRowID
	decoded2, err := DecodeRowID(buf)
	if err != nil {
		t.Fatalf("DecodeRowID failed: %v", err)
	}
	if decoded2 != r {
		t.Errorf("DecodeRowID mismatch: expected %v, got %v", r, decoded2)
	}
}

func TestRowID_BackPointer6Byte(t *testing.T) {
	// 6-byte back-pointer used in forwarding target payloads (SPEC.md Section 2):
	// uint32 page_id (4 bytes) + uint16 slot_index (2 bytes) = 6 bytes Little-Endian
	pageID := ID(12345)
	slotIndex := uint16(88)

	r := NewRowID(pageID, slotIndex)

	buf := make([]byte, BackPointerSize)
	if err := r.EncodeBackPointer(buf); err != nil {
		t.Fatalf("EncodeBackPointer failed: %v", err)
	}

	// Check Little-Endian bytes
	decodedPageID := ID(binary.LittleEndian.Uint32(buf[0:4]))
	decodedSlotIndex := binary.LittleEndian.Uint16(buf[4:6])

	if decodedPageID != pageID {
		t.Errorf("decoded back pointer page ID mismatch: expected %d, got %d", pageID, decodedPageID)
	}
	if decodedSlotIndex != slotIndex {
		t.Errorf("decoded back pointer slot index mismatch: expected %d, got %d", slotIndex, decodedSlotIndex)
	}

	// Decode back-pointer helper
	decoded, err := DecodeBackPointer(buf)
	if err != nil {
		t.Fatalf("DecodeBackPointer failed: %v", err)
	}
	if decoded.PageID() != pageID || decoded.SlotIndex() != slotIndex {
		t.Errorf("DecodeBackPointer mismatch: expected (%d, %d), got (%d, %d)",
			pageID, slotIndex, decoded.PageID(), decoded.SlotIndex())
	}
}

func TestRowID_Errors(t *testing.T) {
	r := NewRowID(1, 1)

	shortBuf := make([]byte, RowIDSize-1)
	if err := r.Encode(shortBuf); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short encode, got %v", err)
	}

	var decoded RowID
	if err := decoded.Decode(shortBuf); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short decode, got %v", err)
	}

	if _, err := DecodeRowID(shortBuf); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on DecodeRowID short, got %v", err)
	}

	shortBackBuf := make([]byte, BackPointerSize-1)
	if err := r.EncodeBackPointer(shortBackBuf); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short EncodeBackPointer, got %v", err)
	}

	if _, err := DecodeBackPointer(shortBackBuf); !errors.Is(err, ErrInvalidRowIDSize) {
		t.Errorf("expected ErrInvalidRowIDSize on short DecodeBackPointer, got %v", err)
	}
}

func TestRowID_String(t *testing.T) {
	r := NewRowID(42, 7)
	str := r.String()
	expected := "RowID(42:7)"
	if str != expected {
		t.Errorf("String mismatch: expected %q, got %q", expected, str)
	}
}
