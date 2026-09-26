package exec

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract tests for index key encoding and transactional index builds at the
// executor level:
//
// - EncodeIndexKey produces byte-comparable typed keys; NULL values are
//   excluded (ok=false); unsupported types fail loudly.
// - Memcomparable order: encoded keys sort like the values they encode.
// - executeCreateIndex builds one entry per non-NULL row value into the
//   runtime tree; a unique build over duplicates fails and registers nothing.
// - DML maintains keys: inserts add, updates replace, deletes rebuild.

func TestEncodeIndexKey_TypedOrdering(t *testing.T) {
	intMeta := ColumnMeta{Name: "v", TypeID: encoding.TypeInt}
	doubleMeta := ColumnMeta{Name: "v", TypeID: encoding.TypeDouble}
	varcharMeta := ColumnMeta{Name: "v", TypeID: encoding.TypeVarchar}
	boolMeta := ColumnMeta{Name: "v", TypeID: encoding.TypeBoolean}

	t.Run("int keys sort numerically", func(t *testing.T) {
		neg, _, err := EncodeIndexKey(intMeta, int64(-5))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		zero, _, err := EncodeIndexKey(intMeta, int64(0))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		pos, _, err := EncodeIndexKey(intMeta, int64(5))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if string(neg) >= string(zero) || string(zero) >= string(pos) {
			t.Fatalf("int key ordering broken: %X %X %X", neg, zero, pos)
		}
	})

	t.Run("double keys sort numerically", func(t *testing.T) {
		neg, _, err := EncodeIndexKey(doubleMeta, -2.5)
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		pos, _, err := EncodeIndexKey(doubleMeta, 2.5)
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if string(neg) >= string(pos) {
			t.Fatalf("double key ordering broken: %X %X", neg, pos)
		}
	})

	t.Run("varchar keys are raw bytes", func(t *testing.T) {
		key, ok, err := EncodeIndexKey(varcharMeta, "abc")
		if err != nil || !ok || string(key) != "abc" {
			t.Fatalf("varchar key mismatch: %q %v %v", key, ok, err)
		}
	})

	t.Run("bool keys are single bytes", func(t *testing.T) {
		f, _, _ := EncodeIndexKey(boolMeta, false)
		tr, _, _ := EncodeIndexKey(boolMeta, true)
		if len(f) != 1 || len(tr) != 1 || f[0] >= tr[0] {
			t.Fatalf("bool key ordering broken: %X %X", f, tr)
		}
	})

	t.Run("NULL values are excluded", func(t *testing.T) {
		_, ok, err := EncodeIndexKey(intMeta, nil)
		if err != nil || ok {
			t.Fatalf("NULL should be excluded (ok=false), got ok=%v err=%v", ok, err)
		}
	})

	t.Run("unsupported type fails loudly", func(t *testing.T) {
		_, _, err := EncodeIndexKey(ColumnMeta{Name: "v", TypeID: encoding.TypeID(250)}, "x")
		if !errors.Is(err, ErrUnsupportedIndexType) {
			t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
		}
	})
}

func TestEncodeIndexKey_AllTypes(t *testing.T) {
	uuidVal := encoding.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cases := []struct {
		name string
		meta ColumnMeta
		val  any
		want []byte
	}{
		{
			"int",
			ColumnMeta{TypeID: encoding.TypeInt},
			int64(1),
			page.EncodeInt64KeyBytes(make([]byte, 8), 1),
		},
		{"double", ColumnMeta{TypeID: encoding.TypeDouble}, 1.5, mustDoubleKey(t, 1.5)},
		{"varchar", ColumnMeta{TypeID: encoding.TypeVarchar}, "k", []byte("k")},
		{"bool true", ColumnMeta{TypeID: encoding.TypeBoolean}, true, []byte{0x01}},
		{"bool false", ColumnMeta{TypeID: encoding.TypeBoolean}, false, []byte{0x00}},
		{"uuid", ColumnMeta{TypeID: encoding.TypeUUID}, uuidVal, uuidVal[:]},
		{
			"timestamptz",
			ColumnMeta{TypeID: encoding.TypeTimestampTZ},
			encoding.TimestampTZ{Nanos: 42},
			page.EncodeInt64KeyBytes(make([]byte, 8), 42),
		},
		{
			"decimal",
			ColumnMeta{TypeID: encoding.TypeDecimal},
			encoding.Decimal{Unscaled: 7, Scale: 2},
			page.EncodeInt64KeyBytes(make([]byte, 8), 7),
		},
		{"blob", ColumnMeta{TypeID: encoding.TypeBlob}, []byte{9, 9}, []byte{9, 9}},
		{"jsonb", ColumnMeta{TypeID: encoding.TypeJSONB}, []byte{1}, []byte{1}},
		{
			"enum",
			ColumnMeta{TypeID: 100, EnumValues: []string{"low", "high"}},
			encoding.EnumValue{TypeID: 100, Index: 1},
			[]byte{0x00, 0x01},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, ok, err := EncodeIndexKey(tc.meta, tc.val)
			if err != nil || !ok {
				t.Fatalf("encode failed: ok=%v err=%v", ok, err)
			}
			if string(key) != string(tc.want) {
				t.Fatalf("key mismatch: got %X want %X", key, tc.want)
			}
		})
	}

	errCases := []struct {
		name string
		meta ColumnMeta
		val  any
	}{
		{"int from string", ColumnMeta{TypeID: encoding.TypeInt}, "x"},
		{"double from string", ColumnMeta{TypeID: encoding.TypeDouble}, "x"},
		{"varchar from int", ColumnMeta{TypeID: encoding.TypeVarchar}, int64(1)},
		{"bool from int", ColumnMeta{TypeID: encoding.TypeBoolean}, int64(1)},
		{"uuid from string", ColumnMeta{TypeID: encoding.TypeUUID}, "x"},
		{"timestamptz from int", ColumnMeta{TypeID: encoding.TypeTimestampTZ}, int64(1)},
		{"decimal from int", ColumnMeta{TypeID: encoding.TypeDecimal}, int64(1)},
		{"blob from string", ColumnMeta{TypeID: encoding.TypeBlob}, "x"},
		{"enum raw string", ColumnMeta{TypeID: 100, EnumValues: []string{"a"}}, "a"},
		{
			"enum index out of range",
			ColumnMeta{TypeID: 100, EnumValues: []string{"a"}},
			encoding.EnumValue{TypeID: 100, Index: 5},
		},
	}
	for _, tc := range errCases {
		t.Run("error/"+tc.name, func(t *testing.T) {
			_, _, err := EncodeIndexKey(tc.meta, tc.val)
			if !errors.Is(err, ErrUnsupportedIndexType) {
				t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
			}
		})
	}
}

func mustDoubleKey(t *testing.T, val float64) []byte {
	t.Helper()
	key := make([]byte, 8)
	if err := page.EncodeDoubleKeyBytes(key, val); err != nil {
		t.Fatalf("EncodeDoubleKeyBytes failed: %v", err)
	}
	return key
}

func TestResolveIndexedValue_LeafPath(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	table := NewTableDataWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
	)
	cv := &CompositeValue{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: int64(95110)},
	}

	t.Run("leaf path resolves value and typed meta", func(t *testing.T) {
		val, meta, err := ResolveIndexedValue(table, []any{int64(1), cv}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != int64(95110) {
			t.Fatalf("leaf value mismatch: %v", val)
		}
		if meta.TypeID != encoding.TypeInt {
			t.Fatalf("leaf meta TypeID mismatch: %d", meta.TypeID)
		}
	})

	t.Run("null parent excludes the leaf", func(t *testing.T) {
		val, _, err := ResolveIndexedValue(table, []any{int64(1), nil}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != nil {
			t.Fatalf("expected nil value for null parent, got %v", val)
		}
	})
}

func TestDDLExecutor_CreateIndexBuildsOverRows(t *testing.T) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	tableData := NewTableDataWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	tableData.Rows = [][]any{
		{int64(1), "a@x"},
		{int64(2), "b@x"},
		{int64(3), nil},
	}
	provider := &MockTableProvider{tables: map[string]*TableData{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt, err := prql.ParseDDL(`create unique index idx_email on users [ email ]`)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if err := ddl.Execute(stmt); err != nil {
		t.Fatalf("create index failed: %v", err)
	}

	tree := tableData.IndexTrees["idx_email"]
	if tree == nil {
		t.Fatal("index tree not registered")
	}
	if got := tree.Count(); got != 2 {
		t.Fatalf("tree holds %d entries, want 2 (NULL excluded)", got)
	}
	if _, ok := cat.GetIndexByName("idx_email"); !ok {
		t.Fatal("index not registered in catalog")
	}

	// A second build with the same name fails.
	if err := ddl.Execute(stmt); !errors.Is(err, catalog.ErrDuplicateIndexName) {
		t.Fatalf("expected duplicate index name error, got %v", err)
	}
}

func TestDDLExecutor_UniqueBuildFailsOnDuplicates(t *testing.T) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	tableData := NewTableDataWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	tableData.Rows = [][]any{
		{int64(1), "dup@x"},
		{int64(2), "dup@x"},
	}
	provider := &MockTableProvider{tables: map[string]*TableData{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt, err := prql.ParseDDL(`create unique index idx_email on users [ email ]`)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if err := ddl.Execute(stmt); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected constraint violation, got %v", err)
	}
	if _, ok := tableData.IndexTrees["idx_email"]; ok {
		t.Fatal("failed build left a runtime tree behind")
	}
	if _, ok := cat.GetIndexByName("idx_email"); ok {
		t.Fatal("failed build left a catalog entry behind")
	}
}

func TestDMLExecutor_IndexKeyMaintenance(t *testing.T) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}

	tableData := NewTableDataWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	provider := &MockTableProvider{tables: map[string]*TableData{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	// Seed two rows via DML so the index build and maintenance share one path.
	insertStmt, err := prql.ParseDML(
		`insert users [ { id: 1, email: "a@x" }, { id: 2, email: "b@x" } ]`,
	)
	if err != nil {
		t.Fatalf("parse insert failed: %v", err)
	}
	dml := NewDMLExecutor(provider, nil, 1)
	dml.Catalog = cat
	if _, err := dml.Execute(insertStmt); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	idxStmt, err := prql.ParseDDL(`create unique index idx_email on users [ email ]`)
	if err != nil {
		t.Fatalf("parse index failed: %v", err)
	}
	if err := ddl.Execute(idxStmt); err != nil {
		t.Fatalf("create index failed: %v", err)
	}
	tree := tableData.IndexTrees["idx_email"]
	if tree == nil {
		t.Fatal("index tree missing")
	}

	// Insert adds a key; duplicate insert violates.
	dup, _ := prql.ParseDML(`insert users [ { id: 3, email: "a@x" } ]`)
	if _, err := dml.Execute(dup); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected duplicate insert violation, got %v", err)
	}
	fresh, _ := prql.ParseDML(`insert users [ { id: 3, email: "c@x" } ]`)
	if _, err := dml.Execute(fresh); err != nil {
		t.Fatalf("insert of new key failed: %v", err)
	}
	if got := tableData.IndexTrees["idx_email"].Count(); got != 3 {
		t.Fatalf("tree holds %d entries after insert, want 3", got)
	}

	// Update replaces the key: conflicting target violates, freed target works.
	conflict, err := prql.ParseDML(`from users | filter id == 3 | update { email: "b@x" }`)
	if err != nil {
		t.Fatalf("parse update failed: %v", err)
	}
	if _, err := dml.Execute(conflict); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected conflicting update violation, got %v", err)
	}
	del, _ := prql.ParseDML(`from users | filter id == 2 | delete`)
	if _, err := dml.Execute(del); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := dml.Execute(conflict); err != nil {
		t.Fatalf("update onto freed key failed: %v", err)
	}
	if got := tableData.IndexTrees["idx_email"].Count(); got != 2 {
		t.Fatalf("tree holds %d entries after delete+update, want 2", got)
	}
}
