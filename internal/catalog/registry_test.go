package catalog

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for the unified type registry.
//
// Semantics under test:
//   - One TypeID space: base types reserved, user types from watermark >= encoding.FirstUserTypeID.
//   - Enums and composites share one case-folded type namespace.
//   - Base type names are reserved and cannot be shadowed.
//   - TypeIDs are never reused; dropped types become tombstones.
//   - Composite field validation: count, unique folded names, known references, depth <= MaxCompositeDepth.

func TestRegistry_BaseTypesReserved(t *testing.T) {
	c := NewCatalog()

	baseTypes := []struct {
		name string
		id   encoding.TypeID
	}{
		{"int64", encoding.TypeInt},
		{"bool", encoding.TypeBoolean},
		{"float64", encoding.TypeDouble},
		{"uuid", encoding.TypeUUID},
		{"timestamptz", encoding.TypeTimestampTZ},
		{"decimal", encoding.TypeDecimal},
		{"varchar", encoding.TypeVarchar},
		{"blob", encoding.TypeBlob},
		{"jsonb", encoding.TypeJSONB},
	}
	for _, tc := range baseTypes {
		desc, ok := c.LookupTypeByName(tc.name)
		if !ok {
			t.Fatalf("base type %q not registered", tc.name)
		}
		if desc.Kind != TypeKindBase || desc.TypeID != tc.id {
			t.Errorf("base type %q: got kind=%d id=%d, want kind=%d id=%d",
				tc.name, desc.Kind, desc.TypeID, TypeKindBase, tc.id)
		}
	}

	// Base names must not be shadowable by user types.
	if _, err := c.AddEnumType("int64", []string{"a"}); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("enum shadowing base name: expected ErrTypeAlreadyExists, got %v", err)
	}
	if _, err := c.AddCompositeType("int64", []ColumnDef{
		{Name: "x", TypeID: encoding.TypeInt},
	}); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("composite shadowing base name: expected ErrTypeAlreadyExists, got %v", err)
	}

	// The first user type must start exactly at the watermark.
	e, err := c.AddEnumType("mood", []string{"happy"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	if e.TypeID != encoding.FirstUserTypeID {
		t.Errorf("first user encoding.TypeID = %d, want %d", e.TypeID, encoding.FirstUserTypeID)
	}
}

func TestRegistry_EnumRegistrationAndCaseFolding(t *testing.T) {
	c := NewCatalog()

	e, err := c.AddEnumType("UserRole", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	if e.TypeID < encoding.FirstUserTypeID {
		t.Fatalf(
			"enum encoding.TypeID %d below user watermark %d",
			e.TypeID,
			encoding.FirstUserTypeID,
		)
	}
	if e.Name != "userrole" {
		t.Errorf("stored name must be case-folded, got %q", e.Name)
	}
	if len(e.Values()) != 2 || e.Values()[0] != "admin" {
		t.Errorf("values not preserved: %v", e.Values())
	}

	// Folded lookups by name and by ID.
	if _, ok := c.LookupTypeByName("userrole"); !ok {
		t.Error("LookupTypeByName(userrole) failed")
	}
	if _, ok := c.GetEnumTypeByName("USERROLE"); !ok {
		t.Error("GetEnumTypeByName must fold the query name")
	}
	desc, ok := c.LookupTypeByID(e.TypeID)
	if !ok || desc.Kind != TypeKindEnum || desc.Enum != e {
		t.Errorf("LookupTypeByID: ok=%v desc=%+v", ok, desc)
	}

	// Duplicate registration, any case.
	if _, err := c.AddEnumType("USERROLE", []string{"x"}); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("expected ErrTypeAlreadyExists, got %v", err)
	}

	// Cross-kind namespace collision.
	if _, err := c.AddCompositeType("userrole", []ColumnDef{
		{Name: "x", TypeID: encoding.TypeInt},
	}); !errors.Is(err, ErrTypeAlreadyExists) {
		t.Errorf("cross-kind collision: expected ErrTypeAlreadyExists, got %v", err)
	}

	// An enum must not be visible as a composite and vice versa.
	if _, ok := c.GetCompositeTypeByName("userrole"); ok {
		t.Error("enum leaked into composite namespace")
	}
	comp, err := c.AddCompositeType("addr", []ColumnDef{{Name: "zip", TypeID: encoding.TypeInt}})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	if _, ok := c.GetEnumTypeByID(comp.TypeID); ok {
		t.Error("composite ID resolved as enum")
	}
	if _, ok := c.GetCompositeTypeByName("userrole"); ok {
		t.Error("enum name resolved as composite")
	}
}

func TestRegistry_CompositeRegistration(t *testing.T) {
	c := NewCatalog()

	role, err := c.AddEnumType("role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	inner, err := c.AddCompositeType("inner", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "role", TypeID: role.TypeID, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(inner) failed: %v", err)
	}
	if inner.Depth != 1 {
		t.Errorf("flat composite depth = %d, want 1", inner.Depth)
	}

	outer, err := c.AddCompositeType("outer", []ColumnDef{
		{Name: "inner", TypeID: inner.TypeID, IsNullable: false},
		{Name: "n", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(outer) failed: %v", err)
	}
	if outer.Depth != 2 {
		t.Errorf("nested composite depth = %d, want 2", outer.Depth)
	}

	// Nullability flags must be preserved on fields (NotNull mapping).
	if inner.Fields[0].NotNull != false || inner.Fields[1].NotNull != true {
		t.Errorf("field nullability not preserved: %+v", inner.Fields)
	}
}

func TestRegistry_CompositeFieldValidation(t *testing.T) {
	c := NewCatalog()

	if _, err := c.AddCompositeType("empty", nil); !errors.Is(err, ErrEmptyCompositeType) {
		t.Errorf("empty fields: expected ErrEmptyCompositeType, got %v", err)
	}

	dup := []ColumnDef{
		{Name: "Zip", TypeID: encoding.TypeInt},
		{Name: "zip", TypeID: encoding.TypeInt},
	}
	if _, err := c.AddCompositeType("dupfields", dup); !errors.Is(err, ErrDuplicateFieldName) {
		t.Errorf("duplicate folded field names: expected ErrDuplicateFieldName, got %v", err)
	}

	tooMany := make([]ColumnDef, MaxTypeFieldsPerType+1)
	for i := range tooMany {
		tooMany[i] = ColumnDef{Name: "f", TypeID: encoding.TypeInt}
	}
	// Note: duplicated folded names would trip first; use distinct names.
	for i := range tooMany {
		tooMany[i] = ColumnDef{
			Name:   "f" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			TypeID: encoding.TypeInt,
		}
	}
	if _, err := c.AddCompositeType("wide", tooMany); !errors.Is(err, ErrTooManyTypeFields) {
		t.Errorf(">256 fields: expected ErrTooManyTypeFields, got %v", err)
	}

	if _, err := c.AddCompositeType("badref", []ColumnDef{
		{Name: "x", TypeID: encoding.TypeID(9999)},
	}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("unknown field reference: expected ErrUnknownType, got %v", err)
	}

	// The internal physical tags (TypeEnum, TypeComposite) are not valid field types.
	if _, err := c.AddCompositeType("tagref", []ColumnDef{
		{Name: "x", TypeID: encoding.TypeEnum},
	}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("reserved tag reference: expected ErrUnknownType, got %v", err)
	}
}

func TestRegistry_CompositeDepthLimit(t *testing.T) {
	c := NewCatalog()

	prev, err := c.AddCompositeType("level1", []ColumnDef{{Name: "v", TypeID: encoding.TypeInt}})
	if err != nil {
		t.Fatalf("level1 failed: %v", err)
	}
	for i := 2; i <= MaxCompositeDepth; i++ {
		name := "level" + string(rune('0'+i))
		prev, err = c.AddCompositeType(name, []ColumnDef{{Name: "next", TypeID: prev.TypeID}})
		if err != nil {
			t.Fatalf("level%d failed: %v", i, err)
		}
		if prev.Depth != i {
			t.Fatalf("level%d depth = %d, want %d", i, prev.Depth, i)
		}
	}
	if _, err := c.AddCompositeType("level9", []ColumnDef{
		{Name: "next", TypeID: prev.TypeID},
	}); !errors.Is(err, ErrCompositeDepthExceeded) {
		t.Errorf("depth %d: expected ErrCompositeDepthExceeded, got %v", MaxCompositeDepth+1, err)
	}
}

func TestRegistry_TypeIDNeverReused(t *testing.T) {
	c := NewCatalog()

	first, err := c.AddEnumType("temp", []string{"a"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	if err := c.tombstoneType(first.TypeID); err != nil {
		t.Fatalf("tombstoneType failed: %v", err)
	}

	// Tombstoned type is invisible.
	if _, ok := c.LookupTypeByID(first.TypeID); ok {
		t.Error("tombstoned encoding.TypeID still resolves")
	}
	if _, ok := c.LookupTypeByName("temp"); ok {
		t.Error("tombstoned name still resolves")
	}
	if _, ok := c.GetEnumTypeByName("temp"); ok {
		t.Error("tombstoned enum still resolves via GetEnumTypeByName")
	}

	// The ID is never handed out again.
	second, err := c.AddEnumType("other", []string{"a"})
	if err != nil {
		t.Fatalf("AddEnumType after tombstone failed: %v", err)
	}
	if second.TypeID <= first.TypeID {
		t.Errorf("Type ID reused: new %d <= tombstoned %d", second.TypeID, first.TypeID)
	}

	// The name is free for re-registration, under a fresh ID.
	third, err := c.AddEnumType("temp", []string{"b"})
	if err != nil {
		t.Fatalf("re-register tombstoned name failed: %v", err)
	}
	if third.TypeID == first.TypeID {
		t.Errorf("re-registered name reused tombstoned ID %d", first.TypeID)
	}

	// Tombstoning an unknown or reserved ID fails.
	if err := c.tombstoneType(encoding.TypeID(4242)); !errors.Is(err, ErrTypeNotFound) {
		t.Errorf("tombstone unknown: expected ErrTypeNotFound, got %v", err)
	}
	if err := c.tombstoneType(encoding.TypeInt); !errors.Is(err, ErrTypeNotFound) {
		t.Errorf("tombstone base type: expected ErrTypeNotFound, got %v", err)
	}
}

func TestRegistry_TypeSpaceExhaustion(t *testing.T) {
	c := NewCatalog()

	c.mu.Lock()
	c.nextTypeID = int(MaxTypeID) + 1
	c.mu.Unlock()
	if _, err := c.AddEnumType("over", []string{"a"}); !errors.Is(err, ErrTypeSpaceExhausted) {
		t.Errorf("expected ErrTypeSpaceExhausted, got %v", err)
	}
	if _, err := c.AddCompositeType("over2", []ColumnDef{
		{Name: "x", TypeID: encoding.TypeInt},
	}); !errors.Is(err, ErrTypeSpaceExhausted) {
		t.Errorf("composite exhaustion: expected ErrTypeSpaceExhausted, got %v", err)
	}

	// The very last ID is still allocatable.
	c.mu.Lock()
	c.nextTypeID = int(MaxTypeID)
	c.mu.Unlock()
	e, err := c.AddEnumType("last", []string{"a"})
	if err != nil {
		t.Fatalf("allocating final encoding.TypeID failed: %v", err)
	}
	if e.TypeID != MaxTypeID {
		t.Errorf("final encoding.TypeID = %d, want %d", e.TypeID, MaxTypeID)
	}
}

func TestRegistry_WatermarkMonotonic(t *testing.T) {
	c := NewCatalog()

	prev := encoding.FirstUserTypeID - 1
	for i := range 16 {
		var id encoding.TypeID
		if i%2 == 0 {
			e, err := c.AddEnumType("e"+string(rune('a'+i)), []string{"v"})
			if err != nil {
				t.Fatalf("enum %d failed: %v", i, err)
			}
			id = e.TypeID
		} else {
			comp, err := c.AddCompositeType(
				"c"+string(rune('a'+i)),
				[]ColumnDef{{Name: "x", TypeID: encoding.TypeInt}},
			)
			if err != nil {
				t.Fatalf("composite %d failed: %v", i, err)
			}
			id = comp.TypeID
		}
		if id <= prev {
			t.Fatalf("non-monotonic TypeID: %d after %d", id, prev)
		}
		prev = id
	}
}

func TestRegistry_EnumHelpersUseTypeID(t *testing.T) {
	c := NewCatalog()

	e, err := c.AddEnumType("status", []string{"active", "inactive"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}

	idx, err := c.EnumValueIndex(e.TypeID, "inactive")
	if err != nil || idx != 1 {
		t.Errorf("EnumValueIndex = %d, %v; want 1, nil", idx, err)
	}
	val, err := c.EnumValueByIndex(e.TypeID, 0)
	if err != nil || val != "active" {
		t.Errorf("EnumValueByIndex = %q, %v; want active, nil", val, err)
	}
	if _, err := c.EnumValueByIndex(e.TypeID, 5); !errors.Is(err, ErrEnumValueNotFound) {
		t.Errorf("EnumValueByIndex(5): expected ErrEnumValueNotFound, got %v", err)
	}

	// Unknown IDs still report the enum-specific sentinel.
	if _, err := c.EnumValueIndex(40000, "active"); !errors.Is(err, ErrEnumTypeNotFound) {
		t.Errorf("unknown enum ID: expected ErrEnumTypeNotFound, got %v", err)
	}
}

func TestRegistry_EnumValueLimits(t *testing.T) {
	c := NewCatalog()

	if _, err := c.AddEnumType("e0", nil); !errors.Is(err, ErrEmptyEnumType) {
		t.Errorf("empty values: expected ErrEmptyEnumType, got %v", err)
	}

	tooMany := make([]string, maxEnumMembers+1)
	for i := range tooMany {
		tooMany[i] = "v"
	}
	if _, err := c.AddEnumType("e_huge", tooMany); !errors.Is(err, ErrEnumTooManyValues) {
		t.Errorf("too many values: expected ErrEnumTooManyValues, got %v", err)
	}
}
