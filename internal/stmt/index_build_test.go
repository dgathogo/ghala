package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for transactional index builds at the executor level:
//
// - ResolveIndexedValue resolves direct and dotted leaf paths with typed leaf
//   metadata; parent-NULL composites exclude the leaf.
// - executeCreateIndex builds one entry per non-NULL row value into the
//   runtime tree; a unique build over duplicates fails and registers nothing.
// - DML maintains keys: inserts add, updates replace, deletes rebuild.
// Key-encoding contracts (typed ordering, all types) live in internal/index.

func TestResolveIndexedValue_LeafPath(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	tbl := newTestTable(t,
		[]string{"id", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
	)
	cv := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: int64(95110)},
	}

	t.Run("leaf path resolves value and typed meta", func(t *testing.T) {
		val, meta, err := tbl.ResolveIndexedValue([]any{int64(1), cv}, "location.zip", cat)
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
		val, _, err := tbl.ResolveIndexedValue([]any{int64(1), nil}, "location.zip", cat)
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

	tableData := newSeededTable(t,
		[]string{"id", "email"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{
			{int64(1), "a@x"},
			{int64(2), "b@x"},
			{int64(3), nil},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt := compileDDL(t, cat, `create unique index idx_email on users { email }`)
	if err := ddl.Execute(stmt); err != nil {
		t.Fatalf("create index failed: %v", err)
	}

	tree := tableData.IndexTree("idx_email")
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

	tableData := newSeededTable(t,
		[]string{"id", "email"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{
			{int64(1), "dup@x"},
			{int64(2), "dup@x"},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	stmt := compileDDL(t, cat, `create unique index idx_email on users { email }`)
	if err := ddl.Execute(stmt); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected constraint violation, got %v", err)
	}
	if tableData.IndexTree("idx_email") != nil {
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

	tableData := newTestTable(t,
		[]string{"id", "email"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	// Seed two rows via DML so the index build and maintenance share one path.
	insertStmt := compileDML(
		t, provider, cat,
		`insert users [ { id = 1, email = "a@x" }, { id = 2, email = "b@x" } ]`,
	)
	dml, ws := stagedDML(provider)
	dml.Catalog = cat
	if _, err := dml.Execute(insertStmt); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	idxStmt := compileDDL(t, cat, `create unique index idx_email on users { email }`)
	if err := ddl.Execute(idxStmt); err != nil {
		t.Fatalf("create index failed: %v", err)
	}
	tree := tableData.IndexTree("idx_email")
	if tree == nil {
		t.Fatal("index tree missing")
	}

	// Insert adds a key; duplicate insert violates.
	dup := compileDML(t, provider, cat, `insert users [ { id = 3, email = "a@x" } ]`)
	if _, err := dml.Execute(dup); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected duplicate insert violation, got %v", err)
	}
	fresh := compileDML(t, provider, cat, `insert users [ { id = 3, email = "c@x" } ]`)
	if _, err := dml.Execute(fresh); err != nil {
		t.Fatalf("insert of new key failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.IndexTree("idx_email").Count(); got != 3 {
		t.Fatalf("tree holds %d entries after insert, want 3", got)
	}

	// Update replaces the key: conflicting target violates, freed target works.
	conflict := compileDML(
		t,
		provider,
		cat,
		`from users | filter id == 3 | update { email = "b@x" }`,
	)
	if _, err := dml.Execute(conflict); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected conflicting update violation, got %v", err)
	}
	del := compileDML(t, provider, cat, `from users | filter id == 2 | delete`)
	if _, err := dml.Execute(del); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply after delete: %v", err)
	}
	if _, err := dml.Execute(conflict); err != nil {
		t.Fatalf("update onto freed key failed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply after update: %v", err)
	}
	if got := tableData.IndexTree("idx_email").Count(); got != 2 {
		t.Fatalf("tree holds %d entries after delete+update, want 2", got)
	}
}
