package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// mustEncodeColumnRow encodes a logical column row, failing the test on error.
func mustEncodeColumnRow(t *testing.T, col ColumnSchema, name []byte) []byte {
	t.Helper()
	row, err := encodeSysColumnRowV2(make([]byte, 64), col, name)
	if err != nil {
		t.Fatalf("encodeSysColumnRowV2: %v", err)
	}
	return row
}

// Persistence v2 contract tests (catalog durability for the custom types
// redesign):
//   - Composite field identities (FieldID, not-null) survive save/reload.
//   - Physical leaf columns survive with identical IDs — column identity is
//     stable across restart, never name-derived.
//   - Primary/unique/not-null flags on logical columns are persisted.
//   - Dropped types persist as tombstones; TypeIDs are never reused, even
//     when the highest allocated IDs are tombstoned before a checkpoint.

func openV2TestDB(t *testing.T) (*storage.FileManager, string) {
	t.Helper()
	fm, err := storage.OpenFileManager(filepath.Join(t.TempDir(), "v2.db"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })
	return fm, ""
}

func TestPersistenceV2_CompositeFieldRoundTrip(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	original, err := c.AddCompositeType("address", []ColumnDef{
		{Name: "Street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	got, ok := loaded.GetCompositeTypeByName("address")
	if !ok {
		t.Fatal("composite missing after reload")
	}
	if got.TypeID != original.TypeID {
		t.Errorf("encoding.TypeID changed: %d -> %d", original.TypeID, got.TypeID)
	}
	if len(got.Fields) != 2 {
		t.Fatalf("field count changed: %d", len(got.Fields))
	}
	for i, want := range original.Fields {
		have := got.Fields[i]
		if have.ID != want.ID || have.Name != want.Name || have.TypeID != want.TypeID ||
			have.NotNull != want.NotNull {
			t.Errorf("field %d mismatch: have %+v, want %+v", i, have, want)
		}
	}
}

func TestPersistenceV2_LeafStabilityAcrossRestart(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	inner, err := c.AddCompositeType("inner", []ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(inner) failed: %v", err)
	}
	outer, err := c.AddCompositeType("outer", []ColumnDef{
		{Name: "inner", TypeID: inner.TypeID, IsNullable: true},
		{Name: "label", TypeID: encoding.TypeVarchar},
	})
	if err != nil {
		t.Fatalf("AddCompositeType(outer) failed: %v", err)
	}

	tbl, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "place", TypeID: outer.TypeID, IsNullable: true},
	})
	if err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	before, _ := c.GetLeavesByTableID(tbl.TableID)
	if len(before) != 3 {
		t.Fatalf("expected 3 leaves before save, got %d", len(before))
	}

	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	loadedTbl, ok := loaded.GetTableByName("users")
	if !ok {
		t.Fatal("users table missing after reload")
	}
	after, ok := loaded.GetLeavesByTableID(loadedTbl.TableID)
	if !ok || len(after) != 3 {
		t.Fatalf("expected 3 leaves after reload, got %d (ok=%v)", len(after), ok)
	}

	for i, want := range before {
		have := after[i]
		if have.ColumnID != want.ColumnID {
			t.Errorf("leaf %d ColumnID changed: %d -> %d", i, want.ColumnID, have.ColumnID)
		}
		if have.ParentColumnID != want.ParentColumnID {
			t.Errorf(
				"leaf %d ParentColumnID changed: %d -> %d",
				i,
				want.ParentColumnID,
				have.ParentColumnID,
			)
		}
		if have.LogicalName != want.LogicalName {
			t.Errorf("leaf %d LogicalName changed: %q -> %q", i, want.LogicalName, have.LogicalName)
		}
		if have.TypeID != want.TypeID || have.Nullable != want.Nullable {
			t.Errorf("leaf %d type/nullability changed: %+v vs %+v", i, have, want)
		}
		if have.PhysicalOrdinal != want.PhysicalOrdinal {
			t.Errorf(
				"leaf %d PhysicalOrdinal changed: %d -> %d",
				i,
				want.PhysicalOrdinal,
				have.PhysicalOrdinal,
			)
		}
		if len(have.FieldPath) != len(want.FieldPath) {
			t.Fatalf("leaf %d FieldPath changed: %v vs %v", i, have.FieldPath, want.FieldPath)
		}
		for j := range want.FieldPath {
			if have.FieldPath[j] != want.FieldPath[j] {
				t.Errorf(
					"leaf %d FieldPath[%d] changed: %d -> %d",
					i,
					j,
					want.FieldPath[j],
					have.FieldPath[j],
				)
			}
		}
	}
}

func TestPersistenceV2_ConstraintFlags(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	if _, err := c.AddTable("users", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false, IsPrimary: true, IsUnique: true, AutoIncrement: true},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: false, IsUnique: true},
		{Name: "bio", TypeID: encoding.TypeVarchar, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}
	tbl, ok := loaded.GetTableByName("users")
	if !ok {
		t.Fatal("users table missing after reload")
	}
	cols, _ := loaded.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 3 {
		t.Fatalf("expected 3 columns, got %d", len(cols))
	}

	if !cols[0].IsPrimary || !cols[0].IsUnique || cols[0].IsNullable || !cols[0].IsAutoIncrement {
		t.Errorf("id column flags wrong: %+v", cols[0])
	}
	if cols[1].IsPrimary || !cols[1].IsUnique || cols[1].IsNullable {
		t.Errorf("email column flags wrong: %+v", cols[1])
	}
	if cols[2].IsPrimary || cols[2].IsUnique || !cols[2].IsNullable {
		t.Errorf("bio column flags wrong: %+v", cols[2])
	}
}

// TestPersistenceV2_ColumnDefaults checks that a column default survives a
// save/reload for every supported literal type and for date.now.
func TestPersistenceV2_ColumnDefaults(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	if _, err := c.AddTable("favorites", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "added_at", TypeID: encoding.TypeTimestampTZ, Default: ColumnDefault{Kind: DefaultNow}},
		{Name: "reason", TypeID: encoding.TypeVarchar, Default: ColumnDefault{Kind: DefaultLiteral, Value: ""}},
		{Name: "count", TypeID: encoding.TypeInt, Default: ColumnDefault{Kind: DefaultLiteral, Value: int64(7)}},
		{Name: "ratio", TypeID: encoding.TypeDouble, Default: ColumnDefault{Kind: DefaultLiteral, Value: 1.5}},
		{Name: "active", TypeID: encoding.TypeBoolean, Default: ColumnDefault{Kind: DefaultLiteral, Value: true}},
		{Name: "note", TypeID: encoding.TypeVarchar, Default: ColumnDefault{Kind: DefaultLiteral, Value: nil}},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}
	tbl, ok := loaded.GetTableByName("favorites")
	if !ok {
		t.Fatal("favorites table missing after reload")
	}
	cols, _ := loaded.GetColumnsByTableID(tbl.TableID)
	want := []ColumnDefault{
		{},
		{Kind: DefaultNow},
		{Kind: DefaultLiteral, Value: ""},
		{Kind: DefaultLiteral, Value: int64(7)},
		{Kind: DefaultLiteral, Value: 1.5},
		{Kind: DefaultLiteral, Value: true},
		{Kind: DefaultLiteral, Value: nil},
	}
	if len(cols) != len(want) {
		t.Fatalf("got %d columns, want %d", len(cols), len(want))
	}
	for i := range want {
		if cols[i].Default.Kind != want[i].Kind || cols[i].Default.Value != want[i].Value {
			t.Errorf("column %d default = %+v, want %+v", i, cols[i].Default, want[i])
		}
	}
}

func TestPersistenceV2_ForeignKeys(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	if _, err := c.AddTable("playlists", 10, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
	}); err != nil {
		t.Fatalf("AddTable playlists: %v", err)
	}
	if _, err := c.AddTable("playlist_items", 11, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name: "playlist_id", TypeID: encoding.TypeInt,
			ForeignKey: &ForeignKey{RefTable: "playlists", RefColumn: "id", OnDelete: DeleteCascade},
		},
		{
			Name: "added_at", TypeID: encoding.TypeTimestampTZ,
			Default:    ColumnDefault{Kind: DefaultNow},
			ForeignKey: &ForeignKey{RefTable: "playlists", RefColumn: "id", OnDelete: DeleteSetNull},
		},
	}); err != nil {
		t.Fatalf("AddTable playlist_items: %v", err)
	}
	if err := c.Save(fm); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	tbl, ok := loaded.GetTableByName("playlist_items")
	if !ok {
		t.Fatal("playlist_items missing after reload")
	}
	cols, _ := loaded.GetColumnsByTableID(tbl.TableID)
	if cols[0].ForeignKey != nil {
		t.Errorf("id foreign key = %+v, want nil", cols[0].ForeignKey)
	}
	want := []*ForeignKey{
		{RefTable: "playlists", RefColumn: "id", OnDelete: DeleteCascade},
		{RefTable: "playlists", RefColumn: "id", OnDelete: DeleteSetNull},
	}
	for i, w := range want {
		got := cols[i+1].ForeignKey
		if got == nil || *got != *w {
			t.Errorf("column %d foreign key = %+v, want %+v", i+1, got, w)
		}
	}
	// The default and the foreign key coexist on one column row.
	if cols[2].Default.Kind != DefaultNow {
		t.Errorf("added_at default = %+v, want DefaultNow", cols[2].Default)
	}

	// The catalog reports the referencing foreign keys.
	refs := loaded.ForeignKeysReferencing("playlists")
	if len(refs) != 2 {
		t.Fatalf("ForeignKeysReferencing = %d, want 2", len(refs))
	}
	for _, r := range refs {
		if r.ChildTable != "playlist_items" || r.RefColumn != "id" {
			t.Errorf("unexpected ref: %+v", r)
		}
	}
}

func TestPersistenceV2_TombstonesAndWatermark(t *testing.T) {
	fm, _ := openV2TestDB(t)

	c := NewCatalog()
	e1, err := c.AddEnumType("e1", []string{"a"})
	if err != nil {
		t.Fatalf("AddEnumType e1 failed: %v", err)
	}
	e2, err := c.AddEnumType("e2", []string{"b"})
	if err != nil {
		t.Fatalf("AddEnumType e2 failed: %v", err)
	}
	// Tombstone everything, including the highest IDs: the watermark must
	// still advance past them after a restart.
	if err := c.tombstoneType(e1.TypeID); err != nil {
		t.Fatalf("tombstoneType e1 failed: %v", err)
	}
	if err := c.tombstoneType(e2.TypeID); err != nil {
		t.Fatalf("tombstoneType e2 failed: %v", err)
	}
	e3, err := c.AddEnumType("e3", []string{"c"})
	if err != nil {
		t.Fatalf("AddEnumType e3 failed: %v", err)
	}

	if err := c.Save(fm); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	// Tombstoned IDs are invisible and pinned.
	if _, ok := loaded.LookupTypeByID(e1.TypeID); ok {
		t.Error("tombstoned e1 visible after reload")
	}
	if _, ok := loaded.LookupTypeByID(e2.TypeID); ok {
		t.Error("tombstoned e2 visible after reload")
	}
	if len(loaded.tombstonedTypeIDs) != 2 {
		t.Errorf("expected 2 persisted tombstones, got %d", len(loaded.tombstonedTypeIDs))
	}
	if _, ok := loaded.tombstonedTypeIDs[e1.TypeID]; !ok {
		t.Errorf("tombstone for %d missing", e1.TypeID)
	}
	if _, ok := loaded.tombstonedTypeIDs[e2.TypeID]; !ok {
		t.Errorf("tombstone for %d missing", e2.TypeID)
	}

	// Surviving type is intact.
	if _, ok := loaded.LookupTypeByID(e3.TypeID); !ok {
		t.Error("surviving enum e3 lost after reload")
	}

	// New IDs continue after the historical maximum — no reuse.
	fresh, err := loaded.AddEnumType("fresh", []string{"d"})
	if err != nil {
		t.Fatalf("AddEnumType on reloaded catalog failed: %v", err)
	}
	if fresh.TypeID <= e3.TypeID {
		t.Errorf("Type ID reused across restart: %d <= %d", fresh.TypeID, e3.TypeID)
	}
}

// TestPersistenceV2_DecodeRejectsInvalidRows pins the structural validation
// of the v2 row decoders: rows that would poison the identity model (empty
// or fieldless composites, duplicate field IDs, zero column IDs, parentless
// or pathless leaves) must be reported as corruption, not restored.
func TestPersistenceV2_DecodeRejectsInvalidRows(t *testing.T) {
	t.Run("type rows", func(t *testing.T) {
		cases := []struct {
			name string
			row  []byte
		}{
			{"unnamed composite", encodeSysCompositeRowV2(make([]byte, 64), &CompositeTypeSchema{
				TypeID: 100,
				Name:   "",
				Fields: []CompositeField{
					{ID: 1, Name: "x", TypeID: encoding.TypeInt, NotNull: true},
				},
			})},
			{"fieldless composite", encodeSysCompositeRowV2(make([]byte, 64), &CompositeTypeSchema{
				TypeID: 100,
				Name:   "x",
			})},
			{"duplicate field ids", encodeSysCompositeRowV2(make([]byte, 96), &CompositeTypeSchema{
				TypeID: 100,
				Name:   "x",
				Fields: []CompositeField{
					{ID: 1, Name: "a", TypeID: encoding.TypeInt, NotNull: true},
					{ID: 1, Name: "b", TypeID: encoding.TypeInt, NotNull: true},
				},
			})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, _, _, err := decodeSysTypeRowV2(
					tc.row,
				); !errors.Is(
					err,
					ErrCorruptedCatalog,
				) {
					t.Fatalf("expected ErrCorruptedCatalog, got %v", err)
				}
			})
		}
	})

	t.Run("column rows", func(t *testing.T) {
		cases := []struct {
			name string
			row  []byte
		}{
			{"zero column id", mustEncodeColumnRow(t, ColumnSchema{
				TableID: 1, ColumnID: 0, TypeID: encoding.TypeInt, FieldOffset: 8,
			}, []byte("c"))},
			{"parentless leaf", encodeSysLeafRowV2(make([]byte, 64), LeafColumnSchema{
				TableID: 1, ColumnID: 2, ParentColumnID: 0, FieldPath: []FieldID{1},
				LogicalName: "a.b", TypeID: encoding.TypeInt, PhysicalOrdinal: 1,
			})},
			{"pathless leaf", encodeSysLeafRowV2(make([]byte, 64), LeafColumnSchema{
				TableID: 1, ColumnID: 2, ParentColumnID: 1,
				LogicalName: "a.b", TypeID: encoding.TypeInt, PhysicalOrdinal: 1,
			})},
			{"zero column id leaf", encodeSysLeafRowV2(make([]byte, 64), LeafColumnSchema{
				TableID: 1, ColumnID: 0, ParentColumnID: 1, FieldPath: []FieldID{1},
				LogicalName: "a.b", TypeID: encoding.TypeInt, PhysicalOrdinal: 1,
			})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := decodeSysColumnRowV2(tc.row); !errors.Is(err, ErrCorruptedCatalog) {
					t.Fatalf("expected ErrCorruptedCatalog, got %v", err)
				}
			})
		}
	})
}

// TestPersistenceV2_RejectsCyclicComposites verifies that hostile catalog
// pages whose composite types reference each other are rejected as corrupt
// instead of overflowing the stack during depth computation.
func TestPersistenceV2_RejectsCyclicComposites(t *testing.T) {
	pages := map[uint32]*page.SlottedPage{}
	for pid := SysTablesPageID; pid <= SysEnumsPageID; pid++ {
		pages[pid] = page.NewSlottedPage(page.PageTypeHeap)
	}

	rowA := encodeSysCompositeRowV2(make([]byte, 128), &CompositeTypeSchema{
		TypeID: 100,
		Name:   "a",
		Fields: []CompositeField{{ID: 1, Name: "b_ref", TypeID: 101, NotNull: true}},
	})
	rowB := encodeSysCompositeRowV2(make([]byte, 128), &CompositeTypeSchema{
		TypeID: 101,
		Name:   "b",
		Fields: []CompositeField{{ID: 1, Name: "a_ref", TypeID: 100, NotNull: true}},
	})
	if _, err := pages[SysTypesPageID].Insert(rowA); err != nil {
		t.Fatalf("insert row A failed: %v", err)
	}
	if _, err := pages[SysTypesPageID].Insert(rowB); err != nil {
		t.Fatalf("insert row B failed: %v", err)
	}

	if _, err := DeserializeCatalog(pages); !errors.Is(err, ErrCorruptedCatalog) {
		t.Fatalf("cyclic composites: expected ErrCorruptedCatalog, got %v", err)
	}
}
