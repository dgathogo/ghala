package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract tests for explicit enum members in the catalog:
//
//   - An enum is a list of members, each carrying a name and an explicit
//     16-bit value. Declaration order is preserved and is the identity of the
//     physical value index until the row encoding switches to member values.
//   - Duplicate member names and duplicate member values are rejected: a
//     label must map to exactly one encoded value and vice versa.
//   - Positional registration (a bare value list) assigns values 0..n-1,
//     indistinguishable from an explicit declaration of the same.
//   - The persisted catalog round-trips explicit members losslessly across a
//     file reload, including non-contiguous and negative values.

func TestEnumType_ExplicitMembersRoundTrip(t *testing.T) {
	c := NewCatalog()
	et, err := c.AddEnumTypeWithMembers("grade", []EnumMember{
		{Name: "A", Value: 10},
		{Name: "B", Value: -1},
		{Name: "C", Value: 32767},
		{Name: "D", Value: -32768},
	})
	if err != nil {
		t.Fatalf("AddEnumTypeWithMembers: %v", err)
	}

	want := []EnumMember{
		{Name: "A", Value: 10},
		{Name: "B", Value: -1},
		{Name: "C", Value: 32767},
		{Name: "D", Value: -32768},
	}
	if len(et.Members) != len(want) {
		t.Fatalf("member count = %d, want %d", len(et.Members), len(want))
	}
	for i, m := range want {
		if et.Members[i] != m {
			t.Fatalf("member %d = %+v, want %+v", i, et.Members[i], m)
		}
	}

	got := et.Values()
	wantNames := []string{"A", "B", "C", "D"}
	for i := range wantNames {
		if got[i] != wantNames[i] {
			t.Fatalf("Values()[%d] = %q, want %q", i, got[i], wantNames[i])
		}
	}

	// The physical value index remains the declaration ordinal: the first
	// member is index 0 even though its declared value is 10.
	idx, err := c.EnumValueIndex(et.TypeID, "A")
	if err != nil || idx != 0 {
		t.Fatalf("EnumValueIndex(A) = %d, %v; want 0, nil", idx, err)
	}
	idx, err = c.EnumValueIndex(et.TypeID, "D")
	if err != nil || idx != 3 {
		t.Fatalf("EnumValueIndex(D) = %d, %v; want 3, nil", idx, err)
	}
	name, err := c.EnumValueByIndex(et.TypeID, 1)
	if err != nil || name != "B" {
		t.Fatalf("EnumValueByIndex(1) = %q, %v; want B, nil", name, err)
	}
}

func TestEnumType_MemberConflictsRejected(t *testing.T) {
	c := NewCatalog()
	if _, err := c.AddEnumTypeWithMembers("dup_name", []EnumMember{
		{Name: "a", Value: 0}, {Name: "a", Value: 1},
	}); !errors.Is(err, ErrEnumMemberNameDuplicate) {
		t.Fatalf("duplicate member name = %v, want ErrEnumMemberNameDuplicate", err)
	}
	if _, err := c.AddEnumTypeWithMembers("dup_value", []EnumMember{
		{Name: "a", Value: 5}, {Name: "b", Value: 5},
	}); !errors.Is(err, ErrEnumMemberValueDuplicate) {
		t.Fatalf("duplicate member value = %v, want ErrEnumMemberValueDuplicate", err)
	}
	if _, err := c.AddEnumTypeWithMembers("empty", nil); !errors.Is(err, ErrEmptyEnumType) {
		t.Fatalf("empty members = %v, want ErrEmptyEnumType", err)
	}
}

func TestEnumType_PositionalDefaultsAssignSequentialValues(t *testing.T) {
	c := NewCatalog()
	et, err := c.AddEnumType("status", []string{"active", "inactive", "pending"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}
	for i, want := range []int16{0, 1, 2} {
		if et.Members[i].Value != want {
			t.Fatalf("positional member %d value = %d, want %d", i, et.Members[i].Value, want)
		}
		if et.Members[i].Name != []string{"active", "inactive", "pending"}[i] {
			t.Fatalf("positional member %d name = %q", i, et.Members[i].Name)
		}
	}
}

func TestEnumType_ExplicitMembersPersistAcrossReload(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "member_enum.db")
	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager: %v", err)
	}
	defer fm.Close()

	c := NewCatalog()
	et, err := c.AddEnumTypeWithMembers("tier", []EnumMember{
		{Name: "bronze", Value: 3},
		{Name: "silver", Value: -2},
		{Name: "gold", Value: 300},
	})
	if err != nil {
		t.Fatalf("AddEnumTypeWithMembers: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	got, ok := loaded.GetEnumTypeByID(et.TypeID)
	if !ok {
		t.Fatal("enum missing after reload")
	}
	want := []EnumMember{
		{Name: "bronze", Value: 3},
		{Name: "silver", Value: -2},
		{Name: "gold", Value: 300},
	}
	if len(got.Members) != len(want) {
		t.Fatalf("reloaded member count = %d, want %d", len(got.Members), len(want))
	}
	for i, m := range want {
		if got.Members[i] != m {
			t.Fatalf("reloaded member %d = %+v, want %+v", i, got.Members[i], m)
		}
	}

	// The watermark must still advance without collision after reload.
	if _, err := loaded.AddEnumType("fresh", []string{"x"}); err != nil {
		t.Fatalf("AddEnumType after reload: %v", err)
	}
}
