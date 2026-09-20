package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests in this file validate the following requirements:
//
// "ENUM | Uint16 EnumID + Uint16 ValueIndex | References a user-defined enum definition
//  via sys_enums table. Enum values are stored as 16-bit indices into a global enum value array."
//
// And the NULL handling foot gun rule:
// "ENUM NULL Handling: ENUM values are stored as 16-bit indices. Mitigation: A NULL enum
//  column stores a sentinel index value (0xFFFF) distinct from the first enum value (index 0)."

func TestEnumType_RegistrationAndLookup(t *testing.T) {
	c := NewCatalog()

	enum, err := c.AddEnumType("color", []string{"red", "green", "blue"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	if enum == nil || enum.Name != "color" || len(enum.Values) != 3 {
		t.Fatalf("invalid enum type returned: %+v", enum)
	}
	if enum.EnumID == 0 {
		t.Errorf("EnumID must be non-zero")
	}

	// Lookup by name
	found, ok := c.GetEnumTypeByName("color")
	if !ok || found.EnumID != enum.EnumID {
		t.Errorf("GetEnumTypeByName failed: %+v", found)
	}

	// Lookup by ID
	foundByID, ok := c.GetEnumTypeByID(enum.EnumID)
	if !ok || foundByID.Name != "color" {
		t.Errorf("GetEnumTypeByID failed: %+v", foundByID)
	}

	// Duplicate registration error
	if _, err := c.AddEnumType("color", []string{"cyan"}); !errors.Is(err, ErrEnumAlreadyExists) {
		t.Errorf("expected ErrEnumAlreadyExists, got %v", err)
	}

	// Empty values error
	if _, err := c.AddEnumType("empty_enum", nil); !errors.Is(err, ErrEmptyEnumType) {
		t.Errorf("expected ErrEmptyEnumType, got %v", err)
	}

	// Too many values error (exceeds uint16 sentinel space)
	tooMany := make([]string, 0x10000) // 65536 values: sentinel 0xFFFF reserved for NULL
	for i := range tooMany {
		tooMany[i] = "v"
	}
	if _, err := c.AddEnumType("huge_enum", tooMany); !errors.Is(err, ErrEnumTooManyValues) {
		t.Errorf("expected ErrEnumTooManyValues, got %v", err)
	}
}

func TestEnumType_ValueIndexLookup(t *testing.T) {
	c := NewCatalog()

	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	// Value -> Index
	idx, err := c.EnumValueIndex(enum.EnumID, "active")
	if err != nil || idx != 0 {
		t.Errorf("EnumValueIndex(active) = %d, %v; expected 0, nil", idx, err)
	}
	idx, err = c.EnumValueIndex(enum.EnumID, "pending")
	if err != nil || idx != 2 {
		t.Errorf("EnumValueIndex(pending) = %d, %v; expected 2, nil", idx, err)
	}

	// Unknown value
	if _, err := c.EnumValueIndex(enum.EnumID, "unknown"); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("expected ErrEnumValueNotFound, got %v", err)
	}

	// Unknown enum ID
	if _, err := c.EnumValueIndex(9999, "active"); !errors.Is(err, ErrEnumTypeNotFound) {
		t.Errorf("expected ErrEnumTypeNotFound, got %v", err)
	}

	// Index -> Value
	val, err := c.EnumValueByIndex(enum.EnumID, 1)
	if err != nil || val != "inactive" {
		t.Errorf("EnumValueByIndex(1) = %q, %v; expected inactive, nil", val, err)
	}

	// Out of bounds index
	if _, err := c.EnumValueByIndex(enum.EnumID, 3); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("expected ErrEnumValueNotFound for out-of-bounds index, got %v", err)
	}
}

func TestEnumType_NullSentinel(t *testing.T) {
	c := NewCatalog()

	enum, _ := c.AddEnumType("mood", []string{"happy", "sad"})

	// NULL sentinel index 0xFFFF must be distinct from first value (index 0)
	if EnumNullSentinel != 0xFFFF {
		t.Fatalf("EnumNullSentinel = 0x%04X, expected 0xFFFF", EnumNullSentinel)
	}

	// Encode NULL enum
	buf := make([]byte, EnumSize)
	if err := EncodeEnum(buf, enum.EnumID, EnumNullSentinel); err != nil {
		t.Fatalf("EncodeEnum(NULL) failed: %v", err)
	}

	// Decode and verify NULL detection
	decodedEnumID, decodedIdx, err := DecodeEnum(buf)
	if err != nil {
		t.Fatalf("DecodeEnum failed: %v", err)
	}
	if decodedEnumID != enum.EnumID {
		t.Errorf("decoded EnumID = %d, expected %d", decodedEnumID, enum.EnumID)
	}
	if !IsEnumNull(decodedIdx) {
		t.Errorf("IsEnumNull(0xFFFF) must be true")
	}

	// First enum value (index 0) must NOT be detected as NULL
	if err := EncodeEnum(buf, enum.EnumID, 0); err != nil {
		t.Fatalf("EncodeEnum(0) failed: %v", err)
	}
	_, decodedIdx, err = DecodeEnum(buf)
	if err != nil {
		t.Fatalf("DecodeEnum failed: %v", err)
	}
	if IsEnumNull(decodedIdx) {
		t.Errorf("IsEnumNull(0) must be false")
	}
}

func TestEnumType_EncodeDecodeRoundTrip(t *testing.T) {
	c := NewCatalog()
	enum, _ := c.AddEnumType("priority", []string{"low", "medium", "high"})

	tests := []struct {
		name       string
		valueIndex uint16
	}{
		{"low", 0},
		{"medium", 1},
		{"high", 2},
		{"null sentinel", EnumNullSentinel},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, EnumSize)
			if err := EncodeEnum(buf, enum.EnumID, tc.valueIndex); err != nil {
				t.Fatalf("EncodeEnum failed: %v", err)
			}

			decodedEnumID, decodedIdx, err := DecodeEnum(buf)
			if err != nil {
				t.Fatalf("DecodeEnum failed: %v", err)
			}
			if decodedEnumID != enum.EnumID || decodedIdx != tc.valueIndex {
				t.Errorf("decoded (%d, %d), expected (%d, %d)", decodedEnumID, decodedIdx, enum.EnumID, tc.valueIndex)
			}
		})
	}
}

func TestEnumType_EncodeValidation(t *testing.T) {
	// Undersized destination
	for i := range EnumSize {
		small := make([]byte, i)
		if err := EncodeEnum(small, 1, 0); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("EncodeEnum size %d: expected ErrBufferTooSmall, got %v", i, err)
		}
		if _, _, err := DecodeEnum(small); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("DecodeEnum size %d: expected ErrBufferTooSmall, got %v", i, err)
		}
	}

	// Value index beyond enum's value count
	c := NewCatalog()
	enum, _ := c.AddEnumType("tiny", []string{"only"})
	if err := c.ValidateEnumIndex(enum.EnumID, 1); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("expected ErrEnumValueNotFound for index 1, got %v", err)
	}
	if err := c.ValidateEnumIndex(enum.EnumID, 0); err != nil {
		t.Errorf("ValidateEnumIndex(0) failed: %v", err)
	}
	// NULL sentinel is always valid
	if err := c.ValidateEnumIndex(enum.EnumID, EnumNullSentinel); err != nil {
		t.Errorf("ValidateEnumIndex(NULL sentinel) failed: %v", err)
	}
}

func TestEnumType_PersistenceSysEnums(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "enum_test.db")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	c := NewCatalog()
	_, err = c.AddEnumType("day", []string{"mon", "tue", "wed", "thu", "fri"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	// Save to disk (Page 6 sys_enums populated)
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Reload catalog from disk
	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	// Verify day enum is recovered
	day, ok := loaded.GetEnumTypeByName("day")
	if !ok {
		t.Fatalf("day enum type missing after LoadCatalog")
	}
	if day.Name != "day" || len(day.Values) != 5 {
		t.Errorf("unexpected loaded day enum: %+v", day)
	}
	for i, expected := range []string{"mon", "tue", "wed", "thu", "fri"} {
		if day.Values[i] != expected {
			t.Errorf("Values[%d] = %q, expected %q", i, day.Values[i], expected)
		}
	}

	// Verify nextEnumID monotonicity: new enum must not collide
	second, err := loaded.AddEnumType("month", []string{"jan", "feb"})
	if err != nil {
		t.Fatalf("AddEnumType month failed: %v", err)
	}
	if second.EnumID <= day.EnumID {
		t.Errorf("new EnumID %d must be > day EnumID %d", second.EnumID, day.EnumID)
	}
}
