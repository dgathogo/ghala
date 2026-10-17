package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests in this file validate the following requirements:
//
// "ENUM | Uint16 TypeID + int16 member value | References a user-defined enum
//  definition via the sys_enums table. Each member carries an explicit,
//  user-declared 16-bit value; values need not be contiguous and may be
//  negative. The enum's unified registry identity is its TypeID; declaration
//  order is retained for display and positional convenience only."
//
// And the NULL handling rule:
// "ENUM NULL Handling: a NULL enum column is owned by the row's null bitmap;
//  no in-payload sentinel value exists, so every declared 16-bit member value
//  (including the boundaries) is representable."

func TestEnumType_RegistrationAndLookup(t *testing.T) {
	c := NewCatalog()

	enum, err := c.AddEnumType("color", []string{"red", "green", "blue"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	if enum == nil || enum.Name != "color" || len(enum.Values()) != 3 {
		t.Fatalf("invalid enum type returned: %+v", enum)
	}
	if enum.TypeID < encoding.FirstUserTypeID {
		t.Errorf(
			"enum encoding.TypeID %d below user watermark %d",
			enum.TypeID,
			encoding.FirstUserTypeID,
		)
	}

	// Lookup by name
	found, ok := c.GetEnumTypeByName("color")
	if !ok || found.TypeID != enum.TypeID {
		t.Errorf("GetEnumTypeByName failed: %+v", found)
	}

	// Lookup by ID
	foundByID, ok := c.GetEnumTypeByID(enum.TypeID)
	if !ok || foundByID.Name != "color" {
		t.Errorf("GetEnumTypeByID failed: %+v", foundByID)
	}

	// Duplicate registration error (unified type namespace)
	if _, err := c.AddEnumType("color", []string{"cyan"}); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("expected ErrTypeAlreadyExists, got %v", err)
	}

	// Empty values error
	if _, err := c.AddEnumType("empty_enum", nil); !errors.Is(err, ErrEmptyEnumType) {
		t.Errorf("expected ErrEmptyEnumType, got %v", err)
	}

	// Too many values error (exceeds uint16 sentinel space)
	tooMany := make([]string, maxEnumMembers+1) // one beyond the catalog bound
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
	idx, err := c.EnumValueIndex(enum.TypeID, "active")
	if err != nil || idx != 0 {
		t.Errorf("EnumValueIndex(active) = %d, %v; expected 0, nil", idx, err)
	}
	idx, err = c.EnumValueIndex(enum.TypeID, "pending")
	if err != nil || idx != 2 {
		t.Errorf("EnumValueIndex(pending) = %d, %v; expected 2, nil", idx, err)
	}

	// Unknown value
	if _, err := c.EnumValueIndex(enum.TypeID, "unknown"); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("expected ErrEnumValueNotFound, got %v", err)
	}

	// Unknown enum ID
	if _, err := c.EnumValueIndex(9999, "active"); !errors.Is(err, ErrEnumTypeNotFound) {
		t.Errorf("expected ErrEnumTypeNotFound, got %v", err)
	}

	// Index -> Value
	val, err := c.EnumValueByIndex(enum.TypeID, 1)
	if err != nil || val != "inactive" {
		t.Errorf("EnumValueByIndex(1) = %q, %v; expected inactive, nil", val, err)
	}

	// Out of bounds index
	if _, err := c.EnumValueByIndex(enum.TypeID, 3); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("expected ErrEnumValueNotFound for out-of-bounds index, got %v", err)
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

	// Save to disk (SysEnumsPageID sys_enums populated)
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
	if day.Name != "day" || len(day.Values()) != 5 {
		t.Errorf("unexpected loaded day enum: %+v", day)
	}
	for i, expected := range []string{"mon", "tue", "wed", "thu", "fri"} {
		if day.Values()[i] != expected {
			t.Errorf("Values[%d] = %q, expected %q", i, day.Values()[i], expected)
		}
	}

	// Verify watermark monotonicity across reload: new enum must not collide
	second, err := loaded.AddEnumType("month", []string{"jan", "feb"})
	if err != nil {
		t.Fatalf("AddEnumType month failed: %v", err)
	}
	if second.TypeID <= day.TypeID {
		t.Errorf(
			"new encoding.TypeID %d must be > day encoding.TypeID %d",
			second.TypeID,
			day.TypeID,
		)
	}
}
